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

	rowUUID string // the queue row's node_uuid, for marking it reported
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
	// Policy is the delete default applied ("" when the server sent none).
	Policy string
}

// Detect marks every reportable row whose local copy no longer exists under
// root as deleted, and returns how many it newly marked. It does nothing
// when root itself is missing or unreadable: an unmounted edit SSD makes
// every copy look gone, and none of those is a deletion.
func Detect(ctx context.Context, store *queue.Store, root string) (int, error) {
	if root == "" {
		return 0, nil
	}
	if info, err := os.Stat(root); err != nil || !info.IsDir() {
		return 0, fmt.Errorf("localdelete: edit root %q is not available, skipping detection: %v", root, err)
	}
	cands, err := store.LocalCopyCandidates(ctx)
	if err != nil {
		return 0, err
	}
	cleanRoot := filepath.Clean(root)
	n := 0
	for _, r := range cands {
		if err := ctx.Err(); err != nil {
			return n, err
		}
		inRoot := underRoot(cleanRoot, r.LocalPath)
		if _, err := os.Lstat(r.LocalPath); !errors.Is(err, fs.ErrNotExist) {
			continue // still there, or unknown: keep
		}
		// An offline ingest commits the row before it renames the copy into
		// place; a run that died in between left it under its temp name.
		if r.Origin != queue.OriginUpload && ingest.FinishPlacement(ctx, r.LocalPath, r.FullHash, r.SizeBytes) {
			continue
		}
		if !inRoot {
			// Out of the reporting scope (e.g. localEditRoot was changed):
			// never reported, but marked so row GC can still collect it.
			if err := store.MarkLocalCopyAgentRemoved(ctx, r.NodeUUID); err != nil {
				return n, err
			}
			continue
		}
		// Compare-and-set on the path just found gone: a re-sort that moved
		// the copy since then has already pointed the row at its new path.
		ok, err := store.MarkLocalCopyDeletedAt(ctx, r.NodeUUID, r.LocalPath)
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
	items := make([]Item, 0, len(recs))
	for _, r := range recs {
		items = append(items, Item{NodeUUID: r.ReportNodeUUID(), FileName: r.FileName, LocalPath: r.LocalPath, rowUUID: r.NodeUUID})
	}
	return items, nil
}

// ScopeFor maps a handshake delete default to the scope to send; ok is
// false for "ask" and for an absent or unknown default.
func ScopeFor(deleteDefault string) (scope string, ok bool) {
	switch deleteDefault {
	case branchdam.DeleteDefaultTrash:
		return branchdam.DeleteScopeEverywhere, true
	case branchdam.DeleteDefaultIgnore:
		return branchdam.DeleteScopeHere, true
	}
	return "", false
}

// Sweep detects deleted copies under root and applies deleteDefault:
// "trash" reports each with scope everywhere, "ignore" with scope here,
// "ask" reports nothing and leaves the items in Awaiting until Answer. With
// no default (an older server) nothing is sent and that is logged.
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
	scope, ok := ScopeFor(deleteDefault)
	switch {
	case ok:
		sent, left, err := send(ctx, client, store, agentID, scope, pending)
		res.Sent, res.Awaiting = sent, left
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
			if err := store.MarkLocalCopySkipped(ctx, it.rowUUID); err != nil {
				return res, err
			}
		}
	}
	return res, nil
}

// Answer reports every pending deletion with scope, the operator's answer
// to an "ask" prompt: trash=true sends everywhere, false sends here.
func Answer(ctx context.Context, client Poster, store *queue.Store, agentID string, trash bool) (int, error) {
	scope := branchdam.DeleteScopeHere
	if trash {
		scope = branchdam.DeleteScopeEverywhere
	}
	pending, err := Pending(ctx, store)
	if err != nil {
		return 0, err
	}
	sent, _, err := send(ctx, client, store, agentID, scope, pending)
	return sent, err
}

// send posts one EVENT_NODE_DELETED per item and marks each reported once
// the server accepts it. A failure keeps that item (and every later one)
// unreported for the next pass.
func send(ctx context.Context, client Poster, store *queue.Store, agentID, scope string, items []Item) (int, []Item, error) {
	sent := 0
	for i, it := range items {
		if _, err := client.PostNodeDeleted(ctx, agentID, branchdam.NodeDeletedPayload{NodeUUID: it.NodeUUID, Scope: scope}); err != nil {
			return sent, items[i:], fmt.Errorf("localdelete: report %s: %w", it.NodeUUID, err)
		}
		if err := store.MarkLocalCopyReported(ctx, it.rowUUID); err != nil {
			return sent, items[i:], err
		}
		sent++
	}
	return sent, nil, nil
}
