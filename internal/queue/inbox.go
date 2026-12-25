package queue

import (
	"context"
	"fmt"
)

// Edit inbox file states (InboxFile.State).
const (
	// InboxPending: found stable, not yet accepted by the server.
	InboxPending = "PENDING"
	// InboxSent: the server took it, or already had its bytes.
	InboxSent = "SENT"
	// InboxRejected: the server refused this content for good; it is not
	// retried until the file changes.
	InboxRejected = "REJECTED"
)

// InboxFile is what the queue remembers about one file of the edit inbox
// folder: the content (size, mtime, BLAKE3) and what became of it.
type InboxFile struct {
	Path      string
	Size      int64
	MtimeNano int64
	Hash      string
	State     string
	LastError string
}

// InboxFiles returns every remembered edit inbox file, keyed by path.
func (s *Store) InboxFiles(ctx context.Context) (map[string]InboxFile, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT path, size_bytes, mtime_ns, full_hash, state, last_error FROM inbox_files`)
	if err != nil {
		return nil, fmt.Errorf("queue: list inbox files: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := map[string]InboxFile{}
	for rows.Next() {
		var f InboxFile
		if err := rows.Scan(&f.Path, &f.Size, &f.MtimeNano, &f.Hash, &f.State, &f.LastError); err != nil {
			return nil, fmt.Errorf("queue: scan inbox file: %w", err)
		}
		out[f.Path] = f
	}
	return out, rows.Err()
}

// SaveInboxFile inserts or replaces the row for f.Path.
func (s *Store) SaveInboxFile(ctx context.Context, f InboxFile) error {
	_, err := s.db.ExecContext(ctx, `
INSERT INTO inbox_files (path, size_bytes, mtime_ns, full_hash, state, last_error)
VALUES (?, ?, ?, ?, ?, ?)
ON CONFLICT(path) DO UPDATE SET size_bytes = excluded.size_bytes, mtime_ns = excluded.mtime_ns,
	full_hash = excluded.full_hash, state = excluded.state, last_error = excluded.last_error`,
		f.Path, f.Size, f.MtimeNano, f.Hash, f.State, f.LastError)
	if err != nil {
		return fmt.Errorf("queue: save inbox file %s: %w", f.Path, err)
	}
	return nil
}

// DeleteInboxFile forgets path.
func (s *Store) DeleteInboxFile(ctx context.Context, path string) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM inbox_files WHERE path = ?`, path); err != nil {
		return fmt.Errorf("queue: delete inbox file %s: %w", path, err)
	}
	return nil
}
