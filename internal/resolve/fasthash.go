package resolve

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
	"github.com/s3ntin3l8/branchdam-agent/internal/cloudfile"
	"github.com/s3ntin3l8/branchdam-agent/internal/hashing"
)

const (
	// fastHashReadTimeout bounds one file's stat and read, so one stalled
	// network read cannot use up the pass. A fast hash reads 6 MiB.
	fastHashReadTimeout = 5 * time.Second
	// maxStalledReads caps the reads left running past their bound: each one
	// holds an OS thread until the filesystem answers.
	maxStalledReads = 8
)

var (
	errChanged    = errors.New("resolve: file changed while it was read")
	errNotReached = errors.New("resolve: pass deadline reached before the file was read")
	errStalled    = errors.New("resolve: file read did not finish in time")
	errOnlineOnly = errors.New("resolve: file is online-only; not downloaded")
)

type fastHashEntry struct {
	size  int64
	mtime int64
	hash  string
}

// FastHashCache keeps fast hashes between passes, for as long as a file's size
// and mtime are unchanged. The zero value is ready to use.
type FastHashCache struct {
	mu      sync.Mutex
	entries map[string]fastHashEntry
	failed  map[string]error // unreadable in this pass
	reading map[string]bool  // reads not finished yet

	// Test hooks; zero means hashing.FastHash, fastHashReadTimeout, os.Open
	// and cloudfile.OnlineOnly.
	hash       func(io.ReaderAt, int64) (string, error)
	timeout    time.Duration
	open       func(string) (*os.File, error)
	onlineOnly func(fs.FileInfo) bool
}

// BeginPass lets files that could not be read before be tried again.
func (c *FastHashCache) BeginPass() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.failed = nil
}

type fastHashResult struct {
	hash  string
	size  int64
	mtime int64 // UnixNano
	err   error
}

// fingerprint returns the fast hash and size of the regular file at path, or
// an empty hash when there is nothing to hash (no such file, not a regular
// file, or an empty one). A cached hash is returned even after ctx expired.
func (c *FastHashCache) fingerprint(ctx context.Context, path string) (string, int64, error) {
	res, err := c.fingerprintFile(ctx, path)
	return res.hash, res.size, err
}

// fingerprintFile is fingerprint with the hashed file's mtime. A file whose
// size or mtime changed during the read has no hash (errChanged).
func (c *FastHashCache) fingerprintFile(ctx context.Context, path string) (fastHashResult, error) {
	c.mu.Lock()
	if err := c.failed[path]; err != nil {
		c.mu.Unlock()
		return fastHashResult{}, err
	}
	if c.reading[path] || len(c.reading) >= maxStalledReads {
		c.mu.Unlock()
		return fastHashResult{}, errStalled
	}
	if c.reading == nil {
		c.reading = make(map[string]bool)
	}
	c.reading[path] = true
	timeout, hash := c.timeout, c.hash
	c.mu.Unlock()
	if timeout <= 0 {
		timeout = fastHashReadTimeout
	}
	if hash == nil {
		hash = hashing.FastHash
	}

	// After the deadline only the stat runs, to serve a cached hash.
	wait := ctx
	if ctx.Err() != nil {
		wait = context.WithoutCancel(ctx)
	}
	done := make(chan fastHashResult, 1)
	go func() {
		res := c.read(ctx, path, hash)
		c.mu.Lock()
		delete(c.reading, path)
		c.mu.Unlock()
		done <- res
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	var res fastHashResult
	select {
	case res = <-done:
	case <-timer.C:
		res.err = errStalled
	case <-wait.Done():
		res.err = errNotReached
	}
	if res.err != nil && !errors.Is(res.err, errNotReached) {
		c.mu.Lock()
		if c.failed == nil {
			c.failed = make(map[string]error)
		}
		c.failed[path] = res.err
		c.mu.Unlock()
	}
	return res, res.err
}

// read may outlive the call that started it; a late hash is still cached.
func (c *FastHashCache) read(ctx context.Context, path string, hash func(io.ReaderAt, int64) (string, error)) fastHashResult {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return fastHashResult{}
	}
	if err != nil {
		return fastHashResult{err: err}
	}
	if !info.Mode().IsRegular() || info.Size() == 0 {
		return fastHashResult{}
	}
	size, mtime := info.Size(), info.ModTime().UnixNano()
	c.mu.Lock()
	e, ok := c.entries[path]
	c.mu.Unlock()
	if ok && e.size == size && e.mtime == mtime {
		return fastHashResult{hash: e.hash, size: size, mtime: mtime}
	}
	onlineOnly, open := c.onlineOnly, c.open
	if onlineOnly == nil {
		onlineOnly = cloudfile.OnlineOnly
	}
	if open == nil {
		open = os.Open
	}
	// Opening an online-only file would make its provider download it.
	if onlineOnly(info) {
		return fastHashResult{err: errOnlineOnly}
	}
	if ctx.Err() != nil {
		return fastHashResult{err: errNotReached}
	}
	f, err := open(path)
	if err != nil {
		return fastHashResult{err: err}
	}
	defer func() { _ = f.Close() }()
	sum, err := hash(f, size)
	if err != nil {
		return fastHashResult{err: err}
	}
	after, err := os.Lstat(path)
	if err != nil {
		return fastHashResult{err: err}
	}
	if after.Size() != size || after.ModTime().UnixNano() != mtime {
		return fastHashResult{err: errChanged}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = make(map[string]fastHashEntry)
	}
	c.entries[path] = fastHashEntry{size: size, mtime: mtime, hash: sum}
	return fastHashResult{hash: sum, size: size, mtime: mtime}
}

// capabilityReporter is the part of *branchdam.Client that says what the last
// handshake listed.
type capabilityReporter interface {
	HasCapability(name string) bool
}

// serverMatchesClips reports whether the server is known to take fast hashes
// and dryRun. An unknown server must get the request without them.
func (s *Syncer) serverMatchesClips() bool {
	c, ok := s.SnapshotClient.(capabilityReporter)
	return ok && c.HasCapability(branchdam.CapabilityResolveClipMatching)
}

// addFastHashes sets fastHash, sizeBytes and evidence on every member of
// unresolved whose file can be read. The others are left as they are, so they
// stay in the snapshot; online-only files are added to onlineOnly. Only a
// cancelled pass is an error.
func (s *Syncer) addFastHashes(ctx context.Context, unresolved []branchdam.ResolveSnapshotMembership,
	evidence func(timelineID string, paths []string) ([]byte, error), onlineOnly map[string]bool) error {
	cache := s.FastHashes
	if cache == nil {
		cache = &FastHashCache{}
	}
	notReached := make(map[string]bool)
	unreadable := make(map[string]error)
	for i := range unresolved {
		m := &unresolved[i]
		// A path of another OS is not one of this machine's files.
		if !filepath.IsAbs(m.MediaFilePath) {
			continue
		}
		hash, size, err := cache.fingerprint(ctx, m.MediaFilePath)
		if errors.Is(ctx.Err(), context.Canceled) {
			return ctx.Err()
		}
		switch {
		case errors.Is(err, errOnlineOnly):
			onlineOnly[m.MediaFilePath] = true
		case errors.Is(err, errNotReached):
			notReached[m.MediaFilePath] = true
		case err != nil:
			unreadable[m.MediaFilePath] = err
		case hash != "":
			ev, err := evidence(m.TimelineID, []string{m.MediaFilePath})
			if err != nil {
				return err
			}
			m.FastHash, m.SizeBytes, m.EvidenceJSON = hash, size, ev
		}
	}
	if len(unreadable) > 0 {
		example := slices.Min(slices.Collect(maps.Keys(unreadable)))
		s.logger().Warn("resolve-sync: cannot read clips; sending them without a fast hash",
			"files", len(unreadable), "example", example, "err", unreadable[example])
	}
	if len(notReached) > 0 {
		s.logger().Warn("resolve-sync: pass timeout reached while reading clips; posting with the rest unidentified",
			"files", len(notReached))
	}
	return nil
}

// logOnlineOnly reports the files of one pass that were left unread because
// they are online-only.
func (s *Syncer) logOnlineOnly(paths map[string]bool) {
	if len(paths) == 0 {
		return
	}
	s.logger().Warn("resolve-sync: not downloading online-only files; they are not identified",
		"files", len(paths), "example", slices.Min(slices.Collect(maps.Keys(paths))))
}
