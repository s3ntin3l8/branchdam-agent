package main

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
	"github.com/s3ntin3l8/branchdam-agent/internal/localdelete"
	"github.com/s3ntin3l8/branchdam-agent/internal/queue"
	"github.com/s3ntin3l8/branchdam-agent/internal/tray"
)

// deleteDefaultHolder carries the delete setting of the latest successful
// handshake (deleteAction, else deleteDefault) from the drain pass to the
// local-deletion reporter.
type deleteDefaultHolder struct {
	mu    sync.Mutex
	value string
	known bool
	// review is true when the handshake sent deleteAction: only such a
	// server accepts scope review.
	review bool
	// pendingRemovals is the last handshake's pendingRemovalsCount.
	pendingRemovals int

	// movesMu guards interrupted, the rows a crash left mid-move, read at
	// startup before anything moves files. They live here, not on the
	// reporter, so a settings reload (which rebuilds it) keeps them.
	movesMu     sync.Mutex
	interrupted []queue.MovingCopy
}

func (h *deleteDefaultHolder) setInterrupted(m []queue.MovingCopy) {
	h.movesMu.Lock()
	h.interrupted = m
	h.movesMu.Unlock()
}

// reconcile retries the interrupted moves still open.
func (h *deleteDefaultHolder) reconcile(ctx context.Context, store *queue.Store, root string) {
	h.movesMu.Lock()
	defer h.movesMu.Unlock()
	h.interrupted = localdelete.Reconcile(ctx, store, root, h.interrupted)
}

func (h *deleteDefaultHolder) setPendingRemovals(n int) {
	h.mu.Lock()
	h.pendingRemovals = n
	h.mu.Unlock()
}

func (h *deleteDefaultHolder) getPendingRemovals() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.pendingRemovals
}

func (h *deleteDefaultHolder) set(deleteAction, deleteDefault string) {
	h.mu.Lock()
	h.value, h.known = localdelete.Action(deleteAction, deleteDefault), true
	h.review = deleteAction != ""
	h.mu.Unlock()
}

func (h *deleteDefaultHolder) get() (string, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.value, h.known
}

func (h *deleteDefaultHolder) reviewSupported() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.review
}

// localDeleteReporter implements tray.LocalDeleteReporter over
// internal/localdelete.
type localDeleteReporter struct {
	client  *branchdam.Client
	store   *queue.Store
	agentID string
	// editRoot returns the current ingest.localEditRoot.
	editRoot func() string
	defaults *deleteDefaultHolder
}

func toTrayCopies(items []localdelete.Item) []tray.DeletedCopy {
	out := make([]tray.DeletedCopy, 0, len(items))
	for _, it := range items {
		out = append(out, tray.DeletedCopy{RowID: it.RowID, NodeUUID: it.NodeUUID, FileName: it.FileName, LocalPath: it.LocalPath})
	}
	return out
}

func (l *localDeleteReporter) Sweep(ctx context.Context) (tray.LocalDeleteSweep, error) {
	l.defaults.reconcile(ctx, l.store, l.editRoot())
	def, known := l.defaults.get()
	if !known {
		return tray.LocalDeleteSweep{}, nil // no handshake yet: nothing to apply
	}
	res, err := localdelete.Sweep(ctx, l.client, l.store, l.agentID, l.editRoot(), def)
	return tray.LocalDeleteSweep{
		Sent:     res.Sent,
		Awaiting: toTrayCopies(res.Awaiting),
		Ask:      res.Ask,
		Review:   l.defaults.reviewSupported(),
	}, err
}

func (l *localDeleteReporter) Answer(ctx context.Context, rowIDs []string, answer tray.LocalDeleteAnswer) (int, error) {
	var scope string
	switch answer {
	case tray.LocalDeleteTrash:
		scope = branchdam.DeleteScopeEverywhere
	case tray.LocalDeleteKeep:
		scope = branchdam.DeleteScopeHere
	case tray.LocalDeleteReview:
		if !l.defaults.reviewSupported() {
			return 0, errors.New("the server does not offer hide and review")
		}
		scope = branchdam.DeleteScopeReview
	default:
		return 0, fmt.Errorf("unknown deleted-copy answer %d", answer)
	}
	return localdelete.Answer(ctx, l.client, l.store, l.agentID, l.editRoot(), rowIDs, scope)
}

func (l *localDeleteReporter) Pending(ctx context.Context) ([]tray.DeletedCopy, error) {
	items, err := localdelete.Pending(ctx, l.store)
	if err != nil {
		return nil, err
	}
	return toTrayCopies(items), nil
}

// RemoveTrashed implements tray.RemovalPasser: when the last handshake
// reported pending removals, it handles them over internal/localdelete.
func (l *localDeleteReporter) RemoveTrashed(ctx context.Context) (tray.RemovalSummary, bool, error) {
	if l.defaults.getPendingRemovals() <= 0 {
		return tray.RemovalSummary{}, false, nil
	}
	res, err := localdelete.RemoveTrashed(ctx, l.client, l.store, l.editRoot(), nil)
	if err == nil {
		// Everything listed was handled; the next handshake restates the count.
		l.defaults.setPendingRemovals(0)
	}
	if res.Total() == 0 {
		return tray.RemovalSummary{}, false, err
	}
	return tray.NewRemovalSummary(time.Now(), res.Removed, res.KeptModified, res.NotFound, res.Declined), true, err
}
