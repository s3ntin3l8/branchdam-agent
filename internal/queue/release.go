package queue

import (
	"context"
	"fmt"
)

// RowsForRelease returns every row that may stand for the local file named
// name with content fullHash: a local_path ending in that name (ASCII case
// ignored), or that BLAKE3. The caller decides which of them are the file.
func (s *Store) RowsForRelease(ctx context.Context, name, fullHash string) ([]Record, error) {
	return s.listRecords(ctx, `WHERE substr(local_path, -length(?)) = ? COLLATE NOCASE OR (full_hash <> '' AND full_hash = ? COLLATE NOCASE) ORDER BY id ASC`,
		"rows for release", name, name, fullHash)
}

// ClaimLocalCopyRemoval is MarkLocalCopyAgentRemoved that reports whether
// this call set the mark, so a removal that then fails undoes only its own.
// moving is true, and nothing is changed, for a row a re-sort is moving.
func (s *Store) ClaimLocalCopyRemoval(ctx context.Context, nodeUUID string) (claimed, moving bool, err error) {
	claimed, err = s.setLocalCopyState(ctx, nodeUUID, LocalCopyAgentRemoved, "", LocalCopyDeleted, LocalCopyHeld)
	if err != nil || claimed {
		return claimed, false, err
	}
	var state string
	if err := s.db.QueryRowContext(ctx, `SELECT local_copy_state FROM queue_nodes WHERE node_uuid = ?`, nodeUUID).Scan(&state); err != nil {
		return false, false, err
	}
	return false, state == LocalCopyMoving, nil
}

// AwaitsDeletionReport reports whether the row's deletion is still to be
// reported (DELETED or DELETED_HELD). A sender asks after it found the file
// gone: a release that removed it has claimed the row before that.
func (s *Store) AwaitsDeletionReport(ctx context.Context, nodeUUID string) (bool, error) {
	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM queue_nodes WHERE node_uuid = ? AND `+deletedSQL, nodeUUID).Scan(&n); err != nil {
		return false, fmt.Errorf("queue: deletion state of %s: %w", nodeUUID, err)
	}
	return n > 0, nil
}
