package tray

import (
	"io/fs"
	"log/slog"
	"path/filepath"
	"slices"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/agentlog"
	"github.com/s3ntin3l8/branchdam-agent/internal/eject"
)

// DefaultSettleDuration matches config.DefaultSettleSecs (10 s). Kept as a
// local constant so internal/tray does not import internal/config.
const DefaultSettleDuration = 10 * time.Second

// treeSnapshot is a cheap metadata-only summary of a directory tree: no
// file contents are read (preserves invariant 1).
type treeSnapshot struct {
	files       int64
	bytes       int64
	newestMtime time.Time
}

// snapshotTree walks root using filepath.WalkDir + d.Info() and returns
// the tree's file count, total byte size, and newest mtime (across both
// files and directories, so an empty newly created folder still waits).
// Any walk or Info error returns ok=false so a changing or partially
// unreadable tree is never mistaken for settled.
func snapshotTree(root string) (snap treeSnapshot, ok bool) {
	err := filepath.WalkDir(root, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if mt := info.ModTime(); mt.After(snap.newestMtime) {
			snap.newestMtime = mt
		}
		if !d.IsDir() {
			snap.files++
			snap.bytes += info.Size()
		}
		return nil
	})
	if err != nil {
		return treeSnapshot{}, false
	}
	return snap, true
}

type settlingEntry struct {
	snap    treeSnapshot
	snapAt  time.Time
	hasSnap bool
}

// addSettling records path as waiting to settle with an initial metadata
// snapshot taken at now. Runs snapshotTree without holding r.mu so Status()
// and other callers never block on directory walks.
func (r *Runner) addSettling(path string, now time.Time) {
	snap, ok := snapshotTree(path)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.settling == nil {
		r.settling = map[string]settlingEntry{}
	}
	r.settling[path] = settlingEntry{
		snap:    snap,
		snapAt:  now,
		hasSnap: ok,
	}
}

// removeSettling forgets path if it was waiting to settle. Caller holds r.mu.
func (r *Runner) removeSettling(path string) {
	delete(r.settling, path)
}

// settlingVolumesLocked returns a sorted snapshot of folders currently waiting
// to settle, or nil when none are. Caller holds r.mu.
func (r *Runner) settlingVolumesLocked() []string {
	if len(r.settling) == 0 {
		return nil
	}
	out := make([]string, 0, len(r.settling))
	for p := range r.settling {
		out = append(out, p)
	}
	slices.Sort(out)
	return out
}

// collectSettled checks every folder currently waiting to settle against
// settleWait and now, removing and returning those whose two snapshots at
// least settleWait apart match and whose newest mtime is at least
// settleWait old (or in the future, e.g. from a clock running ahead).
// When settleWait <= 0, every waiting folder is released immediately.
// Directory walks run without holding r.mu.
func (r *Runner) collectSettled(settleWait time.Duration, now time.Time) []string {
	r.mu.Lock()
	if len(r.settling) == 0 {
		r.mu.Unlock()
		return nil
	}
	if settleWait <= 0 {
		ready := r.settlingVolumesLocked()
		clear(r.settling)
		r.mu.Unlock()
		return ready
	}
	type candidate struct {
		path  string
		entry settlingEntry
	}
	var due []candidate
	for path, e := range r.settling {
		if e.hasSnap && now.Sub(e.snapAt) < settleWait {
			continue
		}
		due = append(due, candidate{path: path, entry: e})
	}
	r.mu.Unlock()

	if len(due) == 0 {
		return nil
	}

	var ready []string
	for _, c := range due {
		snap, ok := snapshotTree(c.path)
		r.mu.Lock()
		// Skip if removed (or replaced) while we walked the tree.
		cur, exists := r.settling[c.path]
		if !exists || cur != c.entry {
			r.mu.Unlock()
			continue
		}
		if !ok {
			r.settling[c.path] = settlingEntry{hasSnap: false}
			r.mu.Unlock()
			continue
		}
		// Treat a future mtime (e.g. a preserved timestamp from a clock
		// running ahead or a share with clock skew) as satisfying the age
		// gate; the two equal snapshots settleWait apart still prevent an
		// actively changing tree from being released.
		oldEnough := snap.newestMtime.After(now) || now.Sub(snap.newestMtime) >= settleWait
		if c.entry.hasSnap && snap == c.entry.snap && oldEnough {
			ready = append(ready, c.path)
			delete(r.settling, c.path)
			r.mu.Unlock()
			continue
		}
		r.settling[c.path] = settlingEntry{
			snap:    snap,
			snapAt:  now,
			hasSnap: true,
		}
		r.mu.Unlock()
	}
	slices.Sort(ready)
	return ready
}

// partitionForSettle splits newly detected volume paths into those ready to
// offer immediately (all of them when settleWait <= 0, otherwise only mount
// points) and non-mount-point folders, which it queues via addSettling to be
// released by collectSettled once stable.
func (r *Runner) partitionForSettle(paths []string, settleWait time.Duration) []string {
	if len(paths) == 0 || settleWait <= 0 {
		return paths
	}
	r.mu.Lock()
	isMountPointFn := r.isMountPointFn
	r.mu.Unlock()
	if isMountPointFn == nil {
		isMountPointFn = eject.IsMountPoint
	}
	var immediate []string
	now := r.now()
	for _, path := range paths {
		mounted, err := isMountPointFn(path)
		if err != nil {
			slog.Warn("tray: cannot tell whether detected path is a mount point; waiting for it to settle",
				"path", agentlog.Sanitize(path), "err", agentlog.Sanitize(err.Error()))
		}
		if err == nil && mounted {
			immediate = append(immediate, path)
			continue
		}
		r.addSettling(path, now)
	}
	return immediate
}

// now returns the current time, using r.nowFn when injected by a test.
func (r *Runner) now() time.Time {
	r.mu.Lock()
	fn := r.nowFn
	r.mu.Unlock()
	if fn != nil {
		return fn()
	}
	return time.Now()
}
