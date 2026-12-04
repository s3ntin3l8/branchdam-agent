// Package applephotos reads an Apple Photos library read-only and links, in
// branchDAM's graph, each edited photo's rendered file to its untouched
// original and each Live Photo's video half to its still, as
// EVENT_EDGE_ATTACHED DERIVED_FROM edges.
//
// The library data is macOS-only, but the package builds and tests on every
// platform (as internal/luminar does). The schema facts it relies on were
// verified against one real library (PLModelVersion 19607); see
// docs/apple-photos-library.md for the record, Full Disk Access, and how to
// correct the mapping for another macOS version with -dump-schema.
//
// Photos keeps its own copies inside the library bundle, so path lookups
// (internal/nodeindex) never match them. Both ends of an edge are resolved
// by content instead: BLAKE3 of the file, then branchDAM's check-content.
package applephotos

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

	_ "modernc.org/sqlite" // registers the "sqlite" database/sql driver
)

// ErrNoFullDiskAccess is returned when macOS refuses to let this process
// read inside the Photos library bundle. macOS shows no permission prompt
// for direct file access (the "allow access to Photos" prompt exists only
// for PhotoKit apps), so the only fix is granting Full Disk Access by hand.
var ErrNoFullDiskAccess = errors.New("applephotos: permission denied reading the Photos library: grant Full Disk Access to the process running the agent (System Settings > Privacy & Security > Full Disk Access: the terminal app for a manual run, or the branchdam-agent binary itself under launchd), then run it again")

// DatabasePath returns <libraryPath>/database/Photos.sqlite.
func DatabasePath(libraryPath string) string {
	return filepath.Join(libraryPath, "database", "Photos.sqlite")
}

// Library is a read-only handle on a Photos library's database.
type Library struct {
	db   *sql.DB
	path string
}

// Path returns the library bundle path Library was opened with.
func (l *Library) Path() string { return l.path }

// Close releases the underlying connection.
func (l *Library) Close() error { return l.db.Close() }

// Open opens <libraryPath>/database/Photos.sqlite read-only and checks that
// every table and column DefaultLibraryQuery and LivePhotoQuery read exists
// (RequiredColumns).
// A missing one is an error naming it; there is no fallback guess.
//
// The database is opened in place with file:...?mode=ro: Photos keeps it in
// WAL mode with a live -wal/-shm, and mode=ro reads the WAL. It never uses
// ?immutable=1 (which silently ignores WAL rows) and never copies the file
// (a copy without its -wal/-shm fails mode=ro outright).
//
// A permission error stat'ing or opening the bundle or the database returns
// ErrNoFullDiskAccess. That check runs before SQLite is involved, because
// SQLite reports a permission failure as its own CANTOPEN error, which does
// not unwrap to fs.ErrPermission.
func Open(ctx context.Context, libraryPath string) (*Library, error) {
	l, err := openRaw(ctx, libraryPath)
	if err != nil {
		return nil, err
	}
	if err := l.checkSchema(ctx); err != nil {
		_ = l.Close()
		return nil, err
	}
	return l, nil
}

// openRaw opens the database read-only without the schema check, so
// DumpSchema can report on a library whose schema no longer matches.
func openRaw(ctx context.Context, libraryPath string) (*Library, error) {
	dbPath := DatabasePath(libraryPath)
	for _, p := range []string{libraryPath, dbPath} {
		if _, err := os.Stat(p); err != nil {
			if errors.Is(err, fs.ErrPermission) {
				return nil, fmt.Errorf("%w (%v)", ErrNoFullDiskAccess, err)
			}
			return nil, fmt.Errorf("applephotos: %w", err)
		}
	}
	// Stat succeeds on a file whose parent is searchable; reading it is a
	// separate permission. Open it once so an unreadable database is
	// reported as ErrNoFullDiskAccess, not as SQLite's opaque CANTOPEN.
	f, err := os.Open(dbPath)
	if err != nil {
		if errors.Is(err, fs.ErrPermission) {
			return nil, fmt.Errorf("%w (%v)", ErrNoFullDiskAccess, err)
		}
		return nil, fmt.Errorf("applephotos: %w", err)
	}
	_ = f.Close()

	dsn, err := readOnlyDSN(dbPath)
	if err != nil {
		return nil, fmt.Errorf("applephotos: open %s: %w", dbPath, err)
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("applephotos: open %s: %w", dbPath, err)
	}
	// One connection: a reader of a database Photos may be writing has no
	// use for more, and it keeps WAL visibility easy to reason about.
	db.SetMaxOpenConns(1)
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("applephotos: open %s: %w", dbPath, err)
	}
	return &Library{db: db, path: libraryPath}, nil
}

// readOnlyDSN builds an absolute, percent-escaped file: URI with mode=ro,
// as internal/queue's dsn does: the default library path contains a space,
// and SQLite reads '?', '#' and '%' in a raw "file:"+path as URI syntax. No
// journal_mode pragma is set -- changing it would write the file, which
// mode=ro refuses. _query_only makes a later write statement fail too.
func readOnlyDSN(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	p := filepath.ToSlash(abs)
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	q := url.Values{}
	q.Set("mode", "ro")
	q.Set("_query_only", "1")
	u := url.URL{Scheme: "file", Path: p, RawQuery: q.Encode()}
	return u.String(), nil
}

// tableColumns returns the column names of table, or an empty set if the
// table does not exist (PRAGMA table_info returns no rows for it).
func (l *Library) tableColumns(ctx context.Context, table string) (map[string]bool, error) {
	// table comes from RequiredColumns, never from input; the pragma does
	// not accept a bound parameter for the table name.
	rows, err := l.db.QueryContext(ctx, fmt.Sprintf("PRAGMA table_info(%q)", table))
	if err != nil {
		return nil, fmt.Errorf("applephotos: table_info(%s): %w", table, err)
	}
	defer func() { _ = rows.Close() }()
	cols := map[string]bool{}
	for rows.Next() {
		var (
			cid     int
			name    string
			ctype   string
			notnull int
			dflt    sql.NullString
			pk      int
		)
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			return nil, fmt.Errorf("applephotos: scan table_info(%s): %w", table, err)
		}
		cols[name] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("applephotos: iterate table_info(%s): %w", table, err)
	}
	return cols, nil
}

// ColumnPresence is one RequiredColumns entry and whether the library has it.
type ColumnPresence struct {
	Table   string
	Column  string
	Present bool
}

// schemaPresence reports every RequiredColumns entry's presence.
func (l *Library) schemaPresence(ctx context.Context) ([]ColumnPresence, error) {
	var out []ColumnPresence
	for _, tc := range RequiredColumns {
		cols, err := l.tableColumns(ctx, tc.Table)
		if err != nil {
			return nil, err
		}
		for _, c := range tc.Columns {
			out = append(out, ColumnPresence{Table: tc.Table, Column: c, Present: cols[c]})
		}
	}
	return out, nil
}

func (l *Library) checkSchema(ctx context.Context) error {
	presence, err := l.schemaPresence(ctx)
	if err != nil {
		return err
	}
	var missing []string
	for _, p := range presence {
		if !p.Present {
			missing = append(missing, p.Table+"."+p.Column)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("applephotos: %s is missing %s, which the library queries need (schema mapping %s; run applephotos-sync -dump-schema and see docs/apple-photos-library.md)",
			DatabasePath(l.path), strings.Join(missing, ", "), SchemaMappingVersion)
	}
	return nil
}

// DumpSchema opens libraryPath read-only, without the schema check, and
// reports whether each table and column the query uses is present. It
// backs applephotos-sync -dump-schema, for diagnosing another macOS
// version. A permission error is still ErrNoFullDiskAccess.
func DumpSchema(ctx context.Context, libraryPath string) ([]ColumnPresence, error) {
	l, err := openRaw(ctx, libraryPath)
	if err != nil {
		return nil, err
	}
	defer func() { _ = l.Close() }()
	return l.schemaPresence(ctx)
}

// EditedAsset is one row of DefaultLibraryQuery: an edited photo in the
// user's own library, with the facts needed to find its original and its
// full-size render on disk.
type EditedAsset struct {
	UUID             string
	Directory        string // ZDIRECTORY: the UUID's first character
	FileName         string // ZFILENAME: <UUID>.<ext>
	OriginalFileName string // import name, e.g. IMG_1234.HEIC
	DateCreated      float64
	Trashed          bool
	Hidden           bool
	EditorBundleID   string
	MasterCount      int  // original master resource rows; exactly 1 expected
	MasterLocal      bool // the master is on this disk (ZLOCALAVAILABILITY=1)
	RenderCount      int  // full-size render resource rows; exactly 1 expected
	RenderLocal      bool
	RenderLength     int64 // the render row's ZDATALENGTH
}

// appleEpochOffset is the Unix time of 2001-01-01T00:00:00Z, the epoch
// ZDATECREATED counts from.
const appleEpochOffset = 978307200

// CreatedUnix returns DateCreated as Unix seconds.
func (a EditedAsset) CreatedUnix() int64 {
	return int64(a.DateCreated) + appleEpochOffset
}

// EditedAssets runs DefaultLibraryQuery.
func (l *Library) EditedAssets(ctx context.Context) ([]EditedAsset, error) {
	rows, err := l.db.QueryContext(ctx, DefaultLibraryQuery)
	if err != nil {
		return nil, fmt.Errorf("applephotos: run edited-asset query: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []EditedAsset
	for rows.Next() {
		var (
			a                               EditedAsset
			uuid                            sql.NullString
			trashed, hidden, mLocal, rLocal int64
			masterCount, renderCount        int64
			renderLength                    int64
		)
		if err := rows.Scan(&uuid, &a.Directory, &a.FileName, &a.OriginalFileName, &a.DateCreated,
			&trashed, &hidden, &a.EditorBundleID, &masterCount, &mLocal, &renderCount, &rLocal, &renderLength); err != nil {
			return nil, fmt.Errorf("applephotos: scan edited-asset row: %w", err)
		}
		a.UUID = uuid.String
		a.Trashed = trashed != 0
		a.Hidden = hidden != 0
		a.MasterCount = int(masterCount)
		a.MasterLocal = mLocal != 0
		a.RenderCount = int(renderCount)
		a.RenderLocal = rLocal != 0
		a.RenderLength = renderLength
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("applephotos: iterate edited-asset rows: %w", err)
	}
	return out, nil
}

// LivePhotoAsset is one row of LivePhotoQuery: a Live Photo in the user's
// own library, with the facts needed to find its still and its video half
// on disk.
type LivePhotoAsset struct {
	UUID             string
	Directory        string // ZDIRECTORY: the UUID's first character
	FileName         string // ZFILENAME: <UUID>.<ext>, the still
	OriginalFileName string // import name, e.g. IMG_1234.HEIC
	MediaGroupUUID   string // ZMEDIAGROUPUUID; set only on Live Photos
	Trashed          bool
	Hidden           bool
	StillCount       int  // still master resource rows; exactly 1 expected
	StillLocal       bool // the still is on this disk (ZLOCALAVAILABILITY=1)
	VideoCount       int  // video-half resource rows; exactly 1 expected
	VideoLocal       bool
	VideoLength      int64 // the video row's ZDATALENGTH
}

// LivePhotoAssets runs LivePhotoQuery.
func (l *Library) LivePhotoAssets(ctx context.Context) ([]LivePhotoAsset, error) {
	rows, err := l.db.QueryContext(ctx, LivePhotoQuery)
	if err != nil {
		return nil, fmt.Errorf("applephotos: run Live Photo query: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []LivePhotoAsset
	for rows.Next() {
		var (
			a                               LivePhotoAsset
			uuid                            sql.NullString
			trashed, hidden, sLocal, vLocal int64
			stillCount, videoCount          int64
		)
		if err := rows.Scan(&uuid, &a.Directory, &a.FileName, &a.OriginalFileName, &a.MediaGroupUUID,
			&trashed, &hidden, &stillCount, &sLocal, &videoCount, &vLocal, &a.VideoLength); err != nil {
			return nil, fmt.Errorf("applephotos: scan Live Photo row: %w", err)
		}
		a.UUID = uuid.String
		a.Trashed = trashed != 0
		a.Hidden = hidden != 0
		a.StillCount = int(stillCount)
		a.StillLocal = sLocal != 0
		a.VideoCount = int(videoCount)
		a.VideoLocal = vLocal != 0
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("applephotos: iterate Live Photo rows: %w", err)
	}
	return out, nil
}
