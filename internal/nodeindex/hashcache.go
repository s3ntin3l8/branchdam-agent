package nodeindex

import (
	"io/fs"
	"sync"
	"time"
)

// tooSlowRetry is how long a file that could not be hashed before the pass
// deadline is left alone before it is tried again.
const tooSlowRetry = 24 * time.Hour

// HashCache carries BLAKE3 digests from one sync pass to the next, so a pass
// cut short by the hash budget resumes with the files it has not hashed yet.
// An entry holds only while the file keeps its size and mtime.
//
// It deliberately keeps digests, not node UUIDs: every pass asks the server
// again, so a node that was trashed stops resolving and a file uploaded later
// is found, without an expiry to tune. Safe for concurrent use; the zero value
// is ready.
type HashCache struct {
	mu      sync.Mutex
	entries map[string]hashEntry
}

type hashEntry struct {
	size  int64
	mtime int64
	hash  string
	// retryAfter is set, with an empty hash, on a file too slow to hash
	// within one pass.
	retryAfter time.Time
	// cutOff is set, with an empty hash, on a file the deadline stopped once
	// after it got less than half a pass. It does not park the file.
	cutOff bool
}

func (c *HashCache) get(k contentCacheKey) (hashEntry, bool) {
	if c == nil {
		return hashEntry{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[k.path]
	if !ok || e.size != k.size || e.mtime != k.mtimeUnix {
		return hashEntry{}, false
	}
	if e.hash == "" && !time.Now().Before(e.retryAfter) {
		return hashEntry{}, false
	}
	return e, true
}

// wasCutOff reports whether k's last attempt left a cutOff entry.
func (c *HashCache) wasCutOff(k contentCacheKey) bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[k.path]
	return ok && e.cutOff && e.size == k.size && e.mtime == k.mtimeUnix
}

func (c *HashCache) put(k contentCacheKey, e hashEntry) {
	if c == nil {
		return
	}
	e.size, e.mtime = k.size, k.mtimeUnix
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = make(map[string]hashEntry)
	}
	c.entries[k.path] = e
}

// Digest returns the digest kept for path, if info still has the size and
// mtime the digest was stored with. A nil cache holds nothing.
func (c *HashCache) Digest(path string, info fs.FileInfo) (string, bool) {
	e, ok := c.get(digestKey(path, info))
	return e.hash, ok && e.hash != ""
}

// PutDigest keeps path's digest for as long as the file matches info, which
// must describe the content that was hashed.
func (c *HashCache) PutDigest(path string, info fs.FileInfo, hash string) {
	c.put(digestKey(path, info), hashEntry{hash: hash})
}

func digestKey(path string, info fs.FileInfo) contentCacheKey {
	return contentCacheKey{path: path, size: info.Size(), mtimeUnix: info.ModTime().UnixNano()}
}

// WithHashCache makes the resolver reuse, and add to, the digests in c.
func WithHashCache(c *HashCache) ContentHashOption {
	return func(r *ContentHashResolver) {
		r.hashes = c
	}
}
