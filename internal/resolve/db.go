// Package resolve reads DaVinci Resolve's project database (PostgreSQL
// Project Server or local SQLite disk database) to recover timeline-to-clip
// relationships. Production sync sends a complete snapshot to branchDAM's
// synchronous Resolve reconciliation endpoint (issue #184).
//
// The schema was reverse-engineered from a live DaVinci Resolve 19 Project
// Server instance (PostgreSQL 13, using the Resolve 19 Project Server defaults;
// rotate before exposing to a network). The
// key relationship chain is:
//
//	SM_Project → Sm2Timeline → Sm2Sequence → Sm2TiTrack → Sm2TiItem
//	                                                       ↓
//	                                                  MediaFilePath
//
// Codec/resolution metadata lives in binary blobs (BtVideoInfo.Clip,
// BtVideoInfo.Geometry) and is not queryable as SQL; this package only
// uses the queryable columns (MediaFilePath, In, Start, Duration).
package resolve

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"strings"

	// SQLite driver — local disk databases use the same schema.
	_ "modernc.org/sqlite"
)

// DB is a read-only handle on a DaVinci Resolve project database.
type DB struct {
	db   *sql.DB
	conn *sql.Conn // pinned read-only session; avoids reconnecting writable
}

// Open opens a PostgreSQL or SQLite connection based on databaseURL's scheme.
//
// PostgreSQL: "postgres://user:pass@host:5432/dbname" or "postgresql://..."
// SQLite:     "file:/path/to/project.db?mode=ro"
//
// Disk SQLite connections are forced into mode=ro. PostgreSQL uses a
// pinned session with default_transaction_read_only=on. Both drivers use
// SetMaxOpenConns(1), matching the Luminar catalog convention.
//
// A PostgreSQL URL that names no password, for no user or for "postgres", is
// tried with Resolve's default login first (see openPostgres).
func Open(ctx context.Context, databaseURL string) (*DB, error) {
	driver, dsn, err := parseURL(databaseURL)
	if err != nil {
		return nil, err
	}
	if driver == "postgres" {
		return openPostgres(ctx, dsn)
	}
	return openDSN(ctx, driver, dsn, databaseURL)
}

// openDSN connects with dsn; errors name databaseURL without its credentials.
func openDSN(ctx context.Context, driver, dsn, databaseURL string) (*DB, error) {
	db, err := sql.Open(driver, dsn)
	if err != nil {
		return nil, fmt.Errorf("resolve: open %s: %w", StripCredentials(databaseURL), err)
	}
	db.SetMaxOpenConns(1)
	if driver == "sqlite" {
		// SQLite's mode=ro lives in the DSN and applies to every future
		// connection. Pinning one connection would deadlock callers that
		// use the DB handle to seed an in-memory test database.
		if err := db.PingContext(ctx); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("resolve: ping %s: %w", StripCredentials(databaseURL), err)
		}
		return &DB{db: db}, nil
	}

	conn, err := db.Conn(ctx)
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("resolve: connect %s: %w", StripCredentials(databaseURL), err)
	}
	if err := conn.PingContext(ctx); err != nil {
		_ = conn.Close()
		_ = db.Close()
		return nil, fmt.Errorf("resolve: ping %s: %w", StripCredentials(databaseURL), err)
	}
	if _, err := conn.ExecContext(ctx, "SET default_transaction_read_only = on"); err != nil {
		_ = conn.Close()
		_ = db.Close()
		return nil, fmt.Errorf("resolve: enforce PostgreSQL read-only session: %w", err)
	}
	return &DB{db: db, conn: conn}, nil
}

// Close releases the underlying connection.
func (d *DB) Close() error {
	if d.conn != nil {
		if err := d.conn.Close(); err != nil {
			_ = d.db.Close()
			return err
		}
	}
	return d.db.Close()
}

// CheckDatabaseURL reports whether databaseURL can name a database at all. A
// URL that fails it (an unexpanded ${VAR} included) says nothing about which
// database was meant.
func CheckDatabaseURL(databaseURL string) error {
	if strings.Contains(databaseURL, "${") {
		return errors.New("resolve: database URL holds an unexpanded ${VAR} placeholder")
	}
	_, _, err := parseURL(databaseURL)
	return err
}

// FilePath is the cleaned file path a file: database URL names, or "" for any
// other URL. Different spellings of one file give the same path.
func FilePath(databaseURL string) string {
	u, err := url.Parse(databaseURL)
	if err != nil || u.Scheme != "file" {
		return ""
	}
	p := u.Path
	if u.Opaque != "" {
		if p, err = url.PathUnescape(u.Opaque); err != nil {
			return ""
		}
	}
	// file:///C:/... and file:C:/... name the same Windows file.
	if len(p) > 2 && p[0] == '/' && p[2] == ':' {
		p = p[1:]
	}
	if p == "" {
		return ""
	}
	return filepath.Clean(filepath.FromSlash(p))
}

// parseURL detects the driver and normalizes the DSN from a database URL.
func parseURL(databaseURL string) (driver, dsn string, err error) {
	switch {
	case strings.HasPrefix(databaseURL, "postgres://") || strings.HasPrefix(databaseURL, "postgresql://"):
		// url.Parse errors quote the whole URL, password included, so the
		// driver must never be the one to report them.
		if _, parseErr := url.Parse(databaseURL); parseErr != nil {
			return "", "", errors.New("resolve: invalid PostgreSQL URL")
		}
		return "postgres", databaseURL, nil
	case strings.HasPrefix(databaseURL, "file:"):
		if strings.HasPrefix(databaseURL, "file::memory:") {
			// In-memory databases are test fixtures, not Resolve disk
			// catalogs; they must remain writable to seed schema/rows.
			return "sqlite", databaseURL, nil
		}
		// Enforce read-only even when an explicit URL contains mode=rw.
		u, parseErr := url.Parse(databaseURL)
		if parseErr != nil {
			return "", "", fmt.Errorf("resolve: invalid SQLite URL: %w", parseErr)
		}
		q := u.Query()
		q.Set("mode", "ro")
		u.RawQuery = q.Encode()
		return "sqlite", u.String(), nil
	default:
		return "", "", fmt.Errorf("resolve: unsupported database URL scheme: %s (expected postgres://... or file:...)", StripCredentials(databaseURL))
	}
}

// TimelineClips runs query against the database and scans the result into
// TimelineClip values. query must select exactly 8 columns in the order
// DefaultTimelineQuery documents: timeline_name, clip_name, media_file_path,
// in_point, start_frame, duration, item_id, timeline_id.
//
// A row with an empty media_file_path is left out and counted in skipped. If
// every row is empty the query fails, since that points to a schema mismatch.
func (d *DB) TimelineClips(ctx context.Context, query string) (clips []TimelineClip, skipped int, err error) {
	var rows *sql.Rows
	if d.conn != nil {
		rows, err = d.conn.QueryContext(ctx, query)
	} else {
		rows, err = d.db.QueryContext(ctx, query)
	}
	if err != nil {
		return nil, 0, fmt.Errorf("resolve: run timeline query: %w", err)
	}
	defer func() { _ = rows.Close() }()

	cols, err := rows.Columns()
	if err != nil {
		return nil, 0, fmt.Errorf("resolve: read result columns: %w", err)
	}
	if len(cols) != 8 {
		return nil, 0, fmt.Errorf("resolve: timeline query must select exactly 8 columns (timeline_name, clip_name, media_file_path, in_point, start_frame, duration, item_id, timeline_id), got %d: %v", len(cols), cols)
	}

	for rows.Next() {
		var clip TimelineClip
		if err := rows.Scan(
			&clip.TimelineName,
			&clip.ClipName,
			&clip.MediaFilePath,
			&clip.InPoint,
			&clip.StartFrame,
			&clip.Duration,
			&clip.ItemID,
			&clip.TimelineID,
		); err != nil {
			return nil, 0, fmt.Errorf("resolve: scan timeline row: %w", err)
		}
		if clip.MediaFilePath == "" {
			skipped++
			continue
		}
		clips = append(clips, clip)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("resolve: iterate timeline rows: %w", err)
	}
	if skipped > 0 && len(clips) == 0 {
		return nil, 0, fmt.Errorf("resolve: timeline query returned an empty media_file_path in all %d rows — likely a schema mismatch", skipped)
	}
	return clips, skipped, nil
}

// CheckSchema verifies the Resolve 19 relationship-chain tables/columns
// without reading data. It is a capability check rather than a guessed
// Resolve version number: incompatible schemas fail before reconciliation.
func (d *DB) CheckSchema(ctx context.Context) error {
	query := DefaultTimelineQuery + " LIMIT 0"
	var rows *sql.Rows
	var err error
	if d.conn != nil {
		rows, err = d.conn.QueryContext(ctx, query)
	} else {
		rows, err = d.db.QueryContext(ctx, query)
	}
	if err != nil {
		return fmt.Errorf("resolve: schema incompatible with Resolve 19 timeline mapping: %w", err)
	}
	return rows.Close()
}
