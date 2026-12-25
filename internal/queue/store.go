// Package queue is branchdam-agent's offline event queue: queue.db
// (modernc.org/sqlite, pure Go). Every intended event is persisted here
// BEFORE any network call -- the client-minted node UUID is the stable
// identity that survives a crash at any point, and never gets re-minted on
// restart (a re-sent EVENT_NODE_CREATED for an existing nodeUuid is a
// silent no-op server-side; internal/branchdam's PostNodeCreated doc
// comment). See docs/offline-queue.md for the full state-machine writeup.
//
// One row per ingested file (queue_nodes), carrying three independent
// per-step status columns -- node_created, archive_copy, rebase -- because
// those three steps can complete in any order relative to each other except
// one hard constraint: rebase never starts until archive_copy is DONE (the
// whole reason this package exists -- see internal/ingest/drain.go's
// MinRebaseDwell doc comment for the additional dwell gate on top of that).
package queue

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"modernc.org/sqlite" // also registers the "sqlite" database/sql driver
	sqlite3 "modernc.org/sqlite/lib"
)

// currentSchemaVersion is the latest schema version Open/migrate must bring
// a queue.db to. Bump this and add a migration entry to the migrations
// slice whenever the schema changes in a backward-incompatible way.
const currentSchemaVersion = 8

// Status values for the three independent per-step columns.
const (
	StatusPending = "PENDING"
	// StatusSubmitted applies to node_created only: the server accepted the
	// POST (202) and enqueued it -- NOT confirmation the drainer applied it
	// (plan contract gap 3: no failure feedback channel). See
	// internal/ingest/drain.go's MinRebaseDwell for why rebase still waits
	// after this.
	StatusSubmitted = "SUBMITTED"
	// StatusDone applies to archive_copy and rebase: the step is verifiably
	// complete (a cache-defeating re-read for archive_copy; a 200 response
	// for rebase).
	StatusDone = "DONE"
	// StatusSkipped applies to node_created and rebase on a SIDECAR-kind
	// row: sidecars are never server-tracked nodes (M1a's ingestFile
	// behavior, preserved here), so those two steps never run for them --
	// only archive_copy does.
	StatusSkipped = "SKIPPED"
	// StatusFailed is terminal -- Drain never reattempts a FAILED step.
	// On rebase it means a classified-fatal server error (e.g.
	// ArchivedNode) that retrying cannot fix. On archive_copy it means the
	// copy can never succeed without an operator: a different file already
	// occupies the final archive path (the agent never overwrites one), or
	// the local copy no longer matches the hash recorded at ingest (see
	// internal/ingest's ErrArchiveConflict / ErrLocalCopyMismatch). A row
	// whose archive copy FAILED never reaches rebase. node_created has no
	// FAILED state; it retries indefinitely with backoff, as do every other
	// archive_copy failure (network down, NAS unmounted), since those are
	// expected to eventually clear.
	//
	// FAILED rows (archive_copy or rebase) are reset to PENDING by
	// `queue-drain -retry-failed`, arriving in the A5 PR. Until it ships,
	// resetting one requires a manual UPDATE of queue.db after the
	// operator has fixed the cause.
	StatusFailed = "FAILED"
	// StatusTrashedOnServer applies to upload_status only: the server
	// answered the upload DEDUPLICATED with lifecycleState TRASHED, i.e. its
	// only match is a trashed node. It is terminal like DONE -- Drain never
	// retries it, a card re-insert never re-offers it, and it is neither a
	// failure nor an upload. The row keeps the trashed node's UUID in
	// server_node_uuid. No schema change: upload_status is free-form TEXT,
	// and an older binary reading the value sees a status it does not treat
	// as PENDING, so it leaves the row alone.
	StatusTrashedOnServer = "TRASHED_ON_SERVER"
)

// Kind distinguishes a full media pipeline row (node_created + archive_copy
// + rebase, submitted to branchDAM as a tracked node) from a sidecar row
// (.xmp/.srt: archive_copy only, matching M1a's ingestFile -- a sidecar is
// copied to both destinations but never gets its own EVENT_NODE_CREATED).
const (
	KindMedia   = "MEDIA"
	KindSidecar = "SIDECAR"
)

// Origin says which ingest path wrote a row.
const (
	// OriginOffline is IngestCardOffline's row: only the local edit copy
	// exists at insert time; Drain copies it to the archive, submits
	// EVENT_NODE_CREATED against the Tier-0 path, then rebases it.
	OriginOffline = "OFFLINE"
	// OriginOnline is IngestCard's row: both copies were already written
	// and verified at insert time and EVENT_NODE_CREATED points straight
	// at the Tier-3 archive path, so archive_copy starts DONE and rebase
	// starts SKIPPED. The row exists so the registration survives a POST
	// that fails (server down, process killed, ingest cancelled) --
	// Drain's node_created phase retries it until the server accepts it.
	// Prune never touches an ONLINE row's local copy: online ingest has
	// always kept its edit copies, and pruning them is an offline-only
	// feature (see internal/config.PruneConfig).
	OriginOnline = "ONLINE"
	// OriginUpload is an upload-mode ingest's metered-deferred file: the
	// verified local copy exists, but the upload (which also registers the
	// node server-side) has not happened. The row carries the upload
	// request's inputs and Drain's upload phase streams the local copy once
	// the link allows it. node_created, archive_copy and rebase are SKIPPED:
	// the upload request registers the node and the server writes the
	// archive copy, so the only step is upload_status. The row's node_uuid
	// is a client-minted key that is never sent to the server (the server
	// mints its own, recorded as ServerNodeUUID). Prune never touches an
	// UPLOAD row (an allowlist: only OFFLINE rows are prunable), and the row
	// is not terminal -- so never garbage-collected -- until its upload is
	// DONE or FAILED.
	OriginUpload = "UPLOAD"
)

// Record is one queue_nodes row.
type Record struct {
	ID                         int64
	NodeUUID                   string
	Kind                       string
	SourcePath                 string
	LocalPath                  string
	ArchivePath                string // workstation path -- final Tier-3 destination
	ArchiveContainerPath       string // container-path form of ArchivePath, for POST /rebase's targetPath
	Tier0ContainerPath         string // container path used for EVENT_NODE_CREATED; "" for SIDECAR
	FileName                   string
	FileExt                    string
	SizeBytes                  int64
	MtimeUnix                  int64
	FullHash                   string
	FastHash                   string
	NodeCreatedPayloadJSON     string // "" for SIDECAR
	NodeCreatedEventUUID       string
	NodeCreatedStatus          string
	NodeCreatedEventID         string
	NodeCreatedSubmittedAtUnix int64
	NodeCreatedAttempts        int
	NodeCreatedNextAttemptUnix int64
	NodeCreatedLastError       string
	ArchiveCopyStatus          string
	ArchiveCopyAttempts        int
	ArchiveCopyNextAttemptUnix int64
	ArchiveCopyLastError       string
	RebaseStatus               string
	RebaseAttempts             int
	RebaseNextAttemptUnix      int64
	RebaseLastError            string
	CreatedAtUnix              int64
	Origin                     string // OriginOffline, OriginOnline or OriginUpload

	// Upload step (OriginUpload rows; UploadStatus is SKIPPED on every
	// other row).
	UploadStatus          string
	UploadAttempts        int
	UploadNextAttemptUnix int64
	UploadLastError       string
	// UploadName is the X-Filename the upload sends; CameraModel and
	// CaptureTimestamp its X-Camera-Model / X-Capture-Timestamp;
	// SourcePathHash its X-Source-Path-Hash. For a sidecar linked to a
	// master (MasterNodeUUID set) UploadName is only the fallback: Drain
	// derives the name from the master's server-assigned path once the
	// master's upload is DONE (SidecarTail + SidecarByName).
	UploadName       string
	CameraModel      string
	CaptureTimestamp int64
	SourcePathHash   string
	// StorageLocationID is the target Tier-3 location (X-Storage-Location-Id /
	// tus storageLocationId); 0 is the server default.
	StorageLocationID int64
	MasterNodeUUID    string
	SidecarTail       string
	SidecarByName     bool
	// LocalEditRoot is the root a drained upload moves the local copy under
	// (LocalEditRoot/<server relativePath>), recorded at enqueue because
	// Drain has no engine config.
	LocalEditRoot string
	// ServerNodeUUID and ServerRelativePath are the upload response's
	// nodeUuid and relativePath, set when the upload is DONE.
	ServerNodeUUID     string
	ServerRelativePath string
	// UploadResumeURL is the tus upload URL of an upload in progress on a
	// PENDING row, so Drain can resume it after a restart; "" means no
	// upload in progress. MarkUploadDone/MarkUploadFailed clear it.
	UploadResumeURL string
}

// Done reports whether every step this record needs has reached a terminal
// state (DONE/SKIPPED for archive_copy+rebase; FAILED counts as terminal
// too, even though it is not success, so Pending() stops returning it -- a
// FAILED archive copy ends the row outright, since rebase never runs
// without one). Done is not success: check Failed() too. An ONLINE row is
// not done until its EVENT_NODE_CREATED has been accepted: that
// registration is the only step it is waiting on.
func (r Record) Done() bool {
	if r.Origin == OriginOnline && r.NodeCreatedStatus == StatusPending {
		return false
	}
	// An UPLOAD row is waiting on its upload, whatever its other steps say.
	if r.UploadStatus == StatusPending {
		return false
	}
	if r.ArchiveCopyStatus == StatusFailed {
		return true
	}
	archiveDone := r.ArchiveCopyStatus == StatusDone || r.ArchiveCopyStatus == StatusSkipped
	rebaseDone := r.RebaseStatus == StatusDone || r.RebaseStatus == StatusSkipped || r.RebaseStatus == StatusFailed
	return archiveDone && rebaseDone
}

// Failed reports whether the row ended in a terminal failure on its archive
// copy, its rebase or its upload.
func (r Record) Failed() bool {
	return r.ArchiveCopyStatus == StatusFailed || r.RebaseStatus == StatusFailed || r.UploadStatus == StatusFailed
}

// Store wraps queue.db. A single *sql.DB with SetMaxOpenConns(1): one
// agent process, one queue.db, never written from two goroutines at once.
// SQLite pragmas (synchronous, busy_timeout, foreign_keys) are
// connection-scoped, not database-scoped -- the same trap class as
// branchDAM's own PRAGMA foreign_keys invariant (see that repo's
// AGENTS.md) -- so they are set in the DSN (_pragma, see dsn), which the
// driver applies to every connection it opens. database/sql replaces a
// connection after a driver error or when the idle one is closed, and an
// Exec'd PRAGMA would have covered only the first.
type Store struct {
	db *sql.DB

	gcMu   sync.Mutex
	lastGC time.Time
}

// pragmas are applied by the driver to every new connection. The driver
// (modernc.org/sqlite's applyQueryParams) decides the order: it runs
// busy_timeout first, so the others already wait on a locked database,
// then the rest sorted.
// journal_mode=WAL + synchronous=FULL: every status-transition UPDATE in
// this file (and the initial INSERT in InsertPending) fsyncs before its
// call returns -- the durability floor the crash-safety AC depends on.
// WAL alone (synchronous=NORMAL, SQLite's own WAL default) can lose the
// last commit on a power-loss-class crash; FULL is the one that doesn't.
var pragmas = []string{
	"busy_timeout(5000)",
	"journal_mode(WAL)",
	"synchronous(FULL)",
	"foreign_keys(1)",
}

// readOnlyPragmas are connection-scoped only. journal_mode is absent on
// purpose: setting it rewrites the database file, and a mode=ro open
// fails if a pragma tries to change it.
var readOnlyPragmas = []string{
	"busy_timeout(5000)",
}

// dsn builds the driver DSN for the queue.db at path: an absolute
// "file:" URI with the path percent-escaped, plus the _pragma list. The
// driver hands a "file:" DSN to SQLite as a URI, and SQLite reads '?' as
// the start of the parameters, '#' as a fragment and '%' as an escape --
// so an unescaped "file:"+path silently opened a different file for a
// path containing any of them. url.URL escapes exactly those (and
// spaces). A Windows drive path becomes file:///C:/..., which SQLite
// accepts. mode is a SQLite URI parameter ("" or "ro"). query_only is
// set for a read-only open so a later statement cannot write.
func dsn(path, mode string, prags []string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	p := filepath.ToSlash(abs)
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	q := url.Values{}
	if mode != "" {
		q.Set("mode", mode)
	}
	if mode == "ro" {
		q.Set("_query_only", "1")
	}
	for _, pr := range prags {
		q.Add("_pragma", pr)
	}
	u := url.URL{Scheme: "file", Path: p, RawQuery: q.Encode()}
	return u.String(), nil
}

// Open opens (creating if needed) the queue.db at path, with its
// durability pragmas set on every connection, and ensures the schema
// exists.
func Open(path string) (*Store, error) {
	d, err := dsn(path, "", pragmas)
	if err != nil {
		return nil, fmt.Errorf("queue: open %s: %w", path, err)
	}
	db, err := sql.Open("sqlite", d)
	if err != nil {
		return nil, fmt.Errorf("queue: open %s: %w", path, err)
	}
	db.SetMaxOpenConns(1)

	s := &Store{db: db}
	if err := s.init(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("queue: open %s: %w", path, err)
	}
	return s, nil
}

// OpenReadOnly opens an existing queue.db for queries only. It does not
// create the file, set journal_mode, or run migrations, so a second
// process can read while the tray writes and an older schema stays at
// its user_version.
func OpenReadOnly(path string) (*Store, error) {
	d, err := dsn(path, "ro", readOnlyPragmas)
	if err != nil {
		return nil, fmt.Errorf("queue: open read-only %s: %w", path, err)
	}
	db, err := sql.Open("sqlite", d)
	if err != nil {
		return nil, fmt.Errorf("queue: open read-only %s: %w", path, err)
	}
	db.SetMaxOpenConns(1)
	if err := db.Ping(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("queue: open read-only %s: %w", path, err)
	}
	return &Store{db: db}, nil
}

func (s *Store) init() error {
	// Ping opens the first connection, which is where the driver runs the
	// _pragma list -- surfacing a bad path or a pragma failure here.
	if err := s.pingRetryingBusy(openBusyWait); err != nil {
		return err
	}
	return s.migrate()
}

// openBusyWait is how long Open keeps retrying a busy first connection,
// matching busy_timeout.
const openBusyWait = 5 * time.Second

// pingRetryingBusy pings until it succeeds, fails for a reason other than
// SQLITE_BUSY, or wait has passed. busy_timeout does not cover switching a
// file into WAL mode: when two processes open a new queue.db at once, SQLite
// answers one of them SQLITE_BUSY without calling the busy handler.
// database/sql discards the failed connection, so each Ping opens a new one
// and runs the pragmas again.
func (s *Store) pingRetryingBusy(wait time.Duration) error {
	deadline := time.Now().Add(wait)
	for {
		err := s.db.Ping()
		var se *sqlite.Error
		if err == nil || !errors.As(err, &se) || se.Code()&0xff != sqlite3.SQLITE_BUSY || time.Now().After(deadline) {
			return err
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Close closes the underlying database.
func (s *Store) Close() error {
	return s.db.Close()
}

// NewRecord is the input to InsertPending: everything known about a file at
// the moment it is queued, before any network call.
type NewRecord struct {
	NodeUUID               string
	Kind                   string
	SourcePath             string
	LocalPath              string
	ArchivePath            string
	ArchiveContainerPath   string
	Tier0ContainerPath     string
	FileName               string
	FileExt                string
	SizeBytes              int64
	MtimeUnix              int64
	FullHash               string
	FastHash               string
	NodeCreatedPayloadJSON string
	NodeCreatedEventUUID   string
	// Origin is OriginOffline (the default when empty), OriginOnline or
	// OriginUpload.
	Origin string

	// The upload request's inputs, for an OriginUpload row (see Record).
	UploadName       string
	CameraModel      string
	CaptureTimestamp int64
	SourcePathHash   string
	// StorageLocationID is the target Tier-3 location (X-Storage-Location-Id /
	// tus storageLocationId); 0 is the server default.
	StorageLocationID int64
	MasterNodeUUID    string
	SidecarTail       string
	SidecarByName     bool
	LocalEditRoot     string
	// UploadResumeURL is the tus upload an interrupted online attempt left
	// on the server, stored in the same insert so no window exists without it.
	UploadResumeURL string
}

// InsertPending inserts rec as a fresh row with every step status at its
// initial value (PENDING for MEDIA's three steps; PENDING for SIDECAR's
// archive_copy, SKIPPED for the other two, since a sidecar never gets a
// tracked node). An OriginOnline row starts with archive_copy DONE and
// rebase SKIPPED -- IngestCard wrote and verified both copies before
// inserting it and registers the Tier-3 path directly -- so only
// node_created is left for Drain. This is the durability boundary the whole package exists
// for: the caller must not attempt any network call for this file before
// this insert has returned successfully -- see internal/ingest/offline.go's
// ingestFileOffline for the call site and why the ordering matters (a crash
// between a successful POST and this insert would leave a server-side node
// nothing local remembers, with no read endpoint to recover it).
func (s *Store) InsertPending(ctx context.Context, rec NewRecord) error {
	nodeCreatedStatus := StatusPending
	archiveCopyStatus := StatusPending
	rebaseStatus := StatusPending
	uploadStatus := StatusSkipped
	if rec.Kind == KindSidecar {
		nodeCreatedStatus = StatusSkipped
		rebaseStatus = StatusSkipped
	}
	origin := rec.Origin
	switch origin {
	case "":
		origin = OriginOffline
	case OriginOffline:
	case OriginOnline:
		archiveCopyStatus = StatusDone
		rebaseStatus = StatusSkipped
	case OriginUpload:
		nodeCreatedStatus = StatusSkipped
		archiveCopyStatus = StatusSkipped
		rebaseStatus = StatusSkipped
		uploadStatus = StatusPending
	default:
		return fmt.Errorf("queue: insert pending row for %s: unknown origin %q", rec.SourcePath, rec.Origin)
	}

	eventUUID := rec.NodeCreatedEventUUID
	if eventUUID == "" && rec.Kind == KindMedia && origin != OriginUpload {
		u, err := uuid.NewV7()
		if err != nil {
			eventUUID = uuid.New().String()
		} else {
			eventUUID = u.String()
		}
	}

	_, err := s.db.ExecContext(ctx, `
INSERT INTO queue_nodes (
	node_uuid, kind, source_path, local_path, archive_path, archive_container_path,
	tier0_container_path, file_name, file_ext, size_bytes, mtime_unix, full_hash, fast_hash,
	node_created_payload_json, node_created_event_uuid, node_created_status, archive_copy_status, rebase_status, created_at_unix,
	origin, upload_status, upload_name, camera_model, capture_timestamp, source_path_hash,
	master_node_uuid, sidecar_tail, sidecar_by_name, local_edit_root, storage_location_id, upload_resume_url
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		rec.NodeUUID, rec.Kind, rec.SourcePath, rec.LocalPath, rec.ArchivePath, rec.ArchiveContainerPath,
		rec.Tier0ContainerPath, rec.FileName, rec.FileExt, rec.SizeBytes, rec.MtimeUnix, rec.FullHash, rec.FastHash,
		rec.NodeCreatedPayloadJSON, eventUUID, nodeCreatedStatus, archiveCopyStatus, rebaseStatus, time.Now().Unix(),
		origin, uploadStatus, rec.UploadName, rec.CameraModel, rec.CaptureTimestamp, rec.SourcePathHash,
		rec.MasterNodeUUID, rec.SidecarTail, rec.SidecarByName, rec.LocalEditRoot, rec.StorageLocationID, rec.UploadResumeURL,
	)
	if err != nil {
		return fmt.Errorf("queue: insert pending row for %s: %w", rec.SourcePath, err)
	}
	return nil
}

// ByNodeUUID returns the row for nodeUUID, or ok=false if none exists.
func (s *Store) ByNodeUUID(ctx context.Context, nodeUUID string) (Record, bool, error) {
	row := s.db.QueryRowContext(ctx, selectCols+" WHERE node_uuid = ?", nodeUUID)
	rec, err := scanRecord(row)
	if err == sql.ErrNoRows { //nolint:errorlint // database/sql sentinel, never wrapped
		return Record{}, false, nil
	}
	if err != nil {
		return Record{}, false, fmt.Errorf("queue: lookup by node_uuid %s: %w", nodeUUID, err)
	}
	return rec, true, nil
}

// BySourcePath returns the most recently queued row for sourcePath, or
// ok=false if none exists. Used to detect a re-run over a card that was
// already (partially) queued -- see internal/ingest/offline.go's
// ingestFileOffline doc comment for the resume-vs-refuse decision this
// backs.
func (s *Store) BySourcePath(ctx context.Context, sourcePath string) (Record, bool, error) {
	row := s.db.QueryRowContext(ctx, selectCols+" WHERE source_path = ? ORDER BY id DESC LIMIT 1", sourcePath)
	rec, err := scanRecord(row)
	if err == sql.ErrNoRows { //nolint:errorlint // database/sql sentinel, never wrapped
		return Record{}, false, nil
	}
	if err != nil {
		return Record{}, false, fmt.Errorf("queue: lookup by source_path %s: %w", sourcePath, err)
	}
	return rec, true, nil
}

// ByLocalPath returns the row with local_path = localPath, or ok=false if none exists.
func (s *Store) ByLocalPath(ctx context.Context, localPath string) (Record, bool, error) {
	row := s.db.QueryRowContext(ctx, selectCols+" WHERE local_path = ? ORDER BY id DESC LIMIT 1", localPath)
	rec, err := scanRecord(row)
	if err == sql.ErrNoRows { //nolint:errorlint // database/sql sentinel, never wrapped
		return Record{}, false, nil
	}
	if err != nil {
		return Record{}, false, fmt.Errorf("queue: lookup by local_path %s: %w", localPath, err)
	}
	return rec, true, nil
}

// terminalSQL is the row-level predicate matching Record.Done(): every
// step this record needs has reached a terminal state, including FAILED
// (permanently broken, but no longer something Drain -- or Pending's
// caller -- should keep retrying). Shared by Pending's WHERE NOT(...) and
// Counts' aggregate below, rather than each re-deriving it, so the two
// can't drift out of sync the way Record.Done() and Pending's own
// previously-inline SQL already had (a real duplication found while
// building Counts). An ONLINE row whose EVENT_NODE_CREATED is still
// PENDING is never terminal (see Record.Done).
// An UPLOAD row is never terminal while its upload is PENDING (its other
// steps are SKIPPED from insert, so without this it would read as finished).
const terminalSQL = `((archive_copy_status IN ('DONE', 'SKIPPED') AND rebase_status IN ('DONE', 'SKIPPED', 'FAILED')) OR archive_copy_status = 'FAILED') AND NOT (origin = 'ONLINE' AND node_created_status = 'PENDING') AND upload_status <> 'PENDING'`

// failedSQL is the row-level predicate matching Record.Failed().
const failedSQL = `(archive_copy_status = 'FAILED' OR rebase_status = 'FAILED' OR upload_status = 'FAILED')`

// Pending returns every row not yet Done(), oldest first -- the set Drain
// works through on each pass.
func (s *Store) Pending(ctx context.Context) ([]Record, error) {
	rows, err := s.db.QueryContext(ctx, selectCols+`
WHERE NOT (`+terminalSQL+`)
ORDER BY id ASC`)
	if err != nil {
		return nil, fmt.Errorf("queue: list pending: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []Record
	for rows.Next() {
		rec, err := scanRecordRows(rows)
		if err != nil {
			return nil, fmt.Errorf("queue: scan pending row: %w", err)
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

// All returns every row regardless of status, oldest first -- used by tests
// asserting exactly-once semantics (no duplicate rows for the same source
// file across a crash/restart).
func (s *Store) All(ctx context.Context) ([]Record, error) {
	rows, err := s.db.QueryContext(ctx, selectCols+" ORDER BY id ASC")
	if err != nil {
		return nil, fmt.Errorf("queue: list all: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []Record
	for rows.Next() {
		rec, err := scanRecordRows(rows)
		if err != nil {
			return nil, fmt.Errorf("queue: scan row: %w", err)
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

// Counts is a cheap, aggregate-only readout of queue_nodes -- unlike
// Pending/All, it never materializes a row's full payload JSON or error
// strings, so a tray polling this on a timer over a large backlog isn't
// paying to scan and marshal thousands of rows just to show a badge.
//
// Failed is reported separately from Done on purpose: Record.Done() (and
// terminalSQL above) treats a permanently FAILED archive copy or rebase as
// terminal so Pending() stops returning it, but that is not the same as
// success -- a badge driven off "Pending() is empty, so we're done" would
// read green while rows sit permanently broken. Done here means genuinely
// succeeded (archive_copy DONE, rebase DONE or SKIPPED); Failed means
// archive_copy_status or rebase_status = FAILED, whichever else is true of
// the row.
type Counts struct {
	// AwaitingUpload counts rows whose archive copy hasn't started
	// (archive_copy_status = PENDING) -- MEDIA and SIDECAR rows alike -- and
	// UPLOAD rows whose upload hasn't happened (upload_status = PENDING).
	AwaitingUpload int
	// AwaitingRebase counts MEDIA rows whose archive copy is done but
	// whose server-side confirmation hasn't happened yet: the rebase of an
	// offline row, or the EVENT_NODE_CREATED registration of an ONLINE row
	// whose POST failed at ingest time. A SIDECAR row's rebase_status is
	// SKIPPED from insert (see InsertPending), so it never appears here.
	AwaitingRebase int
	// Failed counts rows with a permanently failed (terminal) archive copy
	// or rebase -- see the type doc comment for why this is never folded
	// into Done.
	Failed int
	// Done counts rows that genuinely completed: archive copy done and
	// rebase done or skipped -- explicitly NOT failed.
	Done int
	// TrashedOnServer counts UPLOAD rows the server answered with a trashed
	// node (upload_status = TRASHED_ON_SERVER). They are terminal and not
	// failures, and are counted apart from Done (uploaded or deduplicated).
	TrashedOnServer int
	// PendingBytes sums SizeBytes over AwaitingUpload rows -- the backlog
	// still waiting to be copied to the archive, in bytes.
	PendingBytes int64
}

// Pending is the total row count still needing some action --
// AwaitingUpload plus AwaitingRebase. Named as a method, not a field, so
// it can never independently drift from the two counts it's built from.
func (c Counts) Pending() int {
	return c.AwaitingUpload + c.AwaitingRebase
}

// Counts runs one aggregate query over queue_nodes -- see the Counts type
// doc comment for why this exists instead of len(Pending()) or bucketing
// All() in Go.
func (s *Store) Counts(ctx context.Context) (Counts, error) {
	row := s.db.QueryRowContext(ctx, `
SELECT
	COALESCE(SUM(CASE WHEN archive_copy_status = 'PENDING' OR upload_status = 'PENDING' THEN 1 ELSE 0 END), 0),
	COALESCE(SUM(CASE WHEN archive_copy_status = 'DONE' AND NOT (`+terminalSQL+`) THEN 1 ELSE 0 END), 0),
	COALESCE(SUM(CASE WHEN `+failedSQL+` THEN 1 ELSE 0 END), 0),
	COALESCE(SUM(CASE WHEN (`+terminalSQL+`) AND NOT `+failedSQL+` AND upload_status <> 'TRASHED_ON_SERVER' THEN 1 ELSE 0 END), 0),
	COALESCE(SUM(CASE WHEN upload_status = 'TRASHED_ON_SERVER' THEN 1 ELSE 0 END), 0),
	COALESCE(SUM(CASE WHEN archive_copy_status = 'PENDING' OR upload_status = 'PENDING' THEN size_bytes ELSE 0 END), 0)
FROM queue_nodes`)

	var c Counts
	if err := row.Scan(&c.AwaitingUpload, &c.AwaitingRebase, &c.Failed, &c.Done, &c.TrashedOnServer, &c.PendingBytes); err != nil {
		return Counts{}, fmt.Errorf("queue: counts: %w", err)
	}
	return c, nil
}

// MarkNodeCreatedSubmitted records that EVENT_NODE_CREATED was accepted
// (202) by the server -- NOT that the drainer applied it. submittedAt backs
// internal/ingest/drain.go's MinRebaseDwell gate.
func (s *Store) MarkNodeCreatedSubmitted(ctx context.Context, nodeUUID, eventID string, submittedAt time.Time) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE queue_nodes SET node_created_status = ?, node_created_event_id = ?, node_created_submitted_at_unix = ? WHERE node_uuid = ?`,
		StatusSubmitted, eventID, submittedAt.Unix(), nodeUUID)
	if err != nil {
		return fmt.Errorf("queue: mark node_created submitted for %s: %w", nodeUUID, err)
	}
	return nil
}

// MarkNodeCreatedAttempt records a failed EVENT_NODE_CREATED attempt:
// increments the attempt counter, stores errMsg, and schedules the next
// attempt via nextAttempt (exponential backoff -- see drain.go's
// backoffFor). The row stays PENDING; node_created has no terminal FAILED
// state (see StatusFailed's doc comment).
func (s *Store) MarkNodeCreatedAttempt(ctx context.Context, nodeUUID, errMsg string, nextAttempt time.Time) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE queue_nodes SET node_created_attempts = node_created_attempts + 1, node_created_last_error = ?, node_created_next_attempt_unix = ? WHERE node_uuid = ?`,
		errMsg, nextAttempt.Unix(), nodeUUID)
	if err != nil {
		return fmt.Errorf("queue: record node_created attempt for %s: %w", nodeUUID, err)
	}
	return nil
}

// MarkArchiveCopyDone records that the archive copy landed and verified.
func (s *Store) MarkArchiveCopyDone(ctx context.Context, nodeUUID string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE queue_nodes SET archive_copy_status = ? WHERE node_uuid = ?`, StatusDone, nodeUUID)
	if err != nil {
		return fmt.Errorf("queue: mark archive_copy done for %s: %w", nodeUUID, err)
	}
	return nil
}

// MarkArchiveCopyAttempt records a failed archive-copy attempt (e.g. the
// archive root still isn't reachable). The row stays PENDING.
func (s *Store) MarkArchiveCopyAttempt(ctx context.Context, nodeUUID, errMsg string, nextAttempt time.Time) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE queue_nodes SET archive_copy_attempts = archive_copy_attempts + 1, archive_copy_last_error = ?, archive_copy_next_attempt_unix = ? WHERE node_uuid = ?`,
		errMsg, nextAttempt.Unix(), nodeUUID)
	if err != nil {
		return fmt.Errorf("queue: record archive_copy attempt for %s: %w", nodeUUID, err)
	}
	return nil
}

// MarkArchiveCopyFailed records a terminal archive-copy failure -- one
// that retrying cannot fix (see StatusFailed). Drain never reattempts it;
// errMsg (archive_copy_last_error) says what an operator has to resolve.
// Once resolved, `queue-drain -retry-failed` (A5 PR) resets the row to
// PENDING; until that ships, the reset is a manual queue.db UPDATE.
func (s *Store) MarkArchiveCopyFailed(ctx context.Context, nodeUUID, errMsg string) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE queue_nodes SET archive_copy_status = ?, archive_copy_last_error = ? WHERE node_uuid = ?`,
		StatusFailed, errMsg, nodeUUID)
	if err != nil {
		return fmt.Errorf("queue: mark archive_copy failed for %s: %w", nodeUUID, err)
	}
	return nil
}

// MarkRebaseDone records a successful POST /api/v1/agent/rebase.
func (s *Store) MarkRebaseDone(ctx context.Context, nodeUUID string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE queue_nodes SET rebase_status = ? WHERE node_uuid = ?`, StatusDone, nodeUUID)
	if err != nil {
		return fmt.Errorf("queue: mark rebase done for %s: %w", nodeUUID, err)
	}
	return nil
}

// MarkRebaseAttempt records a transient rebase failure (retry later).
func (s *Store) MarkRebaseAttempt(ctx context.Context, nodeUUID, errMsg string, nextAttempt time.Time) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE queue_nodes SET rebase_attempts = rebase_attempts + 1, rebase_last_error = ?, rebase_next_attempt_unix = ? WHERE node_uuid = ?`,
		errMsg, nextAttempt.Unix(), nodeUUID)
	if err != nil {
		return fmt.Errorf("queue: record rebase attempt for %s: %w", nodeUUID, err)
	}
	return nil
}

// MarkRebaseFailed records a terminal (classified-fatal) rebase failure --
// e.g. the node is ARCHIVED server-side. Drain never reattempts a FAILED
// row; an operator has to intervene, then ResetFailed re-queues it.
func (s *Store) MarkRebaseFailed(ctx context.Context, nodeUUID, errMsg string) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE queue_nodes SET rebase_status = ?, rebase_last_error = ? WHERE node_uuid = ?`,
		StatusFailed, errMsg, nodeUUID)
	if err != nil {
		return fmt.Errorf("queue: mark rebase failed for %s: %w", nodeUUID, err)
	}
	return nil
}

// MarkUploadAttempt records a transient upload failure (retry later). The
// row stays PENDING.
func (s *Store) MarkUploadAttempt(ctx context.Context, nodeUUID, errMsg string, nextAttempt time.Time) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE queue_nodes SET upload_attempts = upload_attempts + 1, upload_last_error = ?, upload_next_attempt_unix = ? WHERE node_uuid = ? AND upload_status = ?`,
		errMsg, nextAttempt.Unix(), nodeUUID, StatusPending)
	if err != nil {
		return fmt.Errorf("queue: record upload attempt for %s: %w", nodeUUID, err)
	}
	return nil
}

// MarkUploadFailed records a terminal upload failure -- one retrying cannot
// fix (a local copy that changed or vanished, a hash the server refused).
// Drain never reattempts it; ResetFailed re-queues it.
func (s *Store) MarkUploadFailed(ctx context.Context, nodeUUID, errMsg string) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE queue_nodes SET upload_status = ?, upload_last_error = ?, upload_resume_url = '' WHERE node_uuid = ? AND upload_status = ?`,
		StatusFailed, errMsg, nodeUUID, StatusPending)
	if err != nil {
		return fmt.Errorf("queue: mark upload failed for %s: %w", nodeUUID, err)
	}
	return nil
}

// MarkUploadDone records a confirmed upload: the server's node UUID and
// relative path, and the path the local copy actually ended up at
// (localPath: the moved path, or the unchanged one when the move did not
// happen). It is a compare-and-set on an unfinished upload (PENDING, or
// FAILED: a card re-insert that uploads the file itself also resolves a row
// Drain gave up on) and reports whether it applied: Drain and a re-insert's
// reconcile can both finish the same row, and only the first may record it
// (the second must leave the local copy alone).
func (s *Store) MarkUploadDone(ctx context.Context, nodeUUID, serverNodeUUID, serverRelativePath, localPath string) (bool, error) {
	return s.markUploadDone(ctx, nodeUUID, serverNodeUUID, serverRelativePath, localPath, "")
}

// MarkUploadDoneMoving is MarkUploadDone for a copy the caller moves from
// from to localPath afterwards: the same UPDATE marks the row
// LocalCopyMoving, so it is never reportable while it names a path the file
// has not reached. Call FinishLocalMove once the move is settled.
func (s *Store) MarkUploadDoneMoving(ctx context.Context, nodeUUID, serverNodeUUID, serverRelativePath, localPath, from string) (bool, error) {
	return s.markUploadDone(ctx, nodeUUID, serverNodeUUID, serverRelativePath, localPath, from)
}

func (s *Store) markUploadDone(ctx context.Context, nodeUUID, serverNodeUUID, serverRelativePath, localPath, from string) (bool, error) {
	res, err := s.db.ExecContext(ctx,
		`UPDATE queue_nodes SET upload_status = ?, server_node_uuid = ?, server_relative_path = ?, local_path = ?, upload_last_error = '',
	upload_resume_url = '',
	local_copy_state = CASE WHEN ? <> '' AND local_copy_state = '' THEN ? ELSE local_copy_state END,
	local_copy_alt_path = CASE WHEN ? <> '' AND local_copy_state = '' THEN ? ELSE local_copy_alt_path END
WHERE node_uuid = ? AND upload_status IN (?, ?, ?)`,
		StatusDone, serverNodeUUID, serverRelativePath, localPath, from, LocalCopyMoving, from, from,
		nodeUUID, StatusPending, StatusFailed, StatusTrashedOnServer)
	if err != nil {
		return false, fmt.Errorf("queue: mark upload done for %s: %w", nodeUUID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("queue: mark upload done for %s: rows affected: %w", nodeUUID, err)
	}
	return n > 0, nil
}

// MarkUploadTrashedOnServer records that the server holds this upload's
// content only in a trashed node (nodeUUID of that node in serverNodeUUID):
// the row ends in the terminal StatusTrashedOnServer, with the local copy
// left where it is. Like MarkUploadDone it is a compare-and-set on an
// unfinished upload (PENDING, or FAILED) and reports whether it applied.
func (s *Store) MarkUploadTrashedOnServer(ctx context.Context, nodeUUID, serverNodeUUID string) (bool, error) {
	res, err := s.db.ExecContext(ctx,
		`UPDATE queue_nodes SET upload_status = ?, server_node_uuid = ?, upload_last_error = '', upload_resume_url = ''
WHERE node_uuid = ? AND upload_status IN (?, ?)`,
		StatusTrashedOnServer, serverNodeUUID, nodeUUID, StatusPending, StatusFailed)
	if err != nil {
		return false, fmt.Errorf("queue: mark upload trashed on server for %s: %w", nodeUUID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("queue: mark upload trashed on server for %s: rows affected: %w", nodeUUID, err)
	}
	return n > 0, nil
}

// SetUploadResumeURL records the tus upload URL of nodeUUID's upload in
// progress. It applies only to a PENDING upload and returns an error when
// no such row matched, so a caller never believes it persisted a URL it did
// not.
func (s *Store) SetUploadResumeURL(ctx context.Context, nodeUUID, url string) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE queue_nodes SET upload_resume_url = ? WHERE node_uuid = ? AND upload_status = ?`,
		url, nodeUUID, StatusPending)
	if err != nil {
		return fmt.Errorf("queue: set upload resume url for %s: %w", nodeUUID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("queue: set upload resume url for %s: rows affected: %w", nodeUUID, err)
	}
	if n == 0 {
		return fmt.Errorf("queue: set upload resume url for %s: no pending upload row", nodeUUID)
	}
	return nil
}

// ClearUploadResumeURL forgets nodeUUID's tus upload URL (a 404, a terminal
// error, a stale URL). It is idempotent: clearing an already-empty URL, or
// a row that does not exist, is not an error. It has no status predicate
// because it only blanks this one column, whatever the row's state.
func (s *Store) ClearUploadResumeURL(ctx context.Context, nodeUUID string) error {
	if _, err := s.db.ExecContext(ctx,
		`UPDATE queue_nodes SET upload_resume_url = '' WHERE node_uuid = ?`, nodeUUID); err != nil {
		return fmt.Errorf("queue: clear upload resume url for %s: %w", nodeUUID, err)
	}
	return nil
}

// uploadRowBy returns the newest OriginUpload row matching where (a clause
// over local_path/source_path/full_hash) whose upload_status is one of
// statuses.
func (s *Store) uploadRowBy(ctx context.Context, what, where string, args []any, statuses ...string) (Record, bool, error) {
	in := strings.TrimSuffix(strings.Repeat("?,", len(statuses)), ",")
	args = append(args, OriginUpload)
	for _, st := range statuses {
		args = append(args, st)
	}
	row := s.db.QueryRowContext(ctx,
		selectCols+" WHERE "+where+" AND origin = ? AND upload_status IN ("+in+") ORDER BY id DESC LIMIT 1", args...)
	rec, err := scanRecord(row)
	if err == sql.ErrNoRows { //nolint:errorlint // database/sql sentinel, never wrapped
		return Record{}, false, nil
	}
	if err != nil {
		return Record{}, false, fmt.Errorf("queue: lookup upload by %s: %w", what, err)
	}
	return rec, true, nil
}

// PendingUploadByLocalPath returns the OriginUpload row still waiting on its
// upload whose local copy is at localPath, or ok=false. Ingest uses it to
// recognise a deferral it already queued.
func (s *Store) PendingUploadByLocalPath(ctx context.Context, localPath string) (Record, bool, error) {
	return s.uploadRowBy(ctx, "local_path "+localPath, "local_path = ?", []any{localPath}, StatusPending)
}

// TrashedUploadByLocalPath returns the OriginUpload row the server answered
// as trashed (TRASHED_ON_SERVER) whose local copy is at localPath, or
// ok=false. Ingest uses it so a re-insert never queues the same copy again.
func (s *Store) TrashedUploadByLocalPath(ctx context.Context, localPath string) (Record, bool, error) {
	return s.uploadRowBy(ctx, "local_path "+localPath, "local_path = ?", []any{localPath}, StatusTrashedOnServer)
}

// UnfinishedUploadByLocalPath is PendingUploadByLocalPath that also matches a
// FAILED or TRASHED_ON_SERVER row: a card re-insert that uploads the file
// itself closes any of them. A caller that treats the match as FAILED must
// check the row's UploadStatus.
func (s *Store) UnfinishedUploadByLocalPath(ctx context.Context, localPath string) (Record, bool, error) {
	return s.uploadRowBy(ctx, "local_path "+localPath, "local_path = ?", []any{localPath}, StatusPending, StatusFailed, StatusTrashedOnServer)
}

// UnfinishedUploadBySource returns the OriginUpload row, PENDING, FAILED or
// TRASHED_ON_SERVER, that was queued for the card file at sourcePath with content fullHash
// (BLAKE3, case-insensitive), or ok=false. A card re-insert that uploads the
// file itself uses it to find the row it just made redundant, whether or not
// it moved the deferred copy -- and a FAILED row too, which otherwise would
// stay in the failed list forever, its copy uploaded but nothing to dismiss.
func (s *Store) UnfinishedUploadBySource(ctx context.Context, sourcePath, fullHash string) (Record, bool, error) {
	return s.uploadRowBy(ctx, "source_path "+sourcePath, "source_path = ? AND full_hash = ? COLLATE NOCASE", []any{sourcePath, fullHash}, StatusPending, StatusFailed, StatusTrashedOnServer)
}

// SetUploadLocalPath corrects the local_path of an UPLOAD row after a move
// that was recorded ahead of the rename did not happen.
func (s *Store) SetUploadLocalPath(ctx context.Context, nodeUUID, localPath string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE queue_nodes SET local_path = ? WHERE node_uuid = ? AND origin = ?`, localPath, nodeUUID, OriginUpload)
	if err != nil {
		return fmt.Errorf("queue: set upload local_path for %s: %w", nodeUUID, err)
	}
	return nil
}

// RelocateLocalPath points every row whose local_path is from at to, after
// (or just before) the agent itself moved that local copy -- the re-sort of
// the local edit tree. The local-copy sweep reads a missing local_path as
// "the operator deleted the copy", so a moved file's row must follow it.
// It changes no schema and returns how many rows it updated.
func (s *Store) RelocateLocalPath(ctx context.Context, from, to string) (int64, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE queue_nodes SET local_path = ? WHERE local_path = ?`, to, from)
	if err != nil {
		return 0, fmt.Errorf("queue: relocate local_path %s: %w", from, err)
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// ResetCounts reports how many FAILED steps ResetFailed put back to
// PENDING.
type ResetCounts struct {
	ArchiveCopies int64
	Rebases       int64
	Uploads       int64
}

// ResetFailed puts every FAILED archive_copy and every FAILED rebase back
// to PENDING with a fresh attempt counter and no backoff, so the next Drain
// pass retries them, in one transaction. FAILED is terminal to Drain, but
// a "permanent" failure is only permanent until an operator fixes its
// cause: moving aside the file that occupied the archive path or
// restoring the local copy (archive_copy), re-pairing a device, correcting
// a path mapping or restoring a node (rebase) -- and before error
// classification was status-aware, a rejected key or a 503 also failed
// rebases. The *_last_error columns are kept as a record of why the step
// failed until the retry overwrites them. A row whose archive copy was
// FAILED never reached rebase, so resetting it alone re-runs the row from
// the copy onward.
func (s *Store) ResetFailed(ctx context.Context) (ResetCounts, error) {
	return s.resetFailed(ctx, "")
}

// ResetFailedNode is ResetFailed for the single row nodeUUID -- the
// per-row "Retry" in the tray window's failed-rows list. Same reset, same
// transaction shape; a row with no FAILED step is left alone and reported
// as zero resets, never an error, so a retry racing a drain pass that
// already re-queued it is harmless.
func (s *Store) ResetFailedNode(ctx context.Context, nodeUUID string) (ResetCounts, error) {
	if nodeUUID == "" {
		return ResetCounts{}, fmt.Errorf("queue: reset failed: nodeUUID is required")
	}
	return s.resetFailed(ctx, nodeUUID)
}

// resetFailed implements ResetFailed (nodeUUID "") and ResetFailedNode.
func (s *Store) resetFailed(ctx context.Context, nodeUUID string) (ResetCounts, error) {
	var c ResetCounts
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return c, fmt.Errorf("queue: reset failed: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// nodeFilter matches every row when nodeUUID is "" and exactly one row
	// otherwise, so both entry points share one statement per step.
	const nodeFilter = ` AND (? = '' OR node_uuid = ?)`

	res, err := tx.ExecContext(ctx,
		`UPDATE queue_nodes SET archive_copy_status = ?, archive_copy_attempts = 0, archive_copy_next_attempt_unix = 0
WHERE archive_copy_status = ?`+nodeFilter,
		StatusPending, StatusFailed, nodeUUID, nodeUUID)
	if err != nil {
		return c, fmt.Errorf("queue: reset failed archive copies: %w", err)
	}
	if c.ArchiveCopies, err = res.RowsAffected(); err != nil {
		return c, fmt.Errorf("queue: reset failed archive copies: rows affected: %w", err)
	}

	res, err = tx.ExecContext(ctx,
		`UPDATE queue_nodes SET rebase_status = ?, rebase_attempts = 0, rebase_next_attempt_unix = 0
WHERE rebase_status = ?`+nodeFilter,
		StatusPending, StatusFailed, nodeUUID, nodeUUID)
	if err != nil {
		return c, fmt.Errorf("queue: reset failed rebases: %w", err)
	}
	if c.Rebases, err = res.RowsAffected(); err != nil {
		return c, fmt.Errorf("queue: reset failed rebases: rows affected: %w", err)
	}

	res, err = tx.ExecContext(ctx,
		`UPDATE queue_nodes SET upload_status = ?, upload_attempts = 0, upload_next_attempt_unix = 0,
    upload_resume_url = ''
WHERE upload_status = ?`+nodeFilter,
		StatusPending, StatusFailed, nodeUUID, nodeUUID)
	if err != nil {
		return c, fmt.Errorf("queue: reset failed uploads: %w", err)
	}
	if c.Uploads, err = res.RowsAffected(); err != nil {
		return c, fmt.Errorf("queue: reset failed uploads: rows affected: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return ResetCounts{}, fmt.Errorf("queue: reset failed: commit: %w", err)
	}
	return c, nil
}

// GCRetention is how old (by created_at_unix) a finished row must be
// before CollectGarbage may delete it. Deliberately long: a row is the
// agent's only memory that a source file was already ingested (offline
// resume, BySourcePath) and of who owns a local edit-copy name
// (ByLocalPath), so it is kept for a season, not a week.
const GCRetention = 90 * 24 * time.Hour

// GCInterval throttles CollectGarbageIfDue to one sweep per Store per
// interval: a sweep stats every old finished row's local copy, which is
// cheap once a day and wasteful on every 5s drain tick.
const GCInterval = 24 * time.Hour

// CollectGarbageIfDue runs CollectGarbage(ctx, now, GCRetention) if no
// sweep has completed on this Store within GCInterval of now; otherwise it
// returns (0, nil) without touching the database. A sweep that fails (a
// locked database, ctx cancelled at shutdown) does not count, so the next
// call tries again.
func (s *Store) CollectGarbageIfDue(ctx context.Context, now time.Time) (int, error) {
	s.gcMu.Lock()
	prev := s.lastGC
	if !prev.IsZero() && now.Sub(prev) < GCInterval {
		s.gcMu.Unlock()
		return 0, nil
	}
	s.lastGC = now // claimed, so a concurrent caller doesn't sweep too
	s.gcMu.Unlock()
	n, err := s.CollectGarbage(ctx, now, GCRetention)
	if err != nil {
		s.gcMu.Lock()
		if s.lastGC.Equal(now) {
			s.lastGC = prev
		}
		s.gcMu.Unlock()
	}
	return n, err
}

// CollectGarbage deletes rows nothing will need again and returns how many.
// A row is deleted only when all of these hold:
//
//   - it finished successfully (terminal and not FAILED): pending rows are
//     Drain's work list, and FAILED rows wait for an operator (or
//     `queue-drain -retry-failed`) -- neither is ever collected;
//   - it was created more than retention before now;
//   - no unfinished (PENDING or FAILED) sidecar upload row links to it as its
//     master;
//   - its local edit copy is gone (Lstat says it does not exist). While the
//     copy exists the row is what prune checks before deleting it, and what
//     marks the name as the agent's own; a stat error other than "not
//     there" keeps the row;
//   - it is not a deletion still to be reported: a reportable row (see
//     reportableSQL) whose local_copy_state is empty or DELETED is kept
//     until the local-delete sweep reports it (REPORTED) or prune marks it
//     AGENT_REMOVED, so GC can never swallow a deletion before it is sent;
//   - it is not MOVING: its local_path may name a file the move has not
//     reached yet, and reconciliation still has to decide where the copy is.
//
// Candidates are listed first and the connection released before any stat
// (the pool has one connection), and each DELETE re-checks the
// finished-and-old predicate, so a row changed in between is kept.
func (s *Store) CollectGarbage(ctx context.Context, now time.Time, retention time.Duration) (int, error) {
	cutoff := now.Add(-retention).Unix()
	// A finished master is also kept while an unfinished sidecar row (PENDING,
	// or FAILED and so one Retry from PENDING) links to it: Drain names that
	// sidecar after the master's server-assigned name, which only the
	// master's row remembers.
	finishedOld := `(` + terminalSQL + `) AND NOT ` + failedSQL + ` AND created_at_unix < ?` +
		` AND node_uuid NOT IN (SELECT master_node_uuid FROM queue_nodes WHERE master_node_uuid <> '' AND upload_status IN ('PENDING', 'FAILED'))` +
		` AND local_copy_state NOT IN ('` + LocalCopyDeleted + `', '` + LocalCopyMoving + `')` +
		// A reportable row whose copy absence was not yet noted is a
		// deletion nobody has detected or reported: keep it until the
		// sweep marks it (or prune marks AGENT_REMOVED).
		` AND NOT (` + reportableSQL + ` AND local_copy_state = '')`

	rows, err := s.db.QueryContext(ctx, `SELECT id, local_path FROM queue_nodes WHERE `+finishedOld+` ORDER BY id ASC`, cutoff)
	if err != nil {
		return 0, fmt.Errorf("queue: gc: list candidates: %w", err)
	}
	type candidate struct {
		id        int64
		localPath string
	}
	var cands []candidate
	for rows.Next() {
		var c candidate
		if err := rows.Scan(&c.id, &c.localPath); err != nil {
			_ = rows.Close()
			return 0, fmt.Errorf("queue: gc: scan candidate: %w", err)
		}
		cands = append(cands, c)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return 0, fmt.Errorf("queue: gc: list candidates: %w", err)
	}
	_ = rows.Close()

	deleted := 0
	for _, c := range cands {
		if _, err := os.Lstat(c.localPath); !errors.Is(err, fs.ErrNotExist) {
			continue // still there (prune may want it), or unknown: keep
		}
		res, err := s.db.ExecContext(ctx, `DELETE FROM queue_nodes WHERE id = ? AND `+finishedOld, c.id, cutoff)
		if err != nil {
			return deleted, fmt.Errorf("queue: gc: delete row %d: %w", c.id, err)
		}
		if n, err := res.RowsAffected(); err == nil {
			deleted += int(n)
		}
	}
	return deleted, nil
}

// FailedRows returns up to limit rows with a terminally FAILED archive copy
// or rebase (Record.Failed), oldest first -- the tray window's failed-rows
// list. limit <= 0 returns every failed row. Counts().Failed is the total
// to show alongside a truncated list.
func (s *Store) FailedRows(ctx context.Context, limit int) ([]Record, error) {
	query := selectCols + `
WHERE ` + failedSQL + `
ORDER BY id ASC`
	args := []any{}
	if limit > 0 {
		query += ` LIMIT ?`
		args = append(args, limit)
	}
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("queue: list failed: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []Record
	for rows.Next() {
		rec, err := scanRecordRows(rows)
		if err != nil {
			return nil, fmt.Errorf("queue: scan failed row: %w", err)
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

const selectCols = `SELECT
	id, node_uuid, kind, source_path, local_path, archive_path, archive_container_path,
	tier0_container_path, file_name, file_ext, size_bytes, mtime_unix, full_hash, fast_hash,
	node_created_payload_json, node_created_event_uuid, node_created_status, node_created_event_id,
	node_created_submitted_at_unix, node_created_attempts, node_created_next_attempt_unix, node_created_last_error,
	archive_copy_status, archive_copy_attempts, archive_copy_next_attempt_unix, archive_copy_last_error,
	rebase_status, rebase_attempts, rebase_next_attempt_unix, rebase_last_error,
	created_at_unix, origin,
	upload_status, upload_attempts, upload_next_attempt_unix, upload_last_error,
	upload_name, camera_model, capture_timestamp, source_path_hash,
	master_node_uuid, sidecar_tail, sidecar_by_name, local_edit_root,
	server_node_uuid, server_relative_path, upload_resume_url, storage_location_id
FROM queue_nodes`

// rowScanner is the subset of *sql.Row / *sql.Rows this package needs, so
// scanRecord/scanRecordRows can share one field list against either.
type rowScanner interface {
	Scan(dest ...any) error
}

func scanRecord(row *sql.Row) (Record, error) {
	return scan(row)
}

func scanRecordRows(rows *sql.Rows) (Record, error) {
	return scan(rows)
}

func scan(s rowScanner) (Record, error) {
	var r Record
	err := s.Scan(
		&r.ID, &r.NodeUUID, &r.Kind, &r.SourcePath, &r.LocalPath, &r.ArchivePath, &r.ArchiveContainerPath,
		&r.Tier0ContainerPath, &r.FileName, &r.FileExt, &r.SizeBytes, &r.MtimeUnix, &r.FullHash, &r.FastHash,
		&r.NodeCreatedPayloadJSON, &r.NodeCreatedEventUUID, &r.NodeCreatedStatus, &r.NodeCreatedEventID,
		&r.NodeCreatedSubmittedAtUnix, &r.NodeCreatedAttempts, &r.NodeCreatedNextAttemptUnix, &r.NodeCreatedLastError,
		&r.ArchiveCopyStatus, &r.ArchiveCopyAttempts, &r.ArchiveCopyNextAttemptUnix, &r.ArchiveCopyLastError,
		&r.RebaseStatus, &r.RebaseAttempts, &r.RebaseNextAttemptUnix, &r.RebaseLastError,
		&r.CreatedAtUnix, &r.Origin,
		&r.UploadStatus, &r.UploadAttempts, &r.UploadNextAttemptUnix, &r.UploadLastError,
		&r.UploadName, &r.CameraModel, &r.CaptureTimestamp, &r.SourcePathHash,
		&r.MasterNodeUUID, &r.SidecarTail, &r.SidecarByName, &r.LocalEditRoot,
		&r.ServerNodeUUID, &r.ServerRelativePath, &r.UploadResumeURL, &r.StorageLocationID,
	)
	return r, err
}
