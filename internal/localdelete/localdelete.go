// Package localdelete reports local edit copies a user deleted to the
// server (EVENT_NODE_DELETED), per the device's delete default.
//
// Scope is the agent's Tier-1 scratch only: the rows of queue.db whose
// local_path lies under ingest.localEditRoot. A copy the agent removed
// itself (prune, a server-requested removal) is marked in queue.db before
// the file goes (queue.Store.MarkLocalCopyAgentRemoved) and is never
// reported; a deletion is marked reported once the server accepts it, so it
// is sent only once.
package localdelete

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
	"github.com/s3ntin3l8/branchdam-agent/internal/ingest"
	"github.com/s3ntin3l8/branchdam-agent/internal/queue"
)

// Poster is the slice of *branchdam.Client this package sends with.
type Poster interface {
	PostNodeDeleted(ctx context.Context, agentID string, payload branchdam.NodeDeletedPayload) (*branchdam.EventResponse, error)
}

// Item is one deleted local copy awaiting a report or the operator's answer.
type Item struct {
	// NodeUUID is the uuid the server knows the node by: the upload
	// response's nodeUuid when set, else the queue row's own.
	NodeUUID  string `json:"nodeUuid"`
	FileName  string `json:"fileName"`
	LocalPath string `json:"localPath"`

	// RowID is the queue row's node_uuid: it names the row an Answer covers
	// and marks it reported. Two rows can share a NodeUUID.
	RowID string `json:"rowId"`
	held  bool   // part of a mass deletion: never sent without an answer
}

// Result is one Sweep's outcome.
type Result struct {
	// Detected is how many copies this sweep newly found gone.
	Detected int
	// Sent is how many deletions were reported (and are now marked so).
	Sent int
	// Awaiting lists the deletions held for the operator's answer (policy
	// "ask") or that failed to send and will be retried.
	Awaiting []Item
	// Ask is true when Awaiting needs the operator's answer: the policy is
	// "ask", or a mass deletion is held back.
	Ask bool
	// Policy is the delete default applied ("" when the server sent none).
	Policy string
}

// Detect marks every reportable row whose local copy no longer exists under
// root as deleted, and returns how many it newly marked. It marks nothing
// when root is not available (see checkRoot): an unmounted edit SSD makes
// every copy look gone, and none of those is a deletion. A mass deletion
// (see isMassDeletion) is marked held, so it is only sent once answered.
func Detect(ctx context.Context, store *queue.Store, root string) (int, error) {
	if root == "" {
		return 0, nil
	}
	if err := checkRoot(ctx, store, root); err != nil {
		return 0, err
	}
	cands, err := store.LocalCopyCandidates(ctx)
	if err != nil {
		return 0, err
	}
	cleanRoot := filepath.Clean(root)
	tracked := 0
	var missing, outside []queue.Record
	for _, r := range cands {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		inRoot := underRoot(cleanRoot, r.LocalPath)
		if inRoot {
			tracked++
		}
		if _, err := os.Lstat(r.LocalPath); !errors.Is(err, fs.ErrNotExist) {
			continue // still there, or unknown: keep
		}
		// An offline ingest commits the row before it renames the copy into
		// place; a run that died in between left it under its temp name.
		if r.Origin != queue.OriginUpload && ingest.FinishPlacement(ctx, r.LocalPath, r.FullHash, r.SizeBytes) {
			continue
		}
		if inRoot {
			missing = append(missing, r)
		} else {
			outside = append(outside, r)
		}
	}
	// The volume may have gone while the copies were being checked.
	if err := checkRoot(ctx, store, root); err != nil {
		return 0, err
	}
	for _, r := range outside {
		// Out of the reporting scope (e.g. localEditRoot was changed):
		// never reported, but marked so row GC can still collect it.
		if err := store.MarkLocalCopyAgentRemoved(ctx, r.NodeUUID); err != nil {
			return 0, err
		}
	}
	mark := store.MarkLocalCopyDeletedAt
	if isMassDeletion(len(missing), tracked) {
		slog.Warn("local deletions: too many copies gone at once; asking before anything is reported", "gone", len(missing), "tracked", tracked)
		mark = store.MarkLocalCopyHeldAt
	}
	n := 0
	for _, r := range missing {
		// Compare-and-set on the path just found gone: a re-sort that moved
		// the copy since then has already pointed the row at its new path.
		ok, err := mark(ctx, r.NodeUUID, r.LocalPath)
		if err != nil {
			return n, err
		}
		if ok {
			n++
		}
	}
	return n, nil
}

func underRoot(root, path string) bool {
	rel, err := filepath.Rel(root, filepath.Clean(path))
	if err != nil || rel == "." || rel == ".." || filepath.IsAbs(rel) {
		return false
	}
	return !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// Pending lists the deletions detected and not yet reported.
func Pending(ctx context.Context, store *queue.Store) ([]Item, error) {
	recs, err := store.DeletedLocalCopies(ctx)
	if err != nil {
		return nil, err
	}
	held, err := store.HeldLocalCopies(ctx)
	if err != nil {
		return nil, err
	}
	items := make([]Item, 0, len(recs))
	for _, r := range recs {
		items = append(items, Item{NodeUUID: r.ReportNodeUUID(), FileName: r.FileName, LocalPath: r.LocalPath, RowID: r.NodeUUID, held: held[r.NodeUUID]})
	}
	return items, nil
}

// Action picks the delete setting to apply from a handshake: deleteAction
// when it is a value this client knows, else deleteDefault (an older server
// sends no deleteAction).
func Action(deleteAction, deleteDefault string) string {
	switch deleteAction {
	case branchdam.DeleteDefaultIgnore, branchdam.DeleteDefaultTrash, branchdam.DeleteDefaultAsk, branchdam.DeleteActionHideAndReview:
		return deleteAction
	}
	// deleteDefault never carries hide_and_review; never let it reach a
	// server that did not offer it in deleteAction.
	if deleteDefault == branchdam.DeleteActionHideAndReview {
		return branchdam.DeleteDefaultAsk
	}
	return deleteDefault
}

// ScopeFor maps a delete setting (see Action) to the scope to send; ok is
// false for "ask" and for an absent or unknown setting.
func ScopeFor(deleteDefault string) (scope string, ok bool) {
	switch deleteDefault {
	case branchdam.DeleteDefaultTrash:
		return branchdam.DeleteScopeEverywhere, true
	case branchdam.DeleteDefaultIgnore:
		return branchdam.DeleteScopeHere, true
	case branchdam.DeleteActionHideAndReview:
		return branchdam.DeleteScopeReview, true
	}
	return "", false
}

// Sweep detects deleted copies under root and applies deleteDefault:
// "trash" reports each with scope everywhere, "ignore" with scope here,
// "hide_and_review" with scope review,
// "ask" reports nothing and leaves the items in Awaiting until Answer. With
// no default (an older server) nothing is sent and that is logged. A held
// mass deletion waits for Answer under every default. Nothing is sent while
// the edit root is unavailable, or when detection failed for another reason.
func Sweep(ctx context.Context, client Poster, store *queue.Store, agentID, root, deleteDefault string) (Result, error) {
	res := Result{Policy: deleteDefault}
	detected, derr := Detect(ctx, store, root)
	res.Detected = detected
	if derr != nil {
		slog.Warn("local deletions: detection skipped", "err", derr)
	}
	pending, err := Pending(ctx, store)
	if err != nil {
		return res, err
	}
	if derr != nil {
		// Fail closed: the root was not shown to be usable, so neither is
		// what is missing under it.
		res.Awaiting = pending
		return res, nil
	}
	// A file that came back is no longer a deletion.
	gone, unknown, err := dropReturned(ctx, store, pending)
	if err != nil {
		return res, err
	}
	pending = append(gone, unknown...)
	var auto, held []Item
	for _, it := range pending {
		if it.held {
			held = append(held, it)
		} else {
			auto = append(auto, it)
		}
	}
	res.Ask = deleteDefault == branchdam.DeleteDefaultAsk || (deleteDefault != "" && len(held) > 0)
	scope, ok := ScopeFor(deleteDefault)
	switch {
	case ok:
		sent, left, err := send(ctx, client, store, agentID, scope, auto)
		res.Sent, res.Awaiting = sent, append(left, held...)
		return res, err
	case deleteDefault == branchdam.DeleteDefaultAsk:
		res.Awaiting = pending
	case deleteDefault != "":
		if len(pending) > 0 {
			slog.Warn("local deletions: unrecognised deleteDefault; keeping deletions pending", "deleteDefault", deleteDefault, "deleted", len(pending))
			res.Awaiting = pending
		}
	case len(pending) > 0:
		slog.Info("local deletions: the server sent no deleteDefault (older server); reporting nothing", "deleted", len(pending))
		for _, it := range pending {
			if err := store.MarkLocalCopySkipped(ctx, it.RowID); err != nil {
				return res, err
			}
		}
	}
	return res, nil
}

// Answer reports the pending deletions named by rowIDs (Item.RowID) with
// scope, the operator's answer to an "ask" prompt (a DeleteScope*; send
// DeleteScopeReview only to a server that sent deleteAction). rowIDs are the rows the operator was shown:
// a deletion detected since stays pending, and one no longer pending is
// ignored. It sends nothing while root is unavailable, and skips a file that
// is back.
func Answer(ctx context.Context, client Poster, store *queue.Store, agentID, root string, rowIDs []string, scope string) (int, error) {
	if root != "" {
		if err := checkRoot(ctx, store, root); err != nil {
			return 0, err
		}
	}
	pending, err := Pending(ctx, store)
	if err != nil {
		return 0, err
	}
	listed := make(map[string]bool, len(rowIDs))
	for _, id := range rowIDs {
		listed[id] = true
	}
	shown := slices.DeleteFunc(pending, func(it Item) bool { return !listed[it.RowID] })
	sent, _, err := send(ctx, client, store, agentID, scope, shown)
	return sent, err
}

// send posts one EVENT_NODE_DELETED per item and marks each reported once
// the server accepts it. Each path is checked again right before it is sent
// (see dropReturned), and so is its row's state. A failure keeps that item (and every later one)
// unreported for the next pass.
func send(ctx context.Context, client Poster, store *queue.Store, agentID, scope string, items []Item) (int, []Item, error) {
	sent := 0
	var left []Item
	for i, it := range items {
		gone, unknown, err := dropReturned(ctx, store, items[i:i+1])
		if err != nil {
			return sent, append(left, items[i:]...), err
		}
		left = append(left, unknown...)
		if len(gone) == 0 {
			continue
		}
		// Asked after the path check: a release claims the row before it
		// removes the file, so one that took it since items was loaded shows.
		due, err := store.AwaitsDeletionReport(ctx, it.RowID)
		if err != nil {
			return sent, append(left, items[i:]...), err
		}
		if !due {
			continue
		}
		if _, err := client.PostNodeDeleted(ctx, agentID, branchdam.NodeDeletedPayload{NodeUUID: it.NodeUUID, Scope: scope}); err != nil {
			return sent, append(left, items[i:]...), fmt.Errorf("localdelete: report %s: %w", it.NodeUUID, err)
		}
		if err := store.MarkLocalCopyReported(ctx, it.RowID); err != nil {
			return sent, append(left, items[i:]...), err
		}
		sent++
	}
	return sent, left, nil
}
