package nodeindex

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
	"github.com/s3ntin3l8/branchdam-agent/internal/cloudfile"
	"github.com/s3ntin3l8/branchdam-agent/internal/hashing"
)

// DefaultHashBudget caps the total bytes ContentHashResolver hashes in a
// single sync pass (2 GiB, matching internal/ingest's hashBudget). The first
// file hashed in a pass may be larger than the whole budget.
const DefaultHashBudget int64 = 2 * 1024 * 1024 * 1024

// ContentChecker is the subset of *branchdam.Client that ContentHashResolver
// needs.
type ContentChecker interface {
	CheckContent(ctx context.Context, q branchdam.ContentCheckQuery) (branchdam.ContentCheckResult, error)
}

// Why a file was left unhashed or unlooked-up, as counted by LogSkips.
const (
	skipBudget      = "hash budget"
	skipTooSlow     = "too slow to hash within the pass timeout"
	skipUnreadable  = "unreadable"
	skipCheckFailed = "check-content failed"
	skipOnlineOnly  = "online-only, not downloaded"
)

// Variables so a test can inject a read failure or an online-only file.
var (
	fullHash   = hashing.FullHash
	openFile   = os.Open
	onlineOnly = cloudfile.OnlineOnly
)

type contentCacheKey struct {
	path      string
	size      int64
	mtimeUnix int64
}

type contentCacheEntry struct {
	uuid string
	ok   bool
}

// ContentHashOption configures ContentHashResolver.
type ContentHashOption func(*ContentHashResolver)

// WithHashBudget overrides the per-pass byte budget for hashing.
func WithHashBudget(bytes int64) ContentHashOption {
	return func(r *ContentHashResolver) {
		r.budget = bytes
	}
}

// ContentHashResolver resolves local regular files by computing their BLAKE3
// digest and querying /api/v1/agent/check-content. Results are cached in memory
// for the pass, keyed on path + size + mtime, and total hashed bytes are
// bounded by the configured budget. WithHashCache carries digests across
// passes.
type ContentHashResolver struct {
	ctx     context.Context
	start   time.Time // when the pass's resolver was built
	checker ContentChecker
	budget  int64
	hashes  *HashCache

	mu          sync.Mutex
	cache       map[contentCacheKey]contentCacheEntry
	hashed      int64
	budgetSpent bool
	hashedOne   bool              // a file has been hashed in this pass
	skips       map[string]string // path -> reason
}

// NewContentHashResolver constructs a ContentHashResolver for a single sync
// pass.
func NewContentHashResolver(ctx context.Context, checker ContentChecker, opts ...ContentHashOption) *ContentHashResolver {
	if ctx == nil {
		ctx = context.Background()
	}
	r := &ContentHashResolver{
		ctx:     ctx,
		start:   time.Now(),
		checker: checker,
		budget:  DefaultHashBudget,
		cache:   make(map[contentCacheKey]contentCacheEntry),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(r)
		}
	}
	return r
}

// Resolve hashes path with BLAKE3 if it is a regular local file (via Lstat)
// and queries check-content for a unique live match.
func (r *ContentHashResolver) Resolve(path string) (string, bool, error) {
	if r == nil || r.checker == nil || path == "" {
		return "", false, nil
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return "", false, nil
	}

	size := info.Size()
	key := contentCacheKey{
		path:      path,
		size:      size,
		mtimeUnix: info.ModTime().UnixNano(),
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	if entry, ok := r.cache[key]; ok {
		return entry.uuid, entry.ok, nil
	}

	// A caller may keep asking after the pass deadline. Nothing new can be
	// hashed or looked up then, and a file that was never tried must not be
	// marked too slow below.
	if err := r.ctx.Err(); err != nil {
		return "", false, fmt.Errorf("nodeindex: read %q: %w", path, err)
	}

	if e, ok := r.hashes.get(key); ok {
		if e.hash == "" {
			r.skip(path, skipTooSlow)
			return "", false, nil
		}
		return r.lookup(key, e.hash)
	}

	// Opening an online-only file would make its provider download it.
	if onlineOnly(info) {
		r.skip(path, skipOnlineOnly)
		return "", false, nil
	}

	// The first file of a pass may exceed the budget, or a file larger than
	// the budget would never be hashed.
	overBudget := size > r.budget-r.hashed
	if r.budgetSpent || r.budget <= 0 || (overBudget && r.hashedOne) {
		r.skip(path, skipBudget)
		return "", false, nil
	}

	f, err := openFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", false, nil
		}
		return r.unreadable(key, fmt.Errorf("nodeindex: open %q: %w", path, err))
	}
	began := time.Now()
	var read int64
	hash, hashErr := fullHash(ctxReader{ctx: r.ctx, r: f, n: &read})
	_ = f.Close()
	if hashErr != nil {
		// A failed read still spent its I/O, so it counts against the budget.
		r.charge(read)
		// With nothing hashed before it, a file cut off by the deadline would
		// block every path after it on each later pass. After another hash it
		// only got the tail: that digest is cached, so it gets longer next time.
		if !r.hashedOne && errors.Is(r.ctx.Err(), context.DeadlineExceeded) {
			r.cutOff(key, began)
		}
		return r.unreadable(key, fmt.Errorf("nodeindex: hash %q: %w", path, hashErr))
	}

	r.hashedOne = true
	r.charge(size)
	r.hashes.put(key, hashEntry{hash: hash})
	return r.lookup(key, hash)
}

// cutOff records that the deadline stopped the hash of a file, begun at began,
// that no other hash preceded. It parks the file for tooSlowRetry if it had at
// least half of the pass. With less, slow lookups or other work may be to
// blame, so it is parked only if the same happens again. r.mu must be held.
func (r *ContentHashResolver) cutOff(key contentCacheKey, began time.Time) {
	deadline, _ := r.ctx.Deadline()
	if deadline.Sub(began) < deadline.Sub(r.start)/2 && !r.hashes.wasCutOff(key) {
		r.hashes.put(key, hashEntry{cutOff: true})
		return
	}
	r.hashes.put(key, hashEntry{retryAfter: time.Now().Add(tooSlowRetry)})
	slog.Warn("nodeindex: file cannot be hashed within the pass timeout; skipping it for now",
		"path", key.path, "sizeBytes", key.size, "retryIn", tooSlowRetry)
}

// lookup asks the server which live node holds hash. r.mu must be held.
func (r *ContentHashResolver) lookup(key contentCacheKey, hash string) (string, bool, error) {
	res, err := r.checker.CheckContent(r.ctx, branchdam.ContentCheckQuery{FullHash: hash})
	if err != nil {
		slog.Warn("nodeindex: check-content failed; treating as unresolved", "path", key.path, "err", err)
		r.skip(key.path, skipCheckFailed)
		r.cache[key] = contentCacheEntry{uuid: "", ok: false}
		return "", false, nil
	}

	ok := res.Found && res.NodeUUID != "" && IsLiveLifecycleState(res.LifecycleState)
	uuid := ""
	if ok {
		uuid = res.NodeUUID
	}
	r.cache[key] = contentCacheEntry{uuid: uuid, ok: ok}
	return uuid, ok, nil
}

// Undetermined reports that this pass left path unresolved without an answer
// from the server (hash budget, too slow, unreadable, online-only or a failed
// lookup), as opposed to the server not knowing its content.
func (r *ContentHashResolver) Undetermined(path string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.skips[path]
	return ok
}

// skip records why path was not resolved. r.mu must be held.
func (r *ContentHashResolver) skip(path, reason string) {
	if r.skips == nil {
		r.skips = make(map[string]string)
	}
	r.skips[path] = reason
	slog.Debug("nodeindex: skipping file", "path", path, "reason", reason)
}

// LogSkips logs, once per reason, how many files this pass left unresolved
// without a server answer. Call it when the pass is over.
func (r *ContentHashResolver) LogSkips() {
	r.mu.Lock()
	defer r.mu.Unlock()
	counts := make(map[string]int)
	example := make(map[string]string)
	for path, reason := range r.skips {
		counts[reason]++
		if example[reason] == "" || path < example[reason] {
			example[reason] = path
		}
	}
	for reason, n := range counts {
		slog.Warn("nodeindex: files left unresolved this pass", "reason", reason, "files", n,
			"example", example[reason], "hashedBytes", r.hashed, "budgetBytes", r.budget)
	}
}

// charge adds n hashed bytes to the pass budget. r.mu must be held.
func (r *ContentHashResolver) charge(n int64) {
	r.hashed += n
	if r.hashed >= r.budget {
		r.budgetSpent = true
	}
}

// unreadable reports a file that could not be opened or read as unresolved, so
// one bad file does not abort the sync, and remembers it for the rest of the
// pass. A done context is still returned as an error. r.mu must be held.
func (r *ContentHashResolver) unreadable(key contentCacheKey, err error) (string, bool, error) {
	if ctxErr := r.ctx.Err(); ctxErr != nil {
		return "", false, fmt.Errorf("nodeindex: read %q: %w", key.path, ctxErr)
	}
	slog.Warn("nodeindex: cannot read file; treating as unresolved", "path", key.path, "err", err)
	r.skip(key.path, skipUnreadable)
	r.cache[key] = contentCacheEntry{}
	return "", false, nil
}

type ctxReader struct {
	ctx context.Context
	r   io.Reader
	n   *int64 // bytes read so far
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := c.r.Read(p)
	*c.n += int64(n)
	return n, err
}

// IsLiveLifecycleState reports whether a check-content match is a live node:
// ACTIVE or HIDDEN, or empty from a server that does not send the state.
func IsLiveLifecycleState(state string) bool {
	return state == "" || strings.EqualFold(state, "ACTIVE") || strings.EqualFold(state, "HIDDEN")
}
