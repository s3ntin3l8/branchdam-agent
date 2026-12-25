package queue

import (
	"context"
	"fmt"
	"path/filepath"
)

// HasArchivedUnder reports whether any row records a finished archive copy at
// a path below root.
func (s *Store) HasArchivedUnder(ctx context.Context, root string) (bool, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT archive_path FROM queue_nodes WHERE archive_copy_status = ?`, StatusDone)
	if err != nil {
		return false, fmt.Errorf("queue: list archived paths: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var path string
		if err := rows.Scan(&path); err != nil {
			return false, fmt.Errorf("queue: scan archived path: %w", err)
		}
		if rel, err := filepath.Rel(root, path); err == nil && filepath.IsLocal(rel) {
			return true, nil
		}
	}
	if err := rows.Err(); err != nil {
		return false, fmt.Errorf("queue: list archived paths: %w", err)
	}
	return false, nil
}

// RequeueArchiveCopy puts a finished archive copy back to PENDING, due at
// once, because the file is no longer at the archive path. reason is kept as
// archive_copy_last_error.
func (s *Store) RequeueArchiveCopy(ctx context.Context, nodeUUID, reason string) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE queue_nodes SET archive_copy_status = ?, archive_copy_attempts = 0, archive_copy_next_attempt_unix = 0, archive_copy_last_error = ?
WHERE node_uuid = ? AND archive_copy_status = ?`,
		StatusPending, reason, nodeUUID, StatusDone)
	if err != nil {
		return fmt.Errorf("queue: requeue archive_copy for %s: %w", nodeUUID, err)
	}
	return nil
}
