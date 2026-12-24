package tray

import (
	"context"
	"encoding/json"
	"time"
)

// IntegrationID names one third-party catalog-reading integration -- a
// string, not an int enum, because it is also the config.yaml key segment
// ("integrations.<id>.enabled"), so the two can never independently drift
// once the Settings menu (a later PR) builds dotted keys from it.
type IntegrationID string

const (
	// IntegrationLuminar is Skylum Luminar Neo's catalog reader.
	IntegrationLuminar IntegrationID = "luminar"
	// IntegrationResolveDB is DaVinci Resolve's project database watcher.
	IntegrationResolveDB IntegrationID = "resolvedb"
	// IntegrationApplePhotos is the Apple Photos library reader (macOS).
	IntegrationApplePhotos IntegrationID = "applephotos"
	// Future entry: IntegrationLrcat ("lrcat", issue #47).
)

// IntegrationDescriptor is one compile-time registry entry -- what the
// (later) Settings menu needs to build its items from. onReady builds the
// menu once with no teardown-and-rebuild path, so this list must stay
// static and never config-driven; adding a new integration means appending
// an entry here, not touching menu-building code.
type IntegrationDescriptor struct {
	ID    IntegrationID
	Title string // e.g. "Luminar Neo"
}

// Integrations is the compile-time registry every catalog-sync integration
// is listed in, in menu/status-page order. A function, not an exported
// package var, matching this package's DefaultX/XOrDefault house style and
// keeping the list immutable to callers.
//
// DaVinci Resolve IS in this list, as IntegrationResolveDB: a project
// database watcher with a real CatalogSyncConfig and a real
// IntegrationSyncer (internal/resolve.Syncer, wired by
// cmd/branchdam-agent/tray.go's wireResolveSyncer). Don't confuse it with
// HookResolve in hooks.go -- that's a different registry entirely, for
// the render-hook installer, which really does have no CatalogSyncConfig
// or IntegrationSyncer. Both descriptors carry the identical Title
// "DaVinci Resolve" (correct: they're rendered in separately headed
// sections, "Integrations" vs. "Render hooks" -- see
// TestRegistryTitlesAreUnique's own doc comment for why that's fine and
// what it does and doesn't guard). The two registries having the same
// Title is exactly what produced a duplicate flat top-level tray menu
// entry before this package's per-integration menu code was removed in
// favor of the Wails window (issue #211's follow-through).
func Integrations() []IntegrationDescriptor {
	return []IntegrationDescriptor{
		{ID: IntegrationLuminar, Title: "Luminar Neo"},
		{ID: IntegrationResolveDB, Title: "DaVinci Resolve"},
		{ID: IntegrationApplePhotos, Title: "Apple Photos"},
	}
}

// SyncSummary is the tray-local mirror of internal/luminar.Stats, condensed
// to the fields a menu line and a status-page row need -- the same reason
// QueueCounts mirrors queue.Counts (see queue.go). Deliberately NOT
// Luminar-specific: a future lrcat (#47)/applephotos (#46) syncer reports
// the same shape. At is set by Runner.TriggerSync, not by the
// implementation, so it always reflects when the tray actually ran the
// pass, not when the underlying Sync call happened to return.
type SyncSummary struct {
	At                    time.Time
	DryRun                bool
	PairsFound            int
	Emitted               int // posted, or -- in a dry run -- that WOULD have been posted
	Skipped               int // candidates without a resolvable endpoint; snapshot sync may still transmit them as protected unresolved memberships
	Errors                int // per-edge POST failures; the pass itself still completed
	VirtualNodes          int // virtual project nodes created (or, in a dry run, that would have been)
	EdgesAttached         int // PROJECT_SIDECAR edges emitted (or, in a dry run, that would have been)
	EvidenceOnly          int // clips whose evidence was logged but no edge emitted (deprecated, kept for compat)
	Removed               int // memberships in previous pass but not current (clip removed from timeline)
	FileMissing           int // clips in current query whose rewritten path doesn't exist on disk
	AnnotationsSent       int // catalog annotation items posted (or, in a dry run, that would be)
	AnnotationsRated      int // of those, with a rating
	AnnotationsPicks      int // ... marked pick
	AnnotationsRejects    int // ... marked reject
	AnnotationsEdited     int // ... edited: adjusted, cropped or cannot tell
	AnnotationsUnresolved int // annotated catalog items the server doesn't know (no resolved node UUID)
	AnnotationsSkipped    int // annotated items skipped server-side (unknown node or invalid)
	Err                   error
}

// MarshalJSON renders Err as a string -- see
// IngestSummary.MarshalJSON's doc comment (tray.go) for why and how.
func (s SyncSummary) MarshalJSON() ([]byte, error) {
	type alias SyncSummary
	return json.Marshal(struct {
		alias
		Err string `json:"Err,omitempty"`
	}{alias: alias(s), Err: errString(s.Err)})
}

// SyncMembershipEntry is one (media path, timeline ID) pair from a Resolve
// sync pass. Stored in Runner's in-memory carry-forward and persisted to
// runtime.json for delta detection across sync passes. The agent cannot
// query which edges exist on the server, so this local snapshot is the
// only way to detect removals.
//
// Structural duplicate of resolve.MembershipEntry (internal/resolve/sync.go)
// and runtime.MembershipEntry (internal/runtime/runtime.go). All three are
// kept identical by convention -- the trayToResolveMemberships /
// resolveToTrayMemberships converters in cmd/bridge the tray and resolve
// sides; runtime.MembershipEntry matches the on-disk JSON shape so it can
// round-trip through runtime.json without a separate adapter.
//
// Consolidation would require a fourth package (e.g. internal/membership)
// that all three could import, but that's a structural refactor that
// touches every reference site for a single struct of two strings. The
// duplication cost is bounded: three definitions, two converters, and a
// rule that adding/removing a field updates all three. The structural
// cost of a shared package is unbounded: a new dependency every resolve/
// runtime/tray consumer takes on forever.
type SyncMembershipEntry struct {
	MediaPath  string `json:"mp"`
	TimelineID string `json:"tl"`
}

// IntegrationSyncer is the subset of one catalog integration's behavior the
// tray runs on its own timer and from a "Sync now" menu item (see
// Runner.TriggerSync) -- an interface, like Drainer/Pruner, so this package
// stays free of internal/luminar and unit-testable with a fake.
//
// An implementation MUST open and close its catalog handle inside Sync, per
// pass, rather than holding one for the tray's whole lifetime: the operator
// may have the source catalog open live in the third-party application
// right now, and re-opening per pass is also what lets a regenerated
// node-index file be picked up without a tray restart.
type IntegrationSyncer interface {
	Sync(ctx context.Context) (SyncSummary, error)
}

// IntegrationStatus is Runner's RUNTIME view of one integration -- paired
// with a (later PR's) Settings snapshot for the menu/status page to render
// "enabled but not configured" vs. "ready" vs. a real last-sync summary.
// Runner itself never reads config (see Reconfigure's own doc comment), so
// Registered=false is the honest "cmd/branchdam-agent did not wire a
// syncer for this ID" signal -- covering both "disabled" and "enabled but
// missing a required config field" -- mirroring QueueStatus.Configured.
type IntegrationStatus struct {
	ID         IntegrationID
	Title      string // from IntegrationDescriptor.Title; see DisplayName
	Registered bool
	LastSync   *SyncSummary
}

// DisplayName is what a UI surface should render instead of ID -- Title
// when Status() populated it, ID otherwise. The fallback matters:
// statusserver_test.go builds IntegrationStatus literals directly (not via
// Status()) and never sets Title, and a status blob from an older agent
// version has no Title field at all once decoded. Both cases must keep
// rendering exactly what they render today (the raw ID), not go blank.
func (is IntegrationStatus) DisplayName() string {
	if is.Title != "" {
		return is.Title
	}
	return string(is.ID)
}

// Integration looks up st's entry for id by ID, mirroring
// SettingsView.Integration -- both types are ordered to match
// Integrations()'s registry, but a lookup by ID is the deliberate
// convention throughout this package (see IntegrationStatus's own doc
// comment), never index-based zipping across two independently-built
// slices.
func (st Status) Integration(id IntegrationID) (IntegrationStatus, bool) {
	for _, is := range st.Integrations {
		if is.ID == id {
			return is, true
		}
	}
	return IntegrationStatus{}, false
}
