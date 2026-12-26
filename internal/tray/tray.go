// Package tray is the tray-resident shell around internal/ingest.Engine
// (issue #3, M1's tray half). Per the plan doc's "UI stack (M1)" section
// and this repo's AGENTS.md ingest-core comment, the ingest core has no UI
// imports on purpose -- this package is a thin driver over it, not a
// reimplementation. Everything in this file is platform-independent (no
// fyne.io/systray import): the actual tray icon/menu wiring lives in
// run_supported.go (windows/darwin only, see that file's doc comment),
// kept separate so the state this package tracks (watch directories, the
// M2-stub queue status, the last ingest outcome) is unit-testable on any
// host, including the Linux CI runner that builds and tests everything
// else in this repo.
package tray

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/agentlog"
	"github.com/s3ntin3l8/branchdam-agent/internal/editinbox"
	"github.com/s3ntin3l8/branchdam-agent/internal/eject"
	"github.com/s3ntin3l8/branchdam-agent/internal/ingest"
	"github.com/s3ntin3l8/branchdam-agent/internal/netgate"
)

// ErrUnsupported is returned by Run on any platform other than
// windows/darwin. The tray is scoped to those two per the plan doc and
// issue #3; a Linux workstation still has the fully-tested headless
// `ingest`/`ingest --watch` path, just no tray icon.
var ErrUnsupported = errors.New("tray: unsupported on this platform (windows and darwin only); use `branchdam-agent ingest` instead")

// ErrConfigIncomplete is returned by triggerIngest when required config
// fields are missing and the agent cannot safely ingest.
var ErrConfigIncomplete = errors.New("tray: config incomplete — cannot ingest until all required fields are set")

// IngestGate decides whether to proceed with ingesting a detected card volume (issue #79).
// Confirm returns proceed=true to proceed with ingest, or proceed=false/error to skip.
type IngestGate interface {
	Confirm(ctx context.Context, volumePath, volumeName string) (proceed bool, err error)
}

// Ingester is the subset of *ingest.Engine's surface Runner needs, so tests
// can substitute a fake without touching a real card or a real branchDAM
// server -- same pattern as internal/ingest.Engine's own nodeCreator
// interface and cmd/branchdam-agent/preflight.go's helloCaller.
type Ingester interface {
	IngestCard(ctx context.Context, cardRoot string) (ingest.CardResult, error)
	IngestCardOffline(ctx context.Context, cardRoot string) (ingest.OfflineCardResult, error)
}

// IngestSummary is a condensed, human-readable view of the most recent
// IngestCard call -- what the status page and the tray tooltip both show.
type IngestSummary struct {
	CardPath  string        `json:"cardPath"`
	StartedAt time.Time     `json:"startedAt"`
	Elapsed   time.Duration `json:"elapsed"`
	Submitted int           `json:"submitted"`
	// Resumed counts offline-ingest files an earlier, interrupted run had
	// already copied and queued (same source path, size and mtime) -- kept
	// apart from Submitted so a re-run over a half-ingested card doesn't
	// read as fresh imports. Always 0 for an online ingest.
	Resumed int `json:"resumed"`
	Skipped int `json:"skipped"`
	// TrashedOnServer counts files the server holds only in its trash
	// and whose local copy was kept without registering the file.
	// Counted apart from Skipped, Submitted and Queued.
	TrashedOnServer int `json:"trashedOnServer"`
	Failed          int `json:"failed"`
	// Duplicates counts Finder copy names across all outcomes.
	Duplicates int `json:"duplicates"`
	// Deferred counts files whose local copy landed but whose upload was
	// held back on a metered connection (ingest.FileResult.Deferred) --
	// they still exist only on the card and the local edit SSD, so the
	// card is not done and must not be ejected.
	Deferred int `json:"deferred"`
	// Queued counts online files whose upload was deferred on a metered
	// connection and recorded in queue.db (ingest.FileResult.UploadQueueID):
	// their bytes have not reached the server yet, but Drain sends them
	// from the verified local copy, so the card may eject. Kept apart from
	// Submitted, which means "reached the archive, not necessarily the
	// server". A file whose event POST
	// merely wasn't accepted (Queued without an UploadQueueID) stays in
	// Submitted -- its archive copy is in place. Always 0 for offline.
	Queued int `json:"queued"`
	// QueuedUnreachable and DeferredUnreachable are the parts of Queued
	// and Deferred held back because the server was unreachable
	// (ingest.HoldUnreachable) rather than on a metered connection; the
	// rest of each count is metered.
	QueuedUnreachable   int `json:"queuedUnreachable"`
	DeferredUnreachable int `json:"deferredUnreachable"`
	// QueuedRedirected and DeferredRedirected are the parts held back
	// because the server answered with a redirect (ingest.HoldRedirected):
	// nothing goes until server.baseUrl is corrected.
	QueuedRedirected   int `json:"queuedRedirected,omitempty"`
	DeferredRedirected int `json:"deferredRedirected,omitempty"`
	// QueuedStorageFull and DeferredStorageFull are the parts of Queued
	// and Deferred held back because the server answered 507
	// STORAGE_FULL (ingest.HoldStorageFull); StorageFull is set when any
	// file was. The import run is then reported paused, and the queued
	// uploads go once a handshake shows room.
	QueuedStorageFull   int   `json:"queuedStorageFull,omitempty"`
	DeferredStorageFull int   `json:"deferredStorageFull,omitempty"`
	StorageFull         bool  `json:"storageFull,omitempty"`
	Err                 error `json:"-"`
	Offline             bool  `json:"offline"`
	// InPlace is set when this run uploaded the folder from where it sits
	// (ingest.WithInPlace): no local copy and no queue rows, so a Deferred
	// file is only retried by running the import again.
	InPlace bool `json:"inPlace,omitempty"`
	// Canceled is true when the operator stopped this ingest
	// (Runner.CancelIngest) before it walked the whole card. The counts
	// above cover the files handled before the stop; Err wraps
	// ingest.ErrCanceled, so OK() is false and the card is never
	// auto-ejected. Re-running the ingest picks up where it stopped.
	Canceled bool `json:"canceled,omitempty"`
}

// groupThousands renders n with thousands separators (2640 → "2,640").
func groupThousands(n int) string {
	s := strconv.Itoa(n)
	neg := ""
	if n < 0 {
		neg = "-"
		s = s[1:]
	}
	if len(s) <= 3 {
		return neg + s
	}
	lead := len(s) % 3
	if lead == 0 {
		lead = 3
	}
	var b strings.Builder
	b.WriteString(neg)
	b.WriteString(s[:lead])
	for i := lead; i < len(s); i += 3 {
		b.WriteByte(',')
		b.WriteString(s[i : i+3])
	}
	return b.String()
}

// ingestHeldReason is the parenthetical in a held-file count.
func ingestHeldReason(s IngestSummary) string {
	switch {
	case s.DeferredRedirected > 0:
		// Named even in a mix: it is the one the operator has to act on.
		return "server redirects, correct server.baseUrl"
	case s.Deferred > 0 && s.DeferredUnreachable == s.Deferred:
		return "server unreachable"
	case s.Deferred > 0 && s.DeferredStorageFull == s.Deferred:
		return "server storage full"
	case s.DeferredUnreachable == 0 && s.DeferredStorageFull == 0:
		return "metered connection"
	default:
		return "server unreachable"
	}
}

// ingestHeldClause is empty when nothing was held. Otherwise it is
// " · 2,640 held (server unreachable) — import again".
func ingestHeldClause(s IngestSummary) string {
	if s.Deferred == 0 {
		return ""
	}
	return fmt.Sprintf(" · %s held (%s) — import again", groupThousands(s.Deferred), ingestHeldReason(s))
}

// MarshalJSON renders Err as its message string rather than encoding the
// error value directly -- a bare `error`-typed field silently marshals to
// "{}" for most error implementations, since they expose no fields of
// their own for encoding/json to see (see statusapi.go's errString doc
// comment, which this reuses). Every other field is tagged camelCase to
// match the rest of Status's JSON surface -- this is the only nested
// summary type Status.LastIngest ever reaches app.js by field name, so
// getting the casing right here (rather than leaving it at its untagged
// PascalCase default like this file's other summary/state types) is what
// keeps the one JSON consumer this PR adds internally consistent. Err is
// tagged `json:"-"` on the struct itself and re-added explicitly below at
// the lowercase "err" key, alongside every other field via the embedded
// alias.
func (s IngestSummary) MarshalJSON() ([]byte, error) {
	type alias IngestSummary
	return json.Marshal(struct {
		alias
		Err string `json:"err,omitempty"`
	}{alias: alias(s), Err: errString(s.Err)})
}

// OK reports whether every file that should have been submitted succeeded
// (a deliberate sidecar skip does not count as a failure) and none is still
// waiting on the card for an unmetered connection -- mirrors
// cmd/branchdam-agent/ingest.go's printIngestReport logic exactly, since
// the tray drives the same underlying Engine and should reach the same
// verdict from the same CardResult shape.
func (s IngestSummary) OK() bool {
	return s.Err == nil && s.Failed == 0 && s.Deferred == 0
}

// shouldAutoEject is triggerIngest's whole eject decision, kept free of
// Runner state so it can be table-tested. Ejecting is only ever right for a
// camera card the detector found and the operator (or the autoImportPaths
// allow-list) accepted: isDetection must be true and cardPath must be exactly a card
// volume root (an immediate subdirectory of a cardRoots parent that holds
// no ingest destination -- see isCardVolumeRoot). "Ingest now", "Import
// from folder…" and POST /api/actions/ingest are manual (isDetection
// false) and never eject, whatever path they were given -- a picked folder
// on the edit SSD or the NAS must not take its whole disk offline. And the
// ingest itself must be OK(): nothing failed and nothing deferred.
//
// cardPath must also be a mount point (isMountPoint): a cardRoots entry may
// be an ordinary folder the operator copies cards into, and ejecting one of
// its subfolders would take the disk holding it offline. An error from the
// check means no eject, and is logged.
func shouldAutoEject(autoEject, isDetection bool, cardPath string, cardRoots []string, destRoots []string, summary IngestSummary, isMountPoint func(string) (bool, error)) bool {
	if !autoEject || !isDetection || !summary.OK() || !isCardVolumeRoot(cardPath, cardRoots, destRoots...) {
		return false
	}
	mounted, err := isMountPoint(cardPath)
	if err != nil {
		slog.Warn("auto-eject skipped: cannot tell whether the card path is a mount point",
			"card", agentlog.Sanitize(cardPath), "err", agentlog.Sanitize(err.Error()))
	}
	return err == nil && mounted
}

// Outcome is why Run returned -- specifically, whether the operator asked
// for an update to be installed or a previous one rolled back. Untagged
// (unlike Run itself) so both run_supported.go and run_unsupported.go's
// stub can share the type.
type Outcome struct {
	RestartRequested bool
	AppliedVersion   string
	// RolledBack distinguishes a successful "Roll back to vX" from a
	// forward self-update -- both set AppliedVersion (the version now
	// running after the restart), but the caller's log line should say
	// "rolled back to" rather than "updated to".
	RolledBack bool
}

// SelfUpdater is the subset of the self-update subsystem the tray drives:
// an interface, like Ingester, so this package's only dependency stays
// internal/ingest and it remains unit-testable on any host with no
// network and no go-selfupdate import -- internal/selfupdate pulls in
// golang.org/x/crypto/openpgp transitively (see that package's doc
// comment), which this package has no reason to carry.
type SelfUpdater interface {
	Status() UpdateStatus
	ApplyLatest(ctx context.Context) (string, error)
	// RollbackAvailable reports whether a previously applied version can
	// be restored right now, and if so, which one -- a cheap local
	// filesystem check (internal/selfupdate.HasRollback/PreviousVersion),
	// safe to call on every menu-refresh tick, never a network call.
	RollbackAvailable() (version string, ok bool)
	// Rollback restores the previously applied version. Mirrors
	// ApplyLatest's own contract: the caller is responsible for holding
	// Runner.TryLockIdle for the call's entire duration.
	Rollback(ctx context.Context) (string, error)
}

// UpdateStatus is a structured snapshot of the self-update subsystem's
// state -- what used to be collapsed into a single Status.SelfUpdateNote
// string. Structured so the tray menu can show/hide and enable/disable
// "Install and restart" on UpdateFound directly, rather than parsing
// prose.
type UpdateStatus struct {
	Enabled   bool
	Checked   bool
	CheckedAt time.Time
	// Phase describes the active self-update lifecycle. It is deliberately
	// separate from Note so the native window and tray can render progress
	// without parsing prose. Empty means the updater has not started a pass.
	Phase          string
	StartedAt      time.Time
	CurrentVersion string
	LatestVersion  string
	UpdateFound    bool
	// Unavailable is set once the running version is not semver (e.g. a
	// locally built "dev" binary) -- self-update is structurally
	// impossible for such a build, so callers should stop re-checking.
	Unavailable bool
	Err         error
	// Applied is set to the version string once ApplyLatest has
	// succeeded this session.
	Applied string
	// Warning is set with Applied when the update succeeded but the bundled
	// ExifTool could not be updated with it.
	Warning string `json:"Warning,omitempty"`
	// RolledBack is set together with Applied (and Phase restarting) when
	// the swap that just completed was a rollback to the previous
	// version rather than a forward update, so the restart is logged as
	// "rolled back to" (Outcome.RolledBack).
	RolledBack bool
	// RollbackVersion is the version a rollback would restore, or "" when
	// no previous version is on disk -- filled from
	// SelfUpdater.RollbackAvailable for the window's "Roll back" button.
	RollbackVersion string
}

// Update lifecycle phase values shared by the tray menu, status API, and the
// command-layer self-update implementation. They are wire strings as well as
// display-state identifiers, so callers should compare these constants
// rather than repeating literals.
const (
	UpdatePhaseIdle        = "idle"
	UpdatePhaseChecking    = "checking"
	UpdatePhaseAvailable   = "available"
	UpdatePhaseDownloading = "downloading"
	UpdatePhaseVerifying   = "verifying"
	UpdatePhaseRestarting  = "restarting"
	UpdatePhaseFailed      = "failed"
	// UpdatePhaseRollingBack covers a window-started rollback restoring
	// the previous version's files (the tray menu's own rollback tracks
	// this in its select loop instead).
	UpdatePhaseRollingBack = "rolling-back"
)

// MarshalJSON renders Err as a string -- see IngestSummary.MarshalJSON's
// doc comment for why and how.
func (u UpdateStatus) MarshalJSON() ([]byte, error) {
	type alias UpdateStatus
	return json.Marshal(struct {
		alias
		Err string `json:"Err,omitempty"`
	}{alias: alias(u), Err: errString(u.Err)})
}

// Note renders UpdateStatus as the one-line string the status page shows
// -- the same text startSelfUpdateCheck used to compute directly before
// this type existed.
func (u UpdateStatus) Note() string {
	switch {
	case !u.Enabled:
		return "disabled (selfUpdate.enabled: false in config)"
	case u.Phase != "" && u.Phase != UpdatePhaseAvailable && u.Phase != UpdatePhaseIdle && u.Phase != UpdatePhaseRestarting:
		if u.Err != nil {
			return fmt.Sprintf("%s: %v", u.Phase, u.Err)
		}
		return u.Phase
	case u.Applied != "":
		if u.Warning != "" {
			return fmt.Sprintf("updated to %s -- restarting (%s)", u.Applied, u.Warning)
		}
		return fmt.Sprintf("updated to %s -- restarting", u.Applied)
	case u.Unavailable:
		return "unavailable (not a released build)"
	case u.Err != nil:
		return fmt.Sprintf("check failed: %v", u.Err)
	case !u.Checked:
		return "checking..."
	case u.UpdateFound:
		return fmt.Sprintf("update available: %s -> %s", u.CurrentVersion, u.LatestVersion)
	default:
		return fmt.Sprintf("up to date (%s)", u.CurrentVersion)
	}
}

// RunProgress extends ingest.RunProgress with the 1-based card position
// within a multi-card batch (1 of 1 for a single-card ingest).
type RunProgress struct {
	ingest.RunProgress
	CardIndex int `json:"cardIndex"`
	CardCount int `json:"cardCount"`
}

// CardPosition identifies which card of a batch is being ingested (1-based).
type CardPosition struct {
	Index int
	Count int
}

type cardPositionKey struct{}

// WithCardPosition returns a context carrying the 1-based card position
// (index of count) for Runner.triggerIngest. Values with index < 1,
// count < 1, or index > count fall back to 1 of 1 when read.
func WithCardPosition(ctx context.Context, index, count int) context.Context {
	return context.WithValue(ctx, cardPositionKey{}, CardPosition{Index: index, Count: count})
}

func cardPositionFrom(ctx context.Context) CardPosition {
	if ctx != nil {
		if pos, ok := ctx.Value(cardPositionKey{}).(CardPosition); ok && pos.Index >= 1 && pos.Count >= 1 && pos.Index <= pos.Count {
			return pos
		}
	}
	return CardPosition{Index: 1, Count: 1}
}

// Status is the full snapshot the embedded status page and the tray menu
// both render from. QueueStatus replaced the M2-era QueueStatusStub in
// issue #32 -- see that type's own doc comment for the
// Configured-vs-Err distinction that preserves the "never fabricate a
// number" invariant the stub used to hold as a literal string.
type Status struct {
	WatchDirs []string `json:"watchDirs"`
	// RemovableDriveDetection reports whether this platform polls
	// removable drives directly (Windows) in addition to WatchDirs.
	RemovableDriveDetection bool `json:"removableDriveDetection"`
	// DetectedRemovableDrives lists the removable drives currently detected
	// with media present (Windows only; empty slice elsewhere). Filled by
	// listRemovableDrives (the same hook the card detector uses).
	DetectedRemovableDrives []ingest.RemovableDrive `json:"detectedRemovableDrives"`
	ScratchUsage            ScratchUsage            `json:"scratchUsage"`
	// ServerStorage is the server's ingest-disk free space from the last
	// drain pass's handshake, shown next to ScratchUsage.
	ServerStorage ServerStorage `json:"serverStorage"`
	// DeletedCopies lists local edit copies deleted on this workstation that
	// the server has not been told about yet (waiting on the operator's
	// answer to "Also trash on server?", or a send to retry).
	DeletedCopies []DeletedCopy `json:"deletedCopies,omitempty"`
	// DeletedCopiesReview offers "Hide and review" for DeletedCopies.
	DeletedCopiesReview bool `json:"deletedCopiesReview,omitempty"`
	// LastRemoval is the last pass that removed (or kept) local edit copies
	// of assets the server trashed everywhere.
	LastRemoval *RemovalSummary `json:"lastRemoval,omitempty"`
	QueueStatus QueueStatus     `json:"queueStatus"`
	// EditInbox is the edit inbox folder's state (Enabled false when off).
	EditInbox  editinbox.Status `json:"editInbox"`
	LastIngest *IngestSummary   `json:"lastIngest,omitempty"`
	SelfUpdate UpdateStatus     `json:"selfUpdate"`
	// Paused reflects Runner.Paused() (issue #83) -- manual ingest pause.
	Paused bool `json:"paused"`
	// Busy and BusyCard reflect Runner.Busy() -- shown on the status page
	// and used by the tray menu to disable "Install and restart" while an
	// ingest is running (see Runner.TryLockIdle for the actual gate this
	// only mirrors for display).
	Busy     bool   `json:"busy"`
	BusyCard string `json:"busyCard,omitempty"`
	// BusySince is when the current ingest started (zero when not
	// busy; reset to the zero value at ingest completion, not left
	// stale at the last start time, so the status page's "Running…
	// since HH:MM:SS" line cleanly hides the indicator when the
	// tray is idle -- issue #109 / audit B-17 follow-up).
	BusySince time.Time `json:"busySince,omitempty"`
	// IngestProgress is the most recent progress sample from an in-flight
	// ingest (DualWrite/WriteLocal/Verify), or nil when idle.
	IngestProgress *ingest.ProgressEvent `json:"ingestProgress,omitempty"`
	// RunProgress is the overall run-level progress from an in-flight
	// ingest (files done/total, source bytes done/total, worked bytes, start
	// time, and 1-based card position), or nil when idle.
	RunProgress *RunProgress `json:"runProgress,omitempty"`
	// IngestCancelRequested is true once Runner.CancelIngest has asked the
	// in-flight ingest to stop; it is still finishing its current file.
	IngestCancelRequested bool `json:"ingestCancelRequested,omitempty"`
	// HandshakeOK surfaces the most recent DrainSummary.HandshakeOK to the
	// status page -- the operator's most basic "is the server reachable?"
	// signal, which DrainSummary already computes but never exposed. False
	// when no drain has run yet (see HasDrained for that distinction);
	// this is the single source of truth for the "Server connection"
	// section's reachable/unreachable label, so the template does not
	// reach into QueueStatus.LastDrain directly.
	HandshakeOK bool `json:"handshakeOk"`
	// LastHandshakeAt is the timestamp of the most recent successful
	// drain pass. Zero means "never drained" -- the status page
	// template suppresses the line in that case. Mirrors
	// DrainSummary.LastHandshakeAt (issue #109 follow-up).
	LastHandshakeAt time.Time `json:"lastHandshakeAt,omitempty"`
	// HasDrained is true once at least one drain pass has completed in
	// this session -- the "have we ever heard from the server?" signal
	// the Server connection section uses to distinguish "no drain run
	// yet" from "last drain: handshake failed". Independent of
	// HandshakeOK on purpose: a never-drained install is neither
	// "reachable" nor "unreachable", it's "unknown".
	HasDrained bool `json:"hasDrained"`
	// AccountNotice is AccountDisabledMessage while the server refuses this
	// device because its owner's account is disabled, else empty.
	AccountNotice string `json:"accountNotice,omitempty"`
	// UpdateRequired is "Update required: server needs vX" while this build
	// is older than the server's minClientVersion, else empty.
	UpdateRequired string `json:"updateRequired,omitempty"`
	// InFlightDrain reports whether a drain pass is currently running.
	InFlightDrain bool `json:"inFlightDrain"`
	// InFlightPrune reports whether a prune pass is currently running.
	InFlightPrune bool `json:"inFlightPrune"`
	// InFlightProbe reports whether a server-reachability check
	// (TriggerServerProbe) is currently running. Not consumed by the
	// Wails window today (it tracks "Test connection" busy state
	// client-side, in its own inFlightActions set), but kept for parity
	// with InFlightDrain/InFlightPrune above -- any future consumer of
	// Status() (a tray menu item, a second window) gets it for free.
	InFlightProbe bool `json:"inFlightProbe"`
	// Integrations is RUNTIME state only, ordered by the compile-time
	// Integrations() registry so the status page and (a later PR's) menu
	// render in the same order every time. Config state (enabled, dry
	// run, configured paths) comes from Settings.Snapshot(), never from
	// here -- Runner never reads config.
	Integrations []IntegrationStatus `json:"integrations,omitempty"`
	// Hooks is Integrations' counterpart for installable script hooks
	// (DaVinci Resolve's render hook, issue #60) -- a SEPARATE list, not
	// folded into Integrations, since a hook has no CatalogSyncConfig and
	// isn't in Integrations()'s own registry (see HookID's own doc
	// comment). Ordered by the compile-time Hooks() registry.
	Hooks []HookStatus `json:"hooks,omitempty"`
	// ConfigIncomplete is true when required config fields are missing
	// (server.apiKey, server.baseUrl, ingest.archiveRoot, etc.). The
	// tray starts anyway -- it shows a "not configured" icon and menu
	// state, and the user configures through the Settings menu.
	ConfigIncomplete bool `json:"configIncomplete"`
	// UploadMode is ingest.uploadStream: the window offers "Upload in
	// place" for a folder import only then.
	UploadMode    bool     `json:"uploadMode"`
	MissingFields []string `json:"missingFields,omitempty"`
	// ConfigRevision increments every time the running config is (re)applied
	// (startup and every reload). The window compares it with the revision
	// its settings form was loaded at, so a change made elsewhere (a
	// deep-link pair in the tray, a hand edit + reload) refreshes the form.
	ConfigRevision int64 `json:"configRevision"`
	// ServerProbe is the most recent on-demand "Test connection" result
	// (nil if none has run yet this session, including the automatic
	// startup/periodic checks -- see cmd/branchdam-agent's serverProbeInterval
	// wiring). Deliberately independent of HandshakeOK/HasDrained above:
	// those two require offline.queueDbPath to be configured at all (see
	// QueueStatus.Configured's own doc comment); ServerProbe does not, and
	// is what the status page renders as the Server card's reachability
	// pill instead.
	ServerProbe *ProbeResult `json:"serverProbe,omitempty"`
	// SettlingVolumes lists detected non-mount-point folders currently
	// waiting to stop changing before ingest (ingest.settleSecs). Sorted
	// for stable output.
	SettlingVolumes []string `json:"settlingVolumes,omitempty"`
	// UploadPausedMetered is true when ingest.pauseUploadOnMetered is on
	// and the last metered probe reported a metered connection (or
	// failed -- shown fail-closed, like the drain gate). Read from an
	// asynchronously refreshed cache so Status() never blocks on the
	// probe; see metered.go. Display only: TriggerDrain probes for itself.
	UploadPausedMetered bool `json:"uploadPausedMetered"`
	// Telemetry is the outcome of the most recent TriggerTelemetry attempt
	// (nil before the first attempt).
	Telemetry *TelemetryStatus `json:"telemetry,omitempty"`
}

// Runner owns the state a tray-resident process needs: the ingest engine
// to drive, which directories to describe as "watched," and the outcome of
// the most recent ingest run. It has no UI imports -- run_supported.go
// wraps one in the actual systray.Run(...) call.
type Runner struct {
	// inbox is the edit inbox wiring (editinbox.go), guarded by mu.
	inbox editInboxState

	// gate is held for the ENTIRE duration of an IngestCard call. It
	// serializes the tray's two ingest paths (a menu click and the
	// card-detection watch loop) -- nothing did before this field
	// existed, and two concurrent IngestCard runs over the same card
	// root race internal/ingest's destination-collision resolution and
	// can mint spurious "_2" copies, a real bug independent of
	// self-update. It also doubles as the self-update gate: TryLockIdle
	// below acquires this same mutex without blocking, so "Install and
	// restart" can refuse outright while a card is mid-copy instead of
	// queuing behind it. Reconfigure holds it too, for the same reason:
	// ingester/watchDirs/scratchDir must never change out from under a
	// card mid-copy.
	gate sync.Mutex
	// gateHeld mirrors the reservation state for the select loop's quit
	// guard. It is separate from Busy(): a self-update owns gate before any
	// ingest status is published, so Busy/UpdateStatus snapshots have a
	// small but real gap.
	gateHeld atomic.Bool

	// reconfigMu guards reconfigPending/reconfigWaiting/reconfigApplying: the
	// newest Reconfigure call not yet applied (it waits for gate while an
	// ingest or a self-update holds it), whether a goroutine is already
	// waiting to apply it, and whether applyPendingReconfigAndUnlock is
	// currently applying a taken entry. Never held across gate.
	reconfigMu       sync.Mutex
	reconfigPending  *pendingReconfig
	reconfigWaiting  bool
	reconfigApplying bool

	// drainMu is a SEPARATE mutex from gate, deliberately -- see
	// TriggerDrain's doc comment for why a drain pass must never be
	// blocked by (or block) an ingest or a self-update apply.
	drainMu sync.Mutex

	// probeMu is its own dedicated mutex, same reasoning as drainMu: a
	// server-reachability check must never be blocked by (or block) an
	// ingest, a drain/prune pass, or a self-update apply. See
	// TriggerServerProbe's own doc comment for why it is also
	// deliberately not gated on ConfigIncomplete the way TriggerDrain/
	// TriggerPrune are.
	probeMu sync.Mutex

	// accountDisabled -- see noteAccountState (account.go).
	accountDisabled atomic.Bool

	// versionCheck and updateRequiredLogged -- see updaterequired.go.
	versionCheck         atomic.Pointer[versionCheck]
	updateRequiredLogged atomic.Bool

	// telemetry is the POST /api/v1/agent/telemetry wiring -- see
	// telemetry.go.
	telemetry telemetryDeps

	// scratchUsageMu is its own dedicated mutex, same reasoning as
	// drainMu/probeMu above -- but here the concern isn't lock ordering
	// with an ingest/drain/update, it's that Status() must NEVER call the
	// underlying OS stat (diskUsage) synchronously at all: statfs(2)/
	// GetDiskFreeSpaceEx on an unmounted network share can hang
	// uninterruptibly, with no context to bound it the way
	// statusQueueReadTimeout bounds the queue.db read below -- and
	// Status() runs on every tray menu refresh tick (5s) AND every
	// status-page request, so a single hung scratch-dir stat would freeze
	// the whole tray menu, including Quit. refreshScratchUsage is the
	// only writer; scratchUsageSnapshot (Status()'s own reader) only ever
	// returns the last completed reading and kicks a background refresh,
	// never blocks on one.
	scratchUsageMu sync.Mutex
	// scratchUsageDir is the path the CURRENT scratchUsage/scratchUsageAt
	// reading is actually for -- compared against the live scratchDir on
	// every read (not just a TTL check) so a Reconfigure to a new
	// localEditRoot can never show the OLD path's numbers relabeled as
	// the new path's, even transiently within the staleness window.
	scratchUsageDir string
	scratchUsage    ScratchUsage
	scratchUsageAt  time.Time
	// scratchUsageInFlightDir is the dir a refresh goroutine is CURRENTLY
	// running for, or "" when none is -- keyed by directory, not a bare
	// bool, so a stat hung on some OLD (possibly unreachable) path can
	// never block a refresh for a NEW one after a Reconfigure: the whole
	// point of this async design is to survive a stat that never returns,
	// and a single shared in-flight flag would let exactly that hang
	// silently freeze visibility of a brand new, perfectly healthy path
	// too (review finding on this PR). refreshScratchUsage additionally
	// checks this field still names ITS OWN dir before writing its
	// result, so a late-arriving result from an abandoned dir can never
	// clobber whatever the CURRENT dir's own refresh already wrote.
	scratchUsageInFlightDir string

	// paused tracks whether manual ingest pause is active (shoot-mode, issue #83).
	// Session-only, never persisted.
	paused atomic.Bool
	// pausedInserts holds card volumes the detector reported as inserted
	// while paused (guarded by mu). The detector only reports a volume
	// once per insertion, so without this a card inserted mid-pause was
	// never offered at all; SetPaused(false) offers the ones still
	// present (see offerCardsHeldDuringPause).
	pausedInserts map[string]bool
	// quitting is set once Quit is requested (see SetQuitting).
	quitting atomic.Bool

	// detectedVolumes is the volume set the detector last reported
	// (inserted and not since removed), guarded by mu. A restarted
	// detector (ReconfigureDetector) starts from it, so a reload while
	// paused or not never reports an already-handled card as a new
	// insertion. "Handled" means reported, whatever the ingest outcome
	// (config incomplete, a failed IngestCard, a gate error): a reload is
	// not an insertion. Re-inserting the card or "Ingest now" offers it
	// again. The exception is an offer the restart itself cut off
	// (forgetDetected).
	detectedVolumes map[string]bool
	// removals counts, per path, the volumes the detector has seen go
	// (guarded by mu); see forgetRemoved.
	removals map[string]uint64
	// ejecting is the volume auto-eject is working on (guarded by mu); see
	// ejectHoldingPath.
	ejecting string

	// mu guards every field below, including ingester/watchDirs/
	// scratchDir -- unlike before issue #31's settings menu, these are no
	// longer set once at construction and left alone; Reconfigure can
	// swap them at any time the tray is running.
	mu            sync.Mutex
	ingester      Ingester
	watchDirs     []string
	scratchDir    string // LocalEditRoot -- see scratchUsageMu's own block above for how its disk usage is measured.
	last          *IngestSummary
	busy          bool
	busyCard      string
	busySince     time.Time
	onPauseChange func(paused bool)
	// ingestStop asks the in-flight ingest to stop at the next file
	// boundary (ingest.WithFileBoundaryCancel); nil while no ingest holds
	// gate. ingestStopRequested records that CancelIngest called it, for
	// Status().IngestCancelRequested ("stopping after the current file").
	ingestStop          context.CancelFunc
	ingestStopRequested bool

	// lastProgress records the most recent progress sample from an in-flight
	// IngestCard call (DualWrite/WriteLocal/Verify). Cleared when idle.
	lastProgress atomic.Pointer[ingest.ProgressEvent]
	// lastRunProgress records the most recent overall-run progress snapshot
	// from an in-flight ingest; cleared at start and end of each run.
	lastRunProgress atomic.Pointer[RunProgress]

	// importClient and activeImport report live import progress snapshots
	// to PUT /api/v1/agent/imports/{runId} for online runs.
	importClient         ImportProgressClient
	activeImport         *importReporter
	importReportInterval time.Duration
	importReportTimeout  time.Duration

	// queueReader/drainer/pruner are nil-able (issue #32): nil means "not
	// configured" (no offline.queueDbPath, or prune.enabled is false),
	// the honest signal QueueStatus.Configured/PruneEnabled surface --
	// never treated as an error. Set once via SetQueueDeps, not swapped by
	// Reconfigure: unlike ingester/watchDirs/scratchDir, queue.db is
	// opened once at tray startup (cmd/branchdam-agent/tray.go) and its
	// path is not one of the fields issue #31's settings menu can edit, so
	// there is nothing here that needs to survive a live config reload.
	queueReader   QueueReader
	drainer       Drainer
	pruner        Pruner
	localDelete   localDeleteState
	resort        resortState
	release       releaseState
	lastDrain     *DrainSummary
	lastPrune     *PruneSummary
	inFlightDrain bool
	inFlightPrune bool

	// probe/lastProbe/inFlightProbe mirror drainer/lastDrain/inFlightDrain's
	// own shape (see SetServerProbe/TriggerServerProbe), but wired
	// independently of the offline queue: probe is set whenever the server
	// is configured at all (server.baseUrl/apiKey/agentId), not only when
	// offline.queueDbPath is also set. Re-registered on every settings
	// reload, unlike queueReader/drainer/pruner, since rotating
	// server.apiKey or server.baseUrl must not leave this probing a stale
	// client indefinitely -- the same staleness class SetIntegrationSyncers'
	// own doc comment describes for issue #57.
	probe         ServerProbe
	lastProbe     *ProbeResult
	inFlightProbe bool

	// onSuccessfulHandshake is invoked after every TriggerDrain pass
	// whose HandshakeOK is true, with the just-stamped
	// summary.LastHandshakeAt as its argument. Wired by runTrayCmd to
	// internal/runtime.Save so the freshness signal the status page
	// renders as "last handshake: <since> ago" survives a tray
	// restart (issue #149 / audit F-13 cross-session half). The
	// callback is allowed to return an error -- failing to write
	// runtime.json (disk full, permission revocation) must not block
	// the drain pass, and a panicking callback is caught and
	// recovered by the TriggerDrain hook site. Both the field and the
	// setter/seed follow the same one-time-wired-after-construction
	// shape as SetQueueDeps and SetErrorNotifier: the drain timer
	// calls into this hook from a goroutine the tray owns, so a
	// mid-flight swap is rare but not undefined, and the setter takes
	// r.mu to be consistent with the rest of the Runner's setters.
	//
	// Stored in an atomic.Pointer so the TriggerDrain hook site can
	// read it without holding r.mu (the save may be slow on a
	// network share; holding r.mu across a slow Save would block
	// the next drain pass's r.lastDrain write and the carry-forward
	// key off r.lastDrain, breaking Key Invariant 9's
	// serialization contract). An atomic read is a free snapshot
	// of the current callback, with no torn-write window during a
	// SetOnSuccessfulHandshake swap.
	onSuccessfulHandshake atomic.Pointer[func(time.Time) error]

	// onSuccessfulSync is invoked after every TriggerSync pass that
	// actually ran (ran == true) and returned no error, with the
	// integration ID and just-stamped summary.At. Wired by runTrayCmd to
	// internal/runtime.Save so the periodic scheduler does not re-run a
	// recent sync on every tray restart. Same non-blocking/panic-safe
	// contract as onSuccessfulHandshake above.
	onSuccessfulSync atomic.Pointer[func(IntegrationID, time.Time) error]

	// syncers is nil-able per ID (issue #57), same contract as drainer/
	// pruner above: an absent entry is "not configured" -- disabled, or
	// enabled but missing a required config field -- never an error. Set
	// via SetIntegrationSyncers, which (unlike queueReader/drainer/pruner)
	// IS re-called on every settings reload, since an integration's
	// enabled/dry-run/configured state can change at any time the tray is
	// running, not just at startup.
	syncers map[IntegrationID]IntegrationSyncer
	// syncInFlight tracks in-progress Sync calls PER ID, deliberately not
	// a single shared mutex like drainMu: two different integrations (e.g.
	// luminar and a future lrcat) must never block each other, only
	// concurrent passes for the SAME id. See TriggerSync's own doc
	// comment for why this shares neither gate nor drainMu.
	syncInFlight map[IntegrationID]bool
	lastSync     map[IntegrationID]*SyncSummary

	// hookInstallers/hookInFlight/hookState mirror syncers/syncInFlight/
	// lastSync's own shape exactly (issue #60), one map keyed by HookID
	// instead of IntegrationID -- a hook is a separate concept (see
	// HookID's own doc comment), not a slot in the integrations maps
	// above. hookState is populated via SetHookState at tray startup and
	// updated by TriggerHookInstall on completion -- NEVER computed live
	// from Status() or a refresh tick; see SetHookState's own doc
	// comment for why.
	hookInstallers map[HookID]HookInstaller
	hookInFlight   map[HookID]bool
	hookState      map[HookID]*HookState

	// ingestGate gates card ingest on detection (issue #79). Nil means
	// always proceed (used by tests and headless CLI).
	ingestGate IngestGate
	// skipped holds the in-memory session-scoped ignore set of volumes
	// the operator dismissed with "Skip this time" (issue #79).
	skipped map[string]bool
	// notifier emits user-facing OS desktop notifications (issue #79).
	notifier func(title, message string)
	// archiveRoot is the configured ingest.archiveRoot destination path,
	// probed before an online ingest pass.
	archiveRoot string
	// archiveProber is the probe function called by TriggerIngest to verify
	// reachability before attempting an online dual-write ingest pass.
	archiveProber ArchiveProber
	// uploadMode is ingest.uploadStream: a failed probe then runs
	// IngestCard with an unreachable hold (every upload queued), never
	// IngestCardOffline.
	uploadMode bool
	// inPlaceChooser asks the operator how "Import from folder…" should
	// ingest the picked folder (SetInPlaceChooser); nil never asks.
	inPlaceChooser InPlaceChooser
	// offlineFallbackOff withholds NAS mode's IngestCardOffline fallback
	// even with a queue open: offline.tier0ContainerRoot, which offline
	// ingest needs, is unset (SetOfflineFallback).
	offlineFallbackOff bool
	// notifyError is called when an ingest fails (e.g. NAS unreachable with
	// no offline queue configured).
	notifyError func(title, message string)

	// detectorMu guards detectorCancel, detectorDone, and detectorBaseCtx
	// (issue #78) across ReconfigureDetector / Reconfigure / StopDetector calls.
	// It does not guard the detector settings on its own: detectorInterval,
	// detectorSettle and detectorRequireDCIM are written holding both
	// detectorMu and mu, and may be read holding either.
	detectorMu       sync.Mutex
	detectorCancel   context.CancelFunc
	detectorDone     chan struct{}
	detectorBaseCtx  context.Context
	detectorInterval time.Duration
	// detectorSettle is how long a detected non-mount-point folder must
	// stop changing before it is offered for ingest (0 disables). Written
	// holding detectorMu and mu, read holding either; picked up on the next applied
	// Reconfigure, same as detectorInterval.
	detectorSettle time.Duration
	// detectorLive is the running detector and the settings it was built
	// with (guarded by mu, not detectorMu, so a Reconfigure holding the
	// gate can cancel it). A reload that changes any of them restarts the
	// detector when its Reconfigure is applied, never while an ingest holds
	// the gate -- see cancelDetectorIfOutdated.
	detectorLive detectorRun
	// detectorListFn overrides selectCardVolumes for tests driving the
	// real ReconfigureDetector loop. Guarded by detectorMu.
	detectorListFn func() ([]string, error)
	// detectorIdentityFn overrides ingest.ReadVolumeID for tests, and
	// detectorIdentities carries its answers from one detector to the next.
	// Guarded by detectorMu; the map belongs to the running detector.
	detectorIdentityFn func(path string) ingest.VolumeID
	detectorIdentities map[string]ingest.VolumeID

	// settling holds detected non-mount-point folders waiting to stop
	// changing before ingest (guarded by mu).
	settling map[string]settlingEntry
	// nowFn overrides time.Now for settle tests (guarded by mu).
	nowFn func() time.Time

	// detectorRequireDCIM is the latest SetDetectorRequireDCIM value
	// (written under detectorMu and mu). "Ingest now" and the resume offer read it
	// at once; a running detector picks it up on its deferred restart.
	detectorRequireDCIM  bool
	onCardIngested       func()
	detectorErrHandler   func(err error)
	pauseUploadOnMetered bool
	isMeteredFn          func() (bool, error)
	// meteredCache is the display-only, asynchronously refreshed copy of
	// the metered probe -- see metered.go.
	meteredCache meteredCache

	// autoEject gates OS-level safe eject after verified ingest (issue #87).
	autoEject bool
	ejectFn   func(mountPath string) error
	// isMountPointFn gates ejectFn: only a path that is itself a mount
	// point is ever ejected.
	isMountPointFn func(path string) (bool, error)

	// configIncomplete tracks whether required config fields are missing.
	// The tray starts anyway in "setup mode" -- ingest is blocked, and
	// the icon/menu show a "not configured" state.
	configIncomplete bool
	missingFields    []string
	configRevision   int64

	// confirmDestructive controls whether destructive menu actions
	// (drain, prune, install-and-restart, rollback) show a confirmation
	// dialog. Updated live via SetConfirmDestructive when the operator
	// toggles the Settings checkbox.
	confirmDestructive bool
}

// NewRunner builds a Runner over ingester, describing watchDirs (typically
// the configured ingest.cardRoots) and scratchDir (ingest.localEditRoot)
// in the status snapshot.
func NewRunner(ingester Ingester, watchDirs []string, scratchDir string) *Runner {
	r := &Runner{
		ingester:         ingester,
		watchDirs:        append([]string(nil), watchDirs...),
		scratchDir:       scratchDir,
		detectorInterval: ingest.DefaultPollInterval,
		detectorSettle:   DefaultSettleDuration,
		skipped:          map[string]bool{},
		syncInFlight:     map[IntegrationID]bool{},
		lastSync:         map[IntegrationID]*SyncSummary{},
		hookInFlight:     map[HookID]bool{},
		hookState:        map[HookID]*HookState{},
		ejectFn:          eject.Eject,
		isMountPointFn:   eject.IsMountPoint,
	}
	r.wireProgress(ingester, CardPosition{Index: 1, Count: 1})
	return r
}

// Paused reports whether manual ingest pause is active (shoot-mode, issue #83).
func (r *Runner) Paused() bool {
	return r.paused.Load()
}

// holdPausedInserts records volumes the detector reported while paused,
// and forgets removed ones so a card pulled mid-pause is never offered.
// Reports whether diff.Inserted was held (the tray was paused). The pause
// check and the record happen under one r.mu critical section, and
// offerCardsHeldDuringPause takes the set under r.mu after flipping
// paused, so an insertion racing a resume is offered exactly once: either
// held here and offered by the resume, or not held and ingested by the
// detector itself.
func (r *Runner) holdPausedInserts(diff ingest.Diff) (held bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, v := range diff.Removed {
		delete(r.pausedInserts, v)
	}
	if !r.paused.Load() {
		return false
	}
	for _, v := range diff.Inserted {
		if r.pausedInserts == nil {
			r.pausedInserts = map[string]bool{}
		}
		r.pausedInserts[v] = true
	}
	return true
}

// recordDetected keeps detectedVolumes in step with the detector's
// reports; see that field.
func (r *Runner) recordDetected(diff ingest.Diff) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, v := range diff.Removed {
		delete(r.detectedVolumes, v)
	}
	for _, v := range diff.Inserted {
		if r.detectedVolumes == nil {
			r.detectedVolumes = map[string]bool{}
		}
		r.detectedVolumes[v] = true
	}
}

// forgetDetected drops path from detectedVolumes, for an offer that ended
// with the detector's context cancelled before the card was skipped or its
// ingest began. The restarted detector then reports it as inserted again.
func (r *Runner) forgetDetected(path string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.detectedVolumes, path)
}

// offerCardsHeldDuringPause runs, in its own goroutine, a detection-style
// ingest (TriggerDetectedIngest: skip set, IngestGate confirmation or
// allow-list) for every volume held by holdPausedInserts that the current
// card-volume selection still reports as present. Asynchronous because
// SetPaused is called from the tray's menu loop and from the status API;
// the volume listing and the gate's dialog must block neither. A volume
// that was already present before the pause is not re-offered -- the
// detector reported it (and it was handled) before pausing. If the tray is
// paused again part-way through, the remaining volumes are held again.
func (r *Runner) offerCardsHeldDuringPause() {
	r.mu.Lock()
	held := r.pausedInserts
	r.pausedInserts = nil
	r.mu.Unlock()
	if len(held) == 0 {
		return
	}
	go func() {
		r.mu.Lock()
		cardRoots := append([]string(nil), r.watchDirs...)
		destRoots := []string{r.archiveRoot, r.scratchDir, r.inbox.dir}
		r.mu.Unlock()
		r.detectorMu.Lock()
		requireDCIM := r.detectorRequireDCIM
		settleWait := r.detectorSettle
		listFn := r.detectorListFn
		ctx := r.detectorBaseCtx
		r.detectorMu.Unlock()
		if ctx == nil {
			ctx = context.Background()
		}

		var present []string
		if listFn != nil {
			present, _ = listFn()
		} else {
			present, _ = selectCardVolumes(cardRoots, requireDCIM, destRoots...)
		}
		var offer []string
		for _, v := range present {
			if held[v] {
				offer = append(offer, v)
			}
		}
		if r.paused.Load() && r.holdPausedInserts(ingest.Diff{Inserted: offer}) {
			return
		}
		// Batch positions below cover only the immediately offered volumes; any
		// deferred to settling get their own positions when offerDetected
		// releases them, matching the live detection path.
		offer = r.partitionForSettle(offer, settleWait)
		// Stamped now: a later card waits here behind the earlier imports,
		// and may be swapped meanwhile.
		for i, o := range r.detectedOffers(offer) {
			if r.paused.Load() && r.holdPausedInserts(ingest.Diff{Inserted: offer[i:]}) {
				return
			}
			r.TriggerDetectedIngest(o.context(ctx), o.path)
			r.mu.Lock()
			cb := r.onCardIngested
			r.mu.Unlock()
			if cb != nil {
				cb()
			}
		}
	}()
}

// ConfigIncomplete reports whether the tray is currently running with a
// config missing required fields. Mirrors ConfirmDestructive's pattern of
// a locked getter over the field it guards -- triggerIngest, TriggerDrain,
// and TriggerPrune all call this instead of reading r.configIncomplete
// directly, since SetConfigIncomplete can be called concurrently from the
// settings-reload goroutine while any of the three run on their own.
func (r *Runner) ConfigIncomplete() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.configIncomplete
}

// ConfirmDestructive returns whether destructive menu actions require
// confirmation. Read fresh at each gate site so the Settings toggle
// takes effect immediately.
func (r *Runner) ConfirmDestructive() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.confirmDestructive
}

// UploadMode reports whether ingest.uploadStream is on, the only mode in
// which an import can be done in place.
func (r *Runner) UploadMode() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.uploadMode
}

// InPlaceChooser asks how a folder picked with "Import from folder…" is
// imported: inPlace uploads the files from where they are (no local copy),
// otherwise they are copied into the local edit root first, as a card is.
// proceed is false when the operator closed the question: nothing is
// imported then.
type InPlaceChooser func(ctx context.Context, folder string) (inPlace, proceed bool)

func (r *Runner) chooseInPlace() InPlaceChooser {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.uploadMode {
		return nil
	}
	return r.inPlaceChooser
}

// IngestNowVolumes returns the card volumes the "Ingest now" menu item
// should ingest: every volume currently mounted under the configured
// cardRoots that the detector would report (honouring requireDCIM), minus
// any volume that holds the archive or local edit root. WatchDirs itself
// is the list of PARENT directories (/Volumes, /media/$USER) and must never
// be ingested directly -- that walks every mounted disk, the NAS included.
func (r *Runner) IngestNowVolumes() []string {
	r.mu.Lock()
	cardRoots := append([]string(nil), r.watchDirs...)
	destRoots := []string{r.archiveRoot, r.scratchDir, r.inbox.dir}
	r.mu.Unlock()
	r.detectorMu.Lock()
	requireDCIM := r.detectorRequireDCIM
	r.detectorMu.Unlock()
	kept, excluded := selectCardVolumes(cardRoots, requireDCIM, destRoots...)
	for _, v := range excluded {
		slog.Info("tray: Ingest now is skipping a volume that holds the archive or local edit root",
			"volume", agentlog.Sanitize(v))
	}
	return kept
}

// ingestNowEmptyMessage is the notification "Ingest now" shows when
// IngestNowVolumes found nothing to ingest. With no cardRoots configured
// there is nowhere to look, so "no card found" would mislead -- point the
// operator at the setting instead.
func ingestNowEmptyMessage(cardRoots []string) string {
	if len(cardRoots) == 0 && !removableDriveDetection {
		return "No card folders are configured -- add one under Settings > Card mount folders"
	}
	return "No camera card found to ingest"
}

// WatchDirs returns a defensive copy of the directories currently
// described as watched -- run_supported.go's menu rendering and its
// "Ingest now" worker both read this rather than a raw field, since
// Reconfigure can change it while the tray is running.
func (r *Runner) WatchDirs() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.watchDirs...)
}

// ErrGateBusy is TriggerIngestNoWait's answer when something else (another
// ingest, a prune pass, a self-update) holds Runner.gate.
var ErrGateBusy = errors.New("tray: an ingest, prune or update holds the gate")

// CancelIngest asks the in-flight ingest, if any, to stop after its current
// file and its sidecars, and reports whether there was one to stop. Those
// files finish copying, verifying and registering or queueing. The
// summary then reports Canceled, the card is not
// auto-ejected, and a later ingest of the same card resumes where this one
// stopped (already-ingested files are skipped). Deliberately not a pause
// gate: it never touches Paused(), and it does not take gate, so it can
// never block behind (or deadlock with) the ingest it is stopping.
func (r *Runner) CancelIngest() bool {
	// A re-sort plan holds the gate while it hashes; stopping it is the same
	// "stop what is running" request.
	planStopped := r.cancelResortPlan()
	planStopped = r.cancelRelease() || planStopped
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.ingestStop == nil {
		return planStopped
	}
	r.ingestStop()
	r.ingestStopRequested = true
	return true
}

func (r *Runner) setBusy(busy bool, cardPath string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.busy = busy
	r.busyCard = cardPath
	if busy {
		r.busySince = time.Now()
	} else {
		r.lastProgress.Store(nil)
		r.lastRunProgress.Store(nil)
		// Reset busySince to the zero value when the ingest finishes so
		// Status().BusySince returns a "never" sentinel rather than a
		// stale timestamp from the last completed ingest. The zero
		// time.Time is the same "never" pattern the template uses for
		// LastHandshakeAt below; the status page's "Running… since
		// HH:MM:SS" line keys off busy && !busySince.IsZero() so the
		// reset cleanly hides the indicator when the tray is idle
		// (issue #109 / audit B-17 follow-up).
		r.busySince = time.Time{}
	}
}

// Busy reports whether an ingest is in flight right now, without waiting
// for it -- cheap enough for the tray's 5s menu-refresh tick and the
// status page's per-request render.
func (r *Runner) Busy() (cardPath string, since time.Time, busy bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.busyCard, r.busySince, r.busy
}

// TryLockIdle acquires the same gate TriggerIngest holds, WITHOUT
// blocking -- ok is false when an ingest is currently in flight. The
// caller MUST call the returned release func exactly once when done, and
// should hold it for the entire duration of whatever must not race a
// concurrent ingest (self-update's whole download-and-apply window, not
// just the instant of the check): sampling Busy() before a multi-minute
// download would still let a card inserted mid-download start an ingest
// that a binary swap then writes underneath. Holding gate for that whole
// window is what makes the invariant actually hold rather than merely be
// checked.
func (r *Runner) TryLockIdle() (release func(), ok bool) {
	if !r.gate.TryLock() {
		return nil, false
	}
	r.gateHeld.Store(true)
	return r.unlockGate, true
}

// GateHeld reports whether the shared ingest/update reservation is held.
// Unlike Busy, this covers the short interval after a self-update acquires
// the gate and before it publishes its downloading phase.
func (r *Runner) GateHeld() bool { return r.gateHeld.Load() }

func (r *Runner) lockGate() {
	r.gate.Lock()
	r.gateHeld.Store(true)
}

// tryLockGate is lockGate without waiting: false when the gate is held.
func (r *Runner) tryLockGate() bool {
	if !r.gate.TryLock() {
		return false
	}
	r.gateHeld.Store(true)
	return true
}

func (r *Runner) unlockGate() {
	// Clear the marker before unlocking. A new owner can only acquire the
	// mutex after this point, so it cannot be overwritten by this release.
	r.gateHeld.Store(false)
	r.gate.Unlock()
}

// SeedLastHandshakeAt pre-populates the in-memory carry-forward
// state with a prior successful handshake, so a tray that loaded a
// persisted runtime.json at startup can render the status page's
// "last handshake: <since> ago" line before the first in-session
// drain pass runs (issue #149 / audit F-13 cross-session half).
//
// A zero time.Time is treated as the "never" sentinel and is a
// no-op: a fresh install that loaded an empty runtime state file
// (or no file at all) must not pre-populate lastDrain with the
// zero time, which the template's
// {{ if not .Status.LastHandshakeAt.IsZero }} guard already
// suppresses but the test pins as a stronger invariant.
//
// If a real drain pass has already completed in this session
// (r.lastDrain != nil), the seed is silently ignored: a fresh
// in-memory signal from the running tray is always more accurate
// than whatever the runtime.json file held, and overwriting it
// with a stale persisted stamp would briefly regress the status
// page to an older "successful Nh ago" line during the few
// milliseconds between NewRunner returning and Seed being called.
//
// The guard is "r.lastDrain == nil || r.lastDrain.LastHandshakeAt
// is zero" -- not just "r.lastDrain == nil" -- because the drain
// timer can fire between NewRunner returning and Seed being called
// (a 5s drain cadence on an offline server would, with high
// probability, hit this race on a fresh install: NewRunner, then
// SetQueueDeps + go startPeriodic, then the wiring code that calls
// Seed). A failed first-drain pass leaves r.lastDrain non-nil with
// a zero LastHandshakeAt, and keying the guard on the carry-forward
// invariant (Key Invariant 11: "r.lastDrain != nil &&
// !r.lastDrain.LastHandshakeAt.IsZero()") means the seed wins
// whenever the in-memory state does not already have a successful
// stamp. Otherwise a 5s blip on the first post-restart drain pass
// would silently drop the cross-restart signal this whole PR exists
// to defend.
//
// The seeded DrainSummary has HandshakeOK set to false, not true:
// the seeded stamp is from a *prior session's* successful
// handshake, and Status().HandshakeOK is the *current session's*
// "last drain: handshake OK" signal. A pre-seed HandshakeOK=true
// would briefly lie about the current session during the 0-5s
// window before the drain timer's first tick. The first in-session
// drain pass (successful or not) is what flips HandshakeOK to its
// honest current-session value; the seed only contributes the
// cross-session freshness stamp.
func (r *Runner) SeedLastHandshakeAt(t time.Time) {
	if t.IsZero() {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.lastDrain != nil && !r.lastDrain.LastHandshakeAt.IsZero() {
		return
	}
	r.lastDrain = &DrainSummary{
		At:              t,
		HandshakeOK:     false,
		LastHandshakeAt: t,
	}
}

// PauseUploadOnMetered reports whether pause-on-metered is currently enabled.
func (r *Runner) PauseUploadOnMetered() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.pauseUploadOnMetered
}

// UploadGate reports whether queued uploads must be held back right now. It
// holds (true, nil) while the tray is paused, so a Pause during a running
// drain pass stops further queued uploads (the one in flight still
// finishes). Otherwise it reads the live pauseUploadOnMetered setting and
// the runner's metered probe (the isMeteredFn override, else
// netgate.IsMetered) at call time: with the setting off it returns
// (false, nil) without probing. A probe error fails closed -- it is returned
// together with metered = true, so the result is safe to act on without
// checking err. TriggerDrain asks it once per pass and the queue drainer
// hands it to Drain (ingest.WithUploadGate) so it is asked again before
// each upload.
func (r *Runner) UploadGate() (metered bool, err error) {
	if r.paused.Load() {
		return true, nil
	}
	r.mu.Lock()
	pauseMetered := r.pauseUploadOnMetered
	isMetered := r.isMeteredFn
	r.mu.Unlock()
	if !pauseMetered {
		return false, nil
	}
	if isMetered == nil {
		isMetered = netgate.IsMetered
	}
	metered, err = isMetered()
	if err != nil {
		return true, err
	}
	return metered, nil
}

// RefreshHookState overwrites the cached state for id with a fresh
// snapshot the caller has already computed (typically a
// resolvehook.Detect result against a freshly reloaded
// integrations.resolve.scriptsDir). Mirrors SetHookState's own contract:
// direct cache writer, never calls the registered installer, never
// recomputes from Status() or a refresh tick -- the "compute" side
// belongs to the cmd/branchdam-agent reload path, which has the new
// config in hand and can decide whether the relevant field actually
// changed (issue #154, audit F-17).
//
// The write races with TriggerHookInstall's own post-completion cache
// write; whichever call grabs r.mu last wins. A slow install that
// completes AFTER a refresh will still surface its own result, so a user
// who clicks "Install" right after editing a setting sees the install
// outcome rather than the pre-install refresh snapshot -- pinned by
// TestRefreshHookStateAfterInstallWins.
func (r *Runner) RefreshHookState(id HookID, st HookState) {
	r.SetHookState(id, st)
}

// RevealHook opens id's Scripts folder via its registered HookInstaller --
// a fire-and-forget OS shell-out, same "no meaningful error surface"
// pattern as cmd/branchdam-agent/settings.go's openWithDefaultApp: Reveal
// never mutates hook state, so unlike TriggerHookInstall it needs neither
// hookInFlight tracking nor a SetHookState cache update, and a caller is
// free to discard the error the same way that helper's own callers do.
func (r *Runner) RevealHook(id HookID) error {
	r.mu.Lock()
	installer := r.hookInstallers[id]
	r.mu.Unlock()
	if installer == nil {
		return fmt.Errorf("tray: no hook installer registered for %q", id)
	}
	return installer.Reveal()
}

// IngestGate returns the registered IngestGate, or nil if none was set.
func (r *Runner) IngestGate() IngestGate {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.ingestGate
}

// AutoEject reports whether auto-eject is enabled.
func (r *Runner) AutoEject() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.autoEject
}

// ForgetSkipped clears a volume path from the session-scoped skip set
// when the volume is unmounted / removed (issue #79).
func (r *Runner) ForgetSkipped(volumePath string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.skipped, volumePath)
}

// IsSkipped reports whether volumePath is in the session-scoped skip set.
func (r *Runner) IsSkipped(volumePath string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.skipped[volumePath]
}

// BaseContext returns the registered lifecycle context for the detector
// goroutine, or context.Background() if none was set.
func (r *Runner) BaseContext() context.Context {
	r.detectorMu.Lock()
	defer r.detectorMu.Unlock()
	if r.detectorBaseCtx != nil {
		return r.detectorBaseCtx
	}
	return context.Background()
}

// pendingReconfig is one Reconfigure call's arguments.
type pendingReconfig struct {
	ingester   Ingester
	watchDirs  []string
	scratchDir string
	modes      *ArchiveModes
}

// ArchiveProber reports whether the archive destination is reachable. When
// it is not, hold is why: upload mode queues the card under it, and "" reads
// as ingest.HoldUnreachable.
type ArchiveProber func(ctx context.Context, archiveRoot string) (reachable bool, hold ingest.HoldReason)

// ArchiveModes is the runner's archive-mode flags (SetArchiveRoot,
// SetArchiveProber, SetUploadMode, SetOfflineFallback) as one value, so a
// reconfiguration can carry them with its engine and apply both together.
type ArchiveModes struct {
	Root            string
	Prober          ArchiveProber
	UploadMode      bool
	OfflineFallback bool
}

// ingesterCloser is implemented by an Ingester that owns resources -- the
// *ingest.Engine's pooled exiftool processes -- to release once it has
// been replaced.
type ingesterCloser interface{ Close() }

// statusQueueReadTimeout bounds Status()'s QueueReader.Counts call -- see
// that call site's comment for why this exists.
const statusQueueReadTimeout = 5 * time.Second

// scratchUsageTTL bounds how often Status() actually re-stats the working
// copy volume -- free space doesn't change fast enough to need a fresh
// syscall on every 5s poll tick, and this is purely a "don't hammer the
// filesystem" cap, not a correctness requirement (scratchUsageSnapshot's
// own dir-mismatch check below is what guarantees correctness across a
// Reconfigure, independent of this TTL).
const scratchUsageTTL = 30 * time.Second

// diskUsageFn is a test seam for diskUsage (the real per-OS syscall, see
// diskusage_{linux,darwin,windows}.go): a real statfs/GetDiskFreeSpaceEx
// call can't be made to hang or fail on demand from a test, and
// TestScratchUsageHangOnAbandonedDirDoesNotBlockNewDir needs exactly that
// to exercise refreshScratchUsage's abandoned-dir guard. Atomic rather
// than a plain var because refreshScratchUsage reads it on a goroutine of
// its own, which can outlive the test that started it: a later test's
// stub swap must not race that read. nil means diskUsage. Read it with
// loadDiskUsageFunc and swap it only with setDiskUsageFunc.
var diskUsageFn atomic.Pointer[func(dir string) (free, total uint64, err error)]

// ScratchUsage reports free/total disk space for the volume backing
// ingest.localEditRoot (issue #274 -- replaces the old ScratchNote
// placeholder field, which only ever said "usage tracking not yet
// implemented"). Configured is false when localEditRoot itself is unset
// -- there is nothing to stat. Configured true with Err set (FreeBytes/
// TotalBytes left at their zero value) means localEditRoot IS set but the
// OS-level stat call failed (permission error, an unmounted network
// share): deliberately distinct from "not configured" so a renderer can
// show "usage unavailable: <err>" instead of a misleading "0 B free".
// FreeBytes/TotalBytes carry no `omitempty`: a nearly-full volume
// legitimately reports 0 free, and omitempty would silently hide that
// exact reading -- the one an operator most needs to see.
// Untagged, not camelCase-tagged: QueueStatus (this same file's sibling
// nested status type -- see its own doc comment and MarshalJSON) is
// untagged too, defaulting to PascalCase field names, and app.js's
// renderOverview already reads su.Configured/su.FreeBytes/su.TotalBytes/
// su.Err to match. An earlier revision of this type carried explicit
// lowercase `json:"configured"`-style tags, which silently broke that
// convention: encoding/json emitted "configured" while app.js kept
// reading "Configured", so the Overview panel's "Working copy" tile could
// never see real data -- always undefined, always the neutral
// "not configured" pill, in the shipped app, not just this test file
// (caught in review, not by any automated test, since nothing here
// round-trips through actual JSON).
type ScratchUsage struct {
	Configured bool
	FreeBytes  uint64
	TotalBytes uint64
	Err        string `json:",omitempty"`
}

// ServerStorage is the free space of the server's ingest disk (the
// handshake's ingestTarget) as of the last drain pass. Known is false until
// a pass whose handshake carried one (a server older than branchdam#1243,
// no drain yet, or a failed handshake): "unknown", never "full". Full means
// the disk has no room for an upload: queued uploads and import runs wait.
type ServerStorage struct {
	Known      bool  `json:"known"`
	FreeBytes  int64 `json:"freeBytes"`
	TotalBytes int64 `json:"totalBytes"`
	LowSpace   bool  `json:"lowSpace,omitempty"`
	Full       bool  `json:"full,omitempty"`
}
