// Package xmpsync sends the ratings, flags, colour labels and edit state that
// editors write into .xmp sidecars under ingest.localEditRoot to branchDAM, as
// a catalog snapshot with the app "xmp-sidecar". It only ever reads the
// folder.
package xmpsync

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
	"github.com/s3ntin3l8/branchdam-agent/internal/nodeindex"
)

// postTimeout bounds each snapshot request.
const postTimeout = 30 * time.Second

// maxItems is the per-request cap; a variable so a test can lower it.
var maxItems = branchdam.MaxCatalogSnapshotItems

// ErrRefused is the one message for a server that does not know the app.
var ErrRefused = errors.New("the server does not accept XMP sidecar ratings yet; update branchDAM, then restart the agent")

// Latch remembers which servers refused the app, so no further pass is tried
// against them until the process restarts (an agent update restarts it). The
// zero value is ready.
type Latch struct {
	mu      sync.Mutex
	refused map[string]bool
}

func (l *Latch) isSet(server string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.refused[server]
}

func (l *Latch) set(server string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.refused == nil {
		l.refused = map[string]bool{}
	}
	l.refused[server] = true
}

// ContentResolver finds a node by a file's bytes. Undetermined tells a file
// the pass could not look up from one the server does not know.
type ContentResolver interface {
	nodeindex.Resolver
	Undetermined(path string) bool
}

// Syncer runs one pass.
type Syncer struct {
	Root      string
	AgentID   string
	Server    string // the server's base URL
	StatePath string // "" keeps nothing between passes
	Reader    Reader
	Index     nodeindex.Resolver // by path; answers for files that are gone too
	Content   ContentResolver    // by content; may be nil
	Poster    branchdam.CatalogSnapshotPoster
	Latch     *Latch
	DryRun    bool
}

// Stats counts one pass. The annotation counts are of the items sent, or in a
// dry run that would be; all are zero when nothing changed.
type Stats struct {
	Sent, Rated, Picks, Rejects, Edited int
	// Unknown counts sidecars with values whose file has no known node.
	Unknown int
	// Unreadable counts sidecars exiftool could not read.
	Unreadable int
	// Unchecked counts sidecars with values whose node could not be looked
	// up in this pass.
	Unchecked int
	Skipped   int // refused by the server: unknown node or invalid
	Removed   int
	Complete  bool
}

// CatalogKey is the stable catalog.key for this device's sidecars under root.
func CatalogKey(agentID, root string) string {
	if abs, err := filepath.Abs(root); err == nil {
		root = abs
	}
	return branchdam.CatalogKeyFor(agentID + "\x00" + filepath.ToSlash(filepath.Clean(root)))
}

type found struct {
	item  branchdam.CatalogSnapshotItem
	mtime int64
}

// Sync scans the root and posts a snapshot when what it would say differs
// from the last one the server accepted.
func (s *Syncer) Sync(ctx context.Context) (Stats, error) {
	var stats Stats
	if s.Latch != nil && s.Latch.isSet(s.Server) {
		return stats, ErrRefused
	}
	key := CatalogKey(s.AgentID, s.Root)
	st := loadState(s.StatePath, key)

	sidecars, complete, err := scan(filepath.Clean(s.Root))
	if errors.Is(err, errRootUnavailable) {
		// Nothing was ever seen here: a fresh install, not a lost volume.
		if len(st.Entries) == 0 {
			return stats, nil
		}
		// Every sidecar ever seen was released: empty is expected.
		if allReleased(st.Entries, loadReleased(s.StatePath, key)) {
			return stats, nil
		}
		return stats, err
	}
	if err != nil {
		return stats, err
	}
	slices.SortFunc(sidecars, func(a, b sidecar) int { return strings.Compare(a.rel, b.rel) })

	// prior is what is on disk, to skip the write when nothing changed.
	prior := st
	if st.Server != s.Server {
		st.Entries = recheckAll(st.Entries)
		for rel, e := range st.Entries {
			e.Sent = false // accepted by the other server
			st.Entries[rel] = e
		}
	}

	next := make(map[string]entry, len(sidecars))
	byNode := map[string]found{}
	// covered are the sidecars whose values this pass's snapshot stands for.
	var covered []string
	for _, sc := range sidecars {
		e, had := st.Entries[sc.rel]
		if !had || e.Size != sc.size || e.Mtime != sc.mtime {
			var v Values
			rerr := ctx.Err()
			if rerr == nil {
				v, rerr = s.Reader.Read(ctx, sc.path)
			}
			if rerr != nil {
				complete = false
				stats.Unreadable++
				slog.Debug("xmp-sync: cannot read sidecar", "path", sc.path, "err", rerr)
				if !had {
					continue
				}
				// Keep the old values; the old stamp makes the next
				// pass read the file again.
			} else {
				e.Size, e.Mtime, e.Values, e.Sent = sc.size, sc.mtime, v, false
			}
		}
		if e.Values == (Values{}) {
			next[sc.rel] = e
			continue
		}
		media := sc.media
		// A pruned RAW must not hand its "stem.xmp" values to the JPG
		// beside it: the file the node was found by stays the subject.
		if e.Node != "" && e.Media != "" {
			prev := filepath.Join(filepath.Dir(sc.path), e.Media)
			if _, err := os.Lstat(prev); errors.Is(err, fs.ErrNotExist) {
				media = prev
			}
		}
		was := e.Node
		node, determined := s.resolve(media, &e)
		if e.Node != was {
			e.Sent = false
		}
		next[sc.rel] = e
		if !determined {
			complete = false
		}
		if node == "" {
			if determined {
				stats.Unknown++
			} else {
				stats.Unchecked++
			}
			continue
		}
		if e.Size == sc.size && e.Mtime == sc.mtime {
			covered = append(covered, sc.rel)
		}
		if prev, ok := byNode[node]; ok && prev.mtime >= e.Mtime {
			continue
		}
		byNode[node] = found{item: item(node, e), mtime: e.Mtime}
	}
	// Read after the scan: release writes its record before it removes a
	// sidecar, so one the scan no longer saw is already recorded.
	records := loadReleased(s.StatePath, key)
	if !s.DryRun {
		retireReleased(s.StatePath, sidecars, records)
	}
	addReleased(byNode, sidecars, records)
	if errors.Is(ctx.Err(), context.Canceled) {
		return stats, ctx.Err()
	}
	if ctx.Err() != nil {
		complete = false
	}
	if !complete {
		for rel, e := range st.Entries {
			if _, ok := next[rel]; !ok {
				next[rel] = e
			}
		}
	}
	st.Entries, st.Server = next, s.Server

	items := make([]branchdam.CatalogSnapshotItem, 0, len(byNode))
	for _, f := range byNode {
		items = append(items, f.item)
	}
	slices.SortFunc(items, func(a, b branchdam.CatalogSnapshotItem) int { return strings.Compare(a.NodeUUID, b.NodeUUID) })
	chunks, complete := branchdam.ChunkCatalogSnapshot(items, maxItems, complete)
	stats.Complete = complete

	digest, err := digestOf(s.Server, items, complete)
	if err != nil {
		return stats, err
	}
	// With no items there is only something to say when it removes what an
	// earlier snapshot sent.
	unrecorded := st.Posted != "" && st.Clean == nil
	send := (digest != st.Posted || unrecorded) && (len(items) > 0 || (complete && st.Posted != ""))
	if send {
		count(&stats, items)
	}
	if send && !s.DryRun {
		ref := branchdam.CatalogRef{App: branchdam.CatalogAppXMPSidecar, Key: key}
		total, _, err := branchdam.PostCatalogChunks(ctx, s.Poster, ref, chunks, complete, postTimeout)
		if err != nil {
			stats = Stats{Unknown: stats.Unknown, Unreadable: stats.Unreadable, Unchecked: stats.Unchecked}
			s.save(prior, st)
			// A 400 is how a server without the app in its allow-list
			// answers; 404/405 predate the endpoint.
			if errors.Is(err, branchdam.ErrCatalogSnapshotInvalid) || errors.Is(err, branchdam.ErrCatalogSnapshotUnsupported) {
				if s.Latch != nil {
					s.Latch.set(s.Server)
				}
				slog.Error("xmp-sync: "+ErrRefused.Error(), "err", err)
				return stats, ErrRefused
			}
			return stats, fmt.Errorf("xmpsync: post catalog snapshot: %w", err)
		}
		// The server does not say which items it skipped, so none counts
		// as sent. An unknown node is not an acceptance: the mark never
		// equals a digest, so the next pass sends again.
		unapplied := "unapplied:" + digest
		retried := st.Posted == unapplied
		st.Posted = digest
		if total.SkippedUnknownNode > 0 {
			st.Posted = unapplied
		}
		clean := total.SkippedInvalid == 0 && total.SkippedUnknownNode == 0
		st.Clean = &clean
		if clean {
			markSent(st.Entries, covered)
		}
		stats.Skipped = total.SkippedUnknownNode + total.SkippedInvalid
		stats.Removed = total.Removed
		// The server no longer has a node we named, perhaps a remembered
		// one: look them all up again next pass, once per snapshot.
		if total.SkippedUnknownNode > 0 && !retried {
			st.Entries = recheckAll(st.Entries)
		}
		slog.Info("xmp-sync: posted catalog snapshot", "items", len(items), "complete", complete,
			"applied", total.Applied, "removed", total.Removed, "unknown", stats.Unknown, "unreadable", stats.Unreadable, "unchecked", stats.Unchecked)
	}
	// Nothing new to say: the server already has exactly this.
	if !send && !s.DryRun && digest == st.Posted && st.Clean != nil && *st.Clean {
		markSent(st.Entries, covered)
	}
	s.save(prior, st)
	return stats, nil
}

// recheckAll returns a copy of entries with every remembered node marked for
// another lookup.
func recheckAll(entries map[string]entry) map[string]entry {
	out := make(map[string]entry, len(entries))
	for rel, e := range entries {
		e.Recheck = e.Node != ""
		out[rel] = e
	}
	return out
}

// save writes st unless it says what prior already does.
func (s *Syncer) save(prior, st state) {
	if prior.Server == st.Server && prior.Posted == st.Posted && prior.Clean == st.Clean && maps.Equal(prior.Entries, st.Entries) {
		return
	}
	if err := saveState(s.StatePath, st); err != nil {
		slog.Warn("xmp-sync: cannot save the sync state", "err", err)
	}
}

// resolve returns the node of media, or "" when there is none to name, and
// updates what e remembers. determined is false when the answer could not be
// got, so a snapshot without this sidecar must not remove anything.
func (s *Syncer) resolve(media string, e *entry) (node string, determined bool) {
	// Without a file to look up (pruned, or no longer tellable among its
	// siblings) the remembered node stands.
	if media == "" {
		return e.Node, true
	}
	info, statErr := os.Lstat(media)
	present := statErr == nil && info.Mode().IsRegular()
	uuid, ok, err := s.Index.Resolve(media)
	if err == nil && !ok && present {
		// An unchanged file keeps its node without asking the server
		// again; files with no known node are looked up on every pass.
		if !e.Recheck && e.remembers(media, info) {
			uuid, ok = e.Node, true
		} else if s.Content != nil {
			uuid, ok, err = s.Content.Resolve(media)
		}
	}
	switch {
	case err == nil && ok:
		e.Node, e.Media, e.MediaSize, e.MediaMtime = uuid, filepath.Base(media), 0, 0
		e.Recheck = false
		if present {
			e.MediaSize, e.MediaMtime = info.Size(), info.ModTime().UnixNano()
		}
		return uuid, true
	case errors.Is(statErr, fs.ErrNotExist):
		return e.Node, err == nil || e.Node != ""
	case err != nil || !present || (s.Content != nil && s.Content.Undetermined(media)):
		if present && e.remembers(media, info) {
			return e.Node, true
		}
		return "", false
	}
	e.Node, e.Media = "", ""
	return "", true
}

func item(node string, e entry) branchdam.CatalogSnapshotItem {
	it := branchdam.CatalogSnapshotItem{
		NodeUUID:   node,
		Rating:     e.Values.Rating,
		Pick:       e.Values.Pick,
		ColorLabel: e.Values.ColorLabel,
	}
	if e.Values.Edited {
		it.Edit = &branchdam.CatalogSnapshotEdit{EditedAt: e.Mtime / int64(time.Second), Tools: []string{}}
	}
	return it
}

func count(stats *Stats, items []branchdam.CatalogSnapshotItem) {
	stats.Sent = len(items)
	for _, it := range items {
		if it.Rating > 0 {
			stats.Rated++
		}
		switch it.Pick {
		case "pick":
			stats.Picks++
		case "reject":
			stats.Rejects++
		}
		if it.Edit != nil {
			stats.Edited++
		}
	}
}

func digestOf(server string, items []branchdam.CatalogSnapshotItem, complete bool) (string, error) {
	data, err := json.Marshal(struct {
		Server   string
		Complete bool
		Items    []branchdam.CatalogSnapshotItem
	}{server, complete, items})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}
