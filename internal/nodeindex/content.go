package nodeindex

import (
	"context"
	"errors"
	"fmt"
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

// WithLogger sets the logger used when the hash budget is exhausted.
func WithLogger(logger *slog.Logger) ContentHashOption {
	return func(r *ContentHashResolver) {
		r.logger = logger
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
	logger  *slog.Logger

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

	if r.budgetSpent || r.budget <= 0 || (r.hashed > 0 && r.hashed+size > r.budget) {
		if !r.budgetSpent {
			r.budgetSpent = true
			r.log().Warn("nodeindex: content-hash budget spent; remaining paths unresolved for this pass",
				"hashedBytes", r.hashed, "budgetBytes", r.budget, "nextPath", path)
		}
		return "", false, nil
	}

	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("nodeindex: open %q: %w", path, err)
	}
	hash, hashErr := hashing.FullHash(f)
	_ = f.Close()
	if hashErr != nil {
		return "", false, fmt.Errorf("nodeindex: hash %q: %w", path, hashErr)
	}

	r.hashed += size
	if r.hashed >= r.budget {
		r.budgetSpent = true
	}

	res, err := r.checker.CheckContent(r.ctx, branchdam.ContentCheckQuery{FullHash: hash})
	if err != nil {
		return "", false, fmt.Errorf("nodeindex: check-content %q: %w", path, err)
	}

	ok := res.Found && res.NodeUUID != "" && isLiveLifecycleState(res.LifecycleState)
	uuid := ""
	if ok {
		uuid = res.NodeUUID
	}
	r.cache[key] = contentCacheEntry{uuid: uuid, ok: ok}
	return uuid, ok, nil
}

func (r *ContentHashResolver) log() *slog.Logger {
	if r.logger != nil {
		return r.logger
	}
	return slog.Default()
}

func isLiveLifecycleState(state string) bool {
	return state == "" || strings.EqualFold(state, "ACTIVE") || strings.EqualFold(state, "HIDDEN")
}
