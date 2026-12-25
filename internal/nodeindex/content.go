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

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
	"github.com/s3ntin3l8/branchdam-agent/internal/hashing"
)

// DefaultHashBudget caps the total bytes ContentHashResolver hashes in a
// single sync pass (2 GiB, matching internal/ingest's hashBudget).
const DefaultHashBudget int64 = 2 * 1024 * 1024 * 1024

// ContentChecker is the subset of *branchdam.Client that ContentHashResolver
// needs.
type ContentChecker interface {
	CheckContent(ctx context.Context, q branchdam.ContentCheckQuery) (branchdam.ContentCheckResult, error)
}

// fullHash is a variable so a test can inject a read failure.
var fullHash = hashing.FullHash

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
// bounded by the configured budget.
type ContentHashResolver struct {
	ctx     context.Context
	checker ContentChecker
	budget  int64

	mu          sync.Mutex
	cache       map[contentCacheKey]contentCacheEntry
	hashed      int64
	budgetSpent bool
}

// NewContentHashResolver constructs a ContentHashResolver for a single sync
// pass.
func NewContentHashResolver(ctx context.Context, checker ContentChecker, opts ...ContentHashOption) *ContentHashResolver {
	if ctx == nil {
		ctx = context.Background()
	}
	r := &ContentHashResolver{
		ctx:     ctx,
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

	if r.budgetSpent || r.budget <= 0 {
		if !r.budgetSpent {
			r.budgetSpent = true
			slog.Warn("nodeindex: content-hash budget spent; remaining paths unresolved for this pass",
				"hashedBytes", r.hashed, "budgetBytes", r.budget, "nextPath", path)
		}
		return "", false, nil
	}
	if size > r.budget-r.hashed {
		return "", false, nil
	}

	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", false, nil
		}
		return r.unreadable(key, fmt.Errorf("nodeindex: open %q: %w", path, err))
	}
	var read int64
	hash, hashErr := fullHash(ctxReader{ctx: r.ctx, r: f, n: &read})
	_ = f.Close()
	if hashErr != nil {
		// A failed read still spent its I/O, so it counts against the budget.
		r.charge(read)
		return r.unreadable(key, fmt.Errorf("nodeindex: hash %q: %w", path, hashErr))
	}

	r.charge(size)

	res, err := r.checker.CheckContent(r.ctx, branchdam.ContentCheckQuery{FullHash: hash})
	if err != nil {
		slog.Warn("nodeindex: check-content failed; treating as unresolved", "path", path, "err", err)
		r.cache[key] = contentCacheEntry{uuid: "", ok: false}
		return "", false, nil
	}

	ok := res.Found && res.NodeUUID != "" && isLiveLifecycleState(res.LifecycleState)
	uuid := ""
	if ok {
		uuid = res.NodeUUID
	}
	r.cache[key] = contentCacheEntry{uuid: uuid, ok: ok}
	return uuid, ok, nil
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

func isLiveLifecycleState(state string) bool {
	return state == "" || strings.EqualFold(state, "ACTIVE") || strings.EqualFold(state, "HIDDEN")
}
