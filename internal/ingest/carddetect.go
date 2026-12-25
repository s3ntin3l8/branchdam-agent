package ingest

import (
	"context"
	"os"
	"path/filepath"
	"time"
)

// DefaultPollInterval matches the plan/issue's stated "a 2s poll is
// sufficient" -- no per-OS kernel watching (fsnotify-style) in this PR;
// that is explicitly deferred (issue #2's "Out of scope" section).
const DefaultPollInterval = 2 * time.Second

// ListVolumesFunc lists the currently-present candidate removable-volume
// roots -- one path per mounted card. Injected so Detector is testable
// without real removable media: production code (ListVolumesUnder) walks a
// fixed set of parent directories; a test substitutes a fake that returns a
// scripted sequence.
type ListVolumesFunc func() ([]string, error)

// Detector polls List every Interval and reports which candidate roots
// appeared or disappeared since the previous poll, by diffing two sets --
// no OS-level mount/unmount event API, matching the plan's "poll-based is
// enough for v1."
type Detector struct {
	List     ListVolumesFunc
	Interval time.Duration
	// Known lists volumes already reported (by an earlier Detector this
	// one replaces) before Watch starts: the first poll reports them as
	// Inserted only if they weren't known, and as Removed if they are
	// gone. Empty means every volume present at the first poll is new.
	Known []string
	// OnTick, if non-nil, is called after every poll (even when Diff is
	// empty), on the Watch goroutine. Used by the tray runner to re-check
	// non-mount-point folders that are waiting to settle.
	OnTick func()
	// Identity, if non-nil, identifies the volume at a listed path. A path
	// that is listed again with another identity was swapped between two
	// polls and is reported as both Removed and Inserted.
	Identity func(path string) VolumeID
	// Identities holds what Identity last answered per path. Pass a
	// replaced Detector's map along with Known, so a swap during the
	// restart is seen too. Nil is fine. Owned by Watch while it runs.
	Identities map[string]VolumeID
}

// NewDetector builds a Detector over cardRoots (parent directories to scan
// for currently-mounted subdirectories, e.g. "/media/$USER" on Linux,
// "/Volumes" on macOS) plus, on Windows, every removable drive
// (ListCardVolumes), polling every interval (DefaultPollInterval if <= 0).
// Optional requireDCIM (default false) filters candidate roots to those
// containing a DCIM/ directory.
func NewDetector(cardRoots []string, interval time.Duration, requireDCIM ...bool) *Detector {
	if interval <= 0 {
		interval = DefaultPollInterval
	}
	dcim := len(requireDCIM) > 0 && requireDCIM[0]
	return &Detector{
		List:     func() ([]string, error) { return ListCardVolumes(cardRoots, dcim) },
		Interval: interval,
	}
}

// ListVolumesUnder returns every immediate subdirectory of every root in
// cardRoots that currently exists. When requireDCIM is true, it verifies
// that a DCIM/ subdirectory exists within each candidate volume (via os.Stat)
// and skips volumes where that check fails. A root that doesn't exist
// (not an error -- e.g. no card reader plugged in at all means "/media/x"
// itself may not exist yet) contributes no entries rather than failing the
// whole call.
func ListVolumesUnder(cardRoots []string, requireDCIM bool) ([]string, error) {
	var out []string
	for _, root := range cardRoots {
		entries, err := os.ReadDir(root)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if e.IsDir() {
				vol := filepath.Join(root, e.Name())
				if requireDCIM {
					st, err := os.Stat(filepath.Join(vol, "DCIM"))
					if err != nil || !st.IsDir() {
						continue
					}
				}
				out = append(out, vol)
			}
		}
	}
	return out, nil
}

// Diff is one poll's result: volumes present now that weren't in the
// previous poll (Inserted) and volumes that were present but have vanished
// (Removed). A swapped volume (Detector.Identity) is in both.
type Diff struct {
	Inserted []string
	Removed  []string
}

// Watch runs Detector's poll loop until ctx is cancelled, calling onDiff
// once per tick with that tick's Diff (skipped when both Inserted and
// Removed are empty). Returns ctx.Err() on cancellation, or the first error
// List returns (List returning an error is not expected in practice --
// ListVolumesUnder itself never returns one -- but a custom List a caller
// injects might).
func (d *Detector) Watch(ctx context.Context, onDiff func(Diff)) error {
	prev := make(map[string]bool, len(d.Known))
	for _, v := range d.Known {
		prev[v] = true
	}
	ids := d.Identities
	if ids == nil {
		ids = map[string]VolumeID{}
	}
	ticker := time.NewTicker(d.Interval)
	defer ticker.Stop()

	poll := func() error {
		cur, err := d.List()
		if err != nil {
			return err
		}
		curSet := make(map[string]bool, len(cur))
		var diff Diff
		for _, v := range cur {
			curSet[v] = true
			var id VolumeID
			if d.Identity != nil {
				id = d.Identity(v)
			}
			switch {
			case !prev[v]:
				diff.Inserted = append(diff.Inserted, v)
				ids[v] = id
			case ids[v].replacedBy(id):
				diff.Removed = append(diff.Removed, v)
				diff.Inserted = append(diff.Inserted, v)
				ids[v] = id
			default:
				ids[v] = ids[v].updatedWith(id)
			}
		}
		for v := range prev {
			if !curSet[v] {
				diff.Removed = append(diff.Removed, v)
				delete(ids, v)
			}
		}
		prev = curSet
		if len(diff.Inserted) > 0 || len(diff.Removed) > 0 {
			onDiff(diff)
		}
		if d.OnTick != nil {
			d.OnTick()
		}
		return nil
	}

	if err := poll(); err != nil {
		return err
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			if err := poll(); err != nil {
				return err
			}
		}
	}
}
