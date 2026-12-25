package queue

import (
	"context"
	"fmt"
)

// local_copy_state values: what became of a row's local edit copy outside
// the ingest pipeline. The empty string means nothing is recorded.
const (
	// LocalCopyAgentRemoved marks a copy the agent deleted itself (prune, a
	// server-requested removal). Such a row is never reported as a deletion.
	LocalCopyAgentRemoved = "AGENT_REMOVED"
	// LocalCopyDeleted marks a copy found gone that the agent did not remove,
	// not yet reported to the server (or waiting on the operator's answer).
	LocalCopyDeleted = "DELETED"
	// LocalCopyHeld is LocalCopyDeleted for a copy gone as part of a mass
	// deletion: it is only reported once the operator answers, under any
	// delete default.
	LocalCopyHeld = "DELETED_HELD"
	// LocalCopyReported marks a deletion the server accepted; it is sent once.
	LocalCopyReported = "REPORTED"
	// LocalCopySkipped marks a deletion found while the server sent no
	// deleteDefault (an older server): it is never reported, and unlike
	// DELETED it does not hold the row back from garbage collection.
	LocalCopySkipped = "SKIPPED"
	// LocalCopyMoving marks a copy the agent is renaming (re-sort) on a
	// filesystem without hard links: for a moment its row names a path that
	// does not exist yet. The marker hides the row from the deleted-copy
	// sweep, which only looks at rows with no state. A crash mid-move leaves
	// it set until the next start resolves it (MovingLocalCopies).
	LocalCopyMoving = "MOVING"
)

// reportableSQL selects rows whose local edit copy is the Tier-1 scratch
// copy of a node the server knows: a MEDIA row whose node was registered
// (offline/online: EVENT_NODE_CREATED submitted; upload: the upload finished
// and the server minted its uuid). The archive copy's state does not matter:
// a registered node whose archive copy is still PENDING or FAILED is
// reportable too. A row still on its way to the server has nothing to trash
// there.
const reportableSQL = `kind = 'MEDIA' AND ` +
	`((origin <> 'UPLOAD' AND node_created_status = 'SUBMITTED') OR ` +
	`(origin = 'UPLOAD' AND upload_status = 'DONE' AND server_node_uuid <> ''))`

// LocalCopyCandidates returns the reportable rows with no recorded local
// copy state: the ones whose local_path DetectLocalDeletions must check.
//
// Only the columns detection needs are filled in (NodeUUID,
// ServerNodeUUID, LocalPath, FileName, Origin, FullHash, SizeBytes): the sweep runs every minute over
// every still-present copy, so it must stay cheap.
func (s *Store) LocalCopyCandidates(ctx context.Context) ([]Record, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT node_uuid, server_node_uuid, local_path, file_name, origin, full_hash, size_bytes FROM queue_nodes WHERE `+reportableSQL+` AND local_copy_state = '' ORDER BY id ASC`)
	if err != nil {
		return nil, fmt.Errorf("queue: list local copy candidates: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []Record
	for rows.Next() {
		var r Record
		if err := rows.Scan(&r.NodeUUID, &r.ServerNodeUUID, &r.LocalPath, &r.FileName, &r.Origin, &r.FullHash, &r.SizeBytes); err != nil {
			return nil, fmt.Errorf("queue: scan local copy candidates: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// TrackedLocalPaths returns the local_path of every row whose copy is still
// accounted for: present as far as recorded, being moved, or gone with the
// deletion not yet reported. Unlike LocalCopyCandidates it is not limited to
// reportable rows.
func (s *Store) TrackedLocalPaths(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT local_path FROM queue_nodes WHERE local_copy_state IN ('', ?, ?, ?)`, LocalCopyMoving, LocalCopyDeleted, LocalCopyHeld)
	if err != nil {
		return nil, fmt.Errorf("queue: list tracked local paths: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, fmt.Errorf("queue: scan tracked local paths: %w", err)
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// deletedSQL matches the states of a deletion not yet reported.
const deletedSQL = `local_copy_state IN ('` + LocalCopyDeleted + `', '` + LocalCopyHeld + `')`

// DeletedLocalCopies returns the rows found deleted and not yet reported
// (state DELETED or DELETED_HELD), oldest first.
func (s *Store) DeletedLocalCopies(ctx context.Context) ([]Record, error) {
	return s.listRecords(ctx, `WHERE `+reportableSQL+` AND `+deletedSQL+` ORDER BY id ASC`, "deleted local copies")
}

// HeldLocalCopies returns the node_uuids of the rows in state DELETED_HELD.
func (s *Store) HeldLocalCopies(ctx context.Context) (map[string]bool, error) {
	recs, err := s.listRecords(ctx, `WHERE local_copy_state = ?`, "held local copies", LocalCopyHeld)
	if err != nil {
		return nil, err
	}
	out := make(map[string]bool, len(recs))
	for _, r := range recs {
		out[r.NodeUUID] = true
	}
	return out, nil
}

func (s *Store) listRecords(ctx context.Context, where, what string, args ...any) ([]Record, error) {
	rows, err := s.db.QueryContext(ctx, selectCols+" "+where, args...)
	if err != nil {
		return nil, fmt.Errorf("queue: list %s: %w", what, err)
	}
	defer func() { _ = rows.Close() }()
	var out []Record
	for rows.Next() {
		rec, err := scanRecordRows(rows)
		if err != nil {
			return nil, fmt.Errorf("queue: scan %s: %w", what, err)
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

// ReportNodeUUID is the uuid the server knows the row's node by: the
// upload response's nodeUuid when set, else the row's own node_uuid.
func (r Record) ReportNodeUUID() string {
	if r.ServerNodeUUID != "" {
		return r.ServerNodeUUID
	}
	return r.NodeUUID
}

// setLocalCopyState is a compare-and-set of local_copy_state from one of
// froms to to, reporting whether a row changed.
func (s *Store) setLocalCopyState(ctx context.Context, nodeUUID, to string, froms ...string) (bool, error) {
	args := []any{to, nodeUUID}
	in := ""
	for i, f := range froms {
		if i > 0 {
			in += ", "
		}
		in += "?"
		args = append(args, f)
	}
	res, err := s.db.ExecContext(ctx, `UPDATE queue_nodes SET local_copy_state = ? WHERE node_uuid = ? AND local_copy_state IN (`+in+`)`, args...)
	if err != nil {
		return false, fmt.Errorf("queue: set local copy state %s for %s: %w", to, nodeUUID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("queue: set local copy state %s for %s: rows affected: %w", to, nodeUUID, err)
	}
	return n > 0, nil
}

// RequeueFailedArchiveCopy points a row whose archive copy is FAILED at a fresh
// local copy and puts that step back to PENDING with no backoff. A deletion
// noted for the old copy but not yet reported is forgotten. It reports
// whether it applied: false means the step is no longer FAILED.
func (s *Store) RequeueFailedArchiveCopy(ctx context.Context, nodeUUID, localPath string) (bool, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE queue_nodes SET local_path = ?, archive_copy_status = ?, archive_copy_attempts = 0, archive_copy_next_attempt_unix = 0,
    local_copy_state = CASE WHEN local_copy_state = ? THEN '' ELSE local_copy_state END
WHERE node_uuid = ? AND archive_copy_status = ?`, localPath, StatusPending, LocalCopyDeleted, nodeUUID, StatusFailed)
	if err != nil {
		return false, fmt.Errorf("queue: requeue archive copy for %s: %w", nodeUUID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("queue: requeue archive copy for %s: rows affected: %w", nodeUUID, err)
	}
	return n > 0, nil
}

// MarkLocalCopyAgentRemoved records that the agent is about to delete (or
// has deleted) nodeUUID's local copy, so it is never reported as a user
// deletion. Call it BEFORE removing the file: a crash in between then
// leaves the copy marked, never a removal that looks like the user's.
func (s *Store) MarkLocalCopyAgentRemoved(ctx context.Context, nodeUUID string) error {
	_, err := s.setLocalCopyState(ctx, nodeUUID, LocalCopyAgentRemoved, "", LocalCopyDeleted, LocalCopyHeld)
	return err
}

// ClearLocalCopyAgentRemoved undoes MarkLocalCopyAgentRemoved after the
// removal failed and the copy is still there.
func (s *Store) ClearLocalCopyAgentRemoved(ctx context.Context, nodeUUID string) error {
	_, err := s.setLocalCopyState(ctx, nodeUUID, "", LocalCopyAgentRemoved)
	return err
}

// MarkLocalCopyDeleted records a copy found gone that the agent did not
// remove. It applies only to a row with no state yet and reports whether it
// did.
func (s *Store) MarkLocalCopyDeleted(ctx context.Context, nodeUUID string) (bool, error) {
	return s.setLocalCopyState(ctx, nodeUUID, LocalCopyDeleted, "")
}

// MarkLocalCopyDeletedAt is MarkLocalCopyDeleted that applies only while the
// row's local_path is still localPath, the path the caller found gone. A
// re-sort that moved the copy (and its row) after the caller looked is then
// not mistaken for a deletion.
func (s *Store) MarkLocalCopyDeletedAt(ctx context.Context, nodeUUID, localPath string) (bool, error) {
	return s.markGoneAt(ctx, LocalCopyDeleted, nodeUUID, localPath)
}

// MarkLocalCopyHeldAt is MarkLocalCopyDeletedAt for a mass deletion.
func (s *Store) MarkLocalCopyHeldAt(ctx context.Context, nodeUUID, localPath string) (bool, error) {
	return s.markGoneAt(ctx, LocalCopyHeld, nodeUUID, localPath)
}

func (s *Store) markGoneAt(ctx context.Context, state, nodeUUID, localPath string) (bool, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE queue_nodes SET local_copy_state = ? WHERE node_uuid = ? AND local_path = ? AND local_copy_state = ''`, state, nodeUUID, localPath)
	if err != nil {
		return false, fmt.Errorf("queue: set local copy state %s for %s: %w", state, nodeUUID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("queue: set local copy state %s for %s: rows affected: %w", state, nodeUUID, err)
	}
	return n > 0, nil
}

// ClearLocalCopyDeleted forgets a found deletion whose file is back.
func (s *Store) ClearLocalCopyDeleted(ctx context.Context, nodeUUID string) error {
	_, err := s.setLocalCopyState(ctx, nodeUUID, "", LocalCopyDeleted, LocalCopyHeld)
	return err
}

// MarkLocalCopyReported records that the server accepted the deletion, so
// it is never sent again.
func (s *Store) MarkLocalCopyReported(ctx context.Context, nodeUUID string) error {
	_, err := s.setLocalCopyState(ctx, nodeUUID, LocalCopyReported, LocalCopyDeleted, LocalCopyHeld)
	return err
}

// MarkLocalCopySkipped records that a found deletion will not be reported
// because the server has no delete default, so the row is collectable.
func (s *Store) MarkLocalCopySkipped(ctx context.Context, nodeUUID string) error {
	_, err := s.setLocalCopyState(ctx, nodeUUID, LocalCopySkipped, LocalCopyDeleted, LocalCopyHeld)
	return err
}

// ByServerKnownUUID returns the MEDIA row the server knows by uuid: one
// whose node_uuid or server_node_uuid (the upload response's) matches. The
// newest row wins. ok is false when none exists.
func (s *Store) ByServerKnownUUID(ctx context.Context, uuid string) (Record, bool, error) {
	if uuid == "" {
		return Record{}, false, nil
	}
	recs, err := s.listRecords(ctx, `WHERE kind = 'MEDIA' AND (node_uuid = ? OR server_node_uuid = ?) ORDER BY id DESC LIMIT 1`, "rows by server uuid", uuid, uuid)
	if err != nil || len(recs) == 0 {
		return Record{}, false, err
	}
	return recs[0], true, nil
}

// HoldLocalCopy marks every row whose local_path is path as being moved by
// the agent (LocalCopyMoving), so the local-copy sweep ignores it while the
// row and the file disagree. path is recorded as the one the copy moves
// from, for a move a crash cuts short. Only rows with no state are marked.
func (s *Store) HoldLocalCopy(ctx context.Context, path string) error {
	if _, err := s.db.ExecContext(ctx, `UPDATE queue_nodes SET local_copy_state = ?, local_copy_alt_path = local_path WHERE local_path = ? AND local_copy_state = ''`, LocalCopyMoving, path); err != nil {
		return fmt.Errorf("queue: hold local copy %s: %w", path, err)
	}
	return nil
}

// ReleaseLocalCopy undoes HoldLocalCopy for the rows whose local_path is path.
func (s *Store) ReleaseLocalCopy(ctx context.Context, path string) error {
	if _, err := s.db.ExecContext(ctx, `UPDATE queue_nodes SET local_copy_state = '', local_copy_alt_path = '' WHERE local_path = ? AND local_copy_state = ?`, path, LocalCopyMoving); err != nil {
		return fmt.Errorf("queue: release local copy %s: %w", path, err)
	}
	return nil
}

// MovingCopy is a row left LocalCopyMoving: its local_path, and the path the
// copy was being moved from ("" when unknown).
type MovingCopy struct {
	NodeUUID  string
	LocalPath string
	FromPath  string
}

// MovingLocalCopies lists the rows marked LocalCopyMoving. Read before this
// process starts moving anything, they are the moves a crash cut short.
func (s *Store) MovingLocalCopies(ctx context.Context) ([]MovingCopy, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT node_uuid, local_path, local_copy_alt_path FROM queue_nodes WHERE local_copy_state = ? ORDER BY id ASC`, LocalCopyMoving)
	if err != nil {
		return nil, fmt.Errorf("queue: list moving local copies: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []MovingCopy
	for rows.Next() {
		var m MovingCopy
		if err := rows.Scan(&m.NodeUUID, &m.LocalPath, &m.FromPath); err != nil {
			return nil, fmt.Errorf("queue: scan moving local copies: %w", err)
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// FinishLocalMove ends nodeUUID's LocalCopyMoving mark, recording localPath
// as where the copy is.
func (s *Store) FinishLocalMove(ctx context.Context, nodeUUID, localPath string) error {
	if _, err := s.db.ExecContext(ctx, `UPDATE queue_nodes SET local_path = ?, local_copy_state = '', local_copy_alt_path = '' WHERE node_uuid = ? AND local_copy_state = ?`, localPath, nodeUUID, LocalCopyMoving); err != nil {
		return fmt.Errorf("queue: finish local move for %s: %w", nodeUUID, err)
	}
	return nil
}
