package queue

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/google/uuid"
)

// MarkNodeCreatedFailed ends nodeUUID's registration for good: the server
// refused its event in a way resending cannot change. A rebase still PENDING
// can then never run, so it fails with the same reason; an archive copy still
// PENDING goes ahead. ResetFailed re-queues the registration.
func (s *Store) MarkNodeCreatedFailed(ctx context.Context, nodeUUID, errMsg string) error {
	_, err := s.db.ExecContext(ctx, `
UPDATE queue_nodes SET node_created_status = ?, node_created_attempts = node_created_attempts + 1, node_created_last_error = ?,
    rebase_last_error = CASE WHEN rebase_status = 'PENDING' THEN ? ELSE rebase_last_error END,
    rebase_status = CASE WHEN rebase_status = 'PENDING' THEN 'FAILED' ELSE rebase_status END
WHERE node_uuid = ?`,
		StatusFailed, errMsg, errMsg, nodeUUID)
	if err != nil {
		return fmt.Errorf("queue: mark node_created failed for %s: %w", nodeUUID, err)
	}
	return nil
}

// resetFailedRegistrations puts FAILED registrations back to PENDING, each
// under a new event UUID: the server refused the old one, so resending it
// would only be refused again. It returns how many rows it reset.
func resetFailedRegistrations(ctx context.Context, tx *sql.Tx, nodeUUID string) (int64, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT node_uuid FROM queue_nodes WHERE node_created_status = ? AND (? = '' OR node_uuid = ?)`,
		StatusFailed, nodeUUID, nodeUUID)
	if err != nil {
		return 0, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return 0, err
		}
		ids = append(ids, id)
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	for _, id := range ids {
		eventUUID, err := uuid.NewV7()
		if err != nil {
			eventUUID = uuid.New()
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE queue_nodes SET node_created_status = ?, node_created_attempts = 0, node_created_next_attempt_unix = 0, node_created_event_uuid = ? WHERE node_uuid = ?`,
			StatusPending, eventUUID.String(), id); err != nil {
			return 0, err
		}
	}
	return int64(len(ids)), nil
}
