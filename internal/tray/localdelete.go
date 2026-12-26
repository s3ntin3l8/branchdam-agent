package tray

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"
)

// DeletedCopy is one local edit copy the operator deleted that the server
// has not been told about yet (waiting on the "ask" answer, or a send that
// will be retried): what the status page lists.
type DeletedCopy struct {
	// RowID names this copy when answering (LocalDeleteReporter.Answer).
	RowID     string `json:"rowId"`
	NodeUUID  string `json:"nodeUuid"`
	FileName  string `json:"fileName"`
	LocalPath string `json:"localPath"`
}

// LocalDeleteSweep is one LocalDeleteReporter.Sweep's outcome.
type LocalDeleteSweep struct {
	// Sent is how many deletions were reported to the server.
	Sent int
	// Awaiting are the deletions still unreported after the sweep.
	Awaiting []DeletedCopy
	// Ask is true when Awaiting wait for the operator's answer rather than a
	// retry: the delete default is "ask", or a mass deletion is held back.
	Ask bool
	// Review is true when the server accepts "Hide and review" as an answer.
	Review bool
}

// LocalDeleteReporter detects deleted local edit copies and reports them
// per the device's delete default. Implemented in cmd/branchdam-agent over
// internal/localdelete, so internal/tray never imports internal/queue.
type LocalDeleteReporter interface {
	Sweep(ctx context.Context) (LocalDeleteSweep, error)
	// Answer reports the still-pending deletions among rowIDs
	// (DeletedCopy.RowID) with the scope of answer (trash: everywhere,
	// keep: here, review: review), returning how many were sent.
	Answer(ctx context.Context, rowIDs []string, answer LocalDeleteAnswer) (int, error)
	// Pending lists the deletions not yet reported, without sending
	// anything (unlike Sweep, which applies the device's delete default).
	Pending(ctx context.Context) ([]DeletedCopy, error)
}

// LocalDeleteAnswer is the operator's reply to LocalDeletePrompt.
type LocalDeleteAnswer int

const (
	// LocalDeleteLater means no answer (the prompt was dismissed or failed).
	LocalDeleteLater LocalDeleteAnswer = iota
	// LocalDeleteTrash is "Trash on server".
	LocalDeleteTrash
	// LocalDeleteKeep is "Keep on server".
	LocalDeleteKeep
	// LocalDeleteReview is "Hide and review".
	LocalDeleteReview
)

// LocalDeletePrompt asks the operator "N local copies deleted. Also trash
// on server?" with Trash on server / Keep on server choices, plus Hide and
// review when review is true.
type LocalDeletePrompt func(ctx context.Context, n int, review bool) LocalDeleteAnswer

// localDeleteReprompt is how long a dismissed prompt stays quiet when no
// further copy has been deleted since.
const localDeleteReprompt = time.Hour

// RemovalSummary is the outcome of the last server-requested removal pass
// (local edit copies of assets the server trashed everywhere).
type RemovalSummary struct {
	At           time.Time `json:"at"`
	Removed      int       `json:"removed"`
	KeptModified int       `json:"keptModified"`
	NotFound     int       `json:"notFound"`
	Declined     int       `json:"declined"`
	// Text is the status page line, e.g. "Removed 3 local copies the server
	// trashed; kept 1 edited copy".
	Text string `json:"text"`
}

func copyNoun(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// removalText renders the status line for a pass.
func removalText(removed, kept, notFound, declined int) string {
	var parts []string
	if removed > 0 {
		parts = append(parts, fmt.Sprintf("Removed %d local %s the server trashed", removed, copyNoun(removed, "copy", "copies")))
	}
	if kept > 0 {
		parts = append(parts, fmt.Sprintf("kept %d edited %s", kept, copyNoun(kept, "copy", "copies")))
	}
	if declined > 0 {
		parts = append(parts, fmt.Sprintf("left %d %s outside the edit folder", declined, copyNoun(declined, "copy", "copies")))
	}
	if notFound > 0 {
		parts = append(parts, fmt.Sprintf("%d had no local copy", notFound))
	}
	if len(parts) == 0 {
		return ""
	}
	out := strings.Join(parts, "; ")
	return strings.ToUpper(out[:1]) + out[1:]
}

// NewRemovalSummary builds a RemovalSummary (with its status line) for a pass.
func NewRemovalSummary(at time.Time, removed, kept, notFound, declined int) RemovalSummary {
	return RemovalSummary{At: at, Removed: removed, KeptModified: kept, NotFound: notFound, Declined: declined,
		Text: removalText(removed, kept, notFound, declined)}
}

// RemovalPasser is implemented by a LocalDeleteReporter that can also carry
// out the removals the server queued after an "everywhere" trash. It is
// optional: the Runner type-asserts for it. ok is false when there was
// nothing to do (no pending removals, or none handled).
type RemovalPasser interface {
	RemoveTrashed(ctx context.Context) (sum RemovalSummary, ok bool, err error)
}

type localDeleteState struct {
	lastRemoval *RemovalSummary
	mu          sync.Mutex
	reporter    LocalDeleteReporter
	prompt      LocalDeletePrompt
	pending     []DeletedCopy
	promptAt    time.Time
	promptedN   int
	review      bool
	running     bool
}

// SetLocalDeleteReporter wires the deleted-copy reporter and the prompt
// used for the "ask" default. Either may be nil.
func (r *Runner) SetLocalDeleteReporter(rep LocalDeleteReporter, prompt LocalDeletePrompt) {
	r.localDelete.mu.Lock()
	r.localDelete.reporter = rep
	r.localDelete.prompt = prompt
	r.localDelete.mu.Unlock()
}

// DeletedCopies returns the deletions not yet reported to the server.
func (r *Runner) DeletedCopies() []DeletedCopy {
	r.localDelete.mu.Lock()
	defer r.localDelete.mu.Unlock()
	return append([]DeletedCopy(nil), r.localDelete.pending...)
}

// DeletedCopiesReview is true when the last sweep found that the server
// accepts "Hide and review" for the deleted copies.
func (r *Runner) DeletedCopiesReview() bool {
	r.localDelete.mu.Lock()
	defer r.localDelete.mu.Unlock()
	return r.localDelete.review
}

// LastRemoval returns the last server-requested removal pass that handled
// anything, or nil.
func (r *Runner) LastRemoval() *RemovalSummary {
	r.localDelete.mu.Lock()
	defer r.localDelete.mu.Unlock()
	if r.localDelete.lastRemoval == nil {
		return nil
	}
	c := *r.localDelete.lastRemoval
	return &c
}

// TriggerLocalDeleteSweep detects deleted local edit copies and applies the
// device's delete default; for "ask" it shows the prompt and sends the
// answer. It never blocks a concurrent sweep, and does nothing while paused
// or with an incomplete config (no server to tell).
func (r *Runner) TriggerLocalDeleteSweep(ctx context.Context) {
	if r.paused.Load() || r.ConfigIncomplete() {
		return
	}
	st := &r.localDelete
	st.mu.Lock()
	rep, prompt := st.reporter, st.prompt
	if rep == nil || st.running {
		st.mu.Unlock()
		return
	}
	st.running = true
	st.mu.Unlock()
	defer func() {
		st.mu.Lock()
		st.running = false
		st.mu.Unlock()
	}()

	// Server-requested removals first: a copy removed here is marked so the
	// deletion sweep below never reports it back as the user's.
	if rp, ok := rep.(RemovalPasser); ok {
		sum, did, err := rp.RemoveTrashed(ctx)
		if err != nil {
			logLocalDelete("removals", err)
		}
		if did && sum.Text != "" {
			st.mu.Lock()
			st.lastRemoval = &sum
			st.mu.Unlock()
		}
	}

	res, err := rep.Sweep(ctx)
	if err != nil {
		// A failed send keeps its items unreported; they are retried.
		logLocalDelete("sweep", err)
	}
	st.mu.Lock()
	st.pending = res.Awaiting
	st.review = res.Review
	n := len(res.Awaiting)
	// The answer covers these rows only: the ones the prompt counts.
	shown := make([]string, 0, n)
	for _, c := range res.Awaiting {
		shown = append(shown, c.RowID)
	}
	remind := res.Ask && n > 0 && prompt != nil &&
		(n > st.promptedN || time.Since(st.promptAt) >= localDeleteReprompt)
	if n == 0 {
		st.promptedN = 0
	}
	st.mu.Unlock()
	if !remind {
		return
	}

	ans := prompt(ctx, n, res.Review)
	st.mu.Lock()
	st.promptAt, st.promptedN = time.Now(), n
	st.mu.Unlock()
	if ans == LocalDeleteLater {
		return
	}
	if _, err := rep.Answer(ctx, shown, ans); err != nil {
		logLocalDelete("answer", err)
	}
	// Re-read what is still unreported (an answer that failed part-way).
	// Read-only: a Sweep here would re-apply the device default to the
	// leftovers, with a scope the operator did not choose.
	if left, err := pendingFresh(ctx, rep); err == nil {
		st.mu.Lock()
		st.pending = left
		st.mu.Unlock()
	}
}

func logLocalDelete(what string, err error) {
	slog.Warn("local deletions: "+what+" failed; unreported copies are retried", "err", err)
}

var errLocalDeleteNotConfigured = errors.New("local deletion reporting is not configured")

var errLocalDeletePaused = errors.New("tray: paused -- resume before answering")

var errLocalDeleteBusy = errors.New("tray: a deleted-copy pass is running -- try again shortly")

// AnswerDeletedCopies reports the deleted local copies named by rowIDs (the
// ones the window listed) that are still pending to the server, with the
// scope of answer -- the same call the "Also trash on server?" prompt makes, and returns how many were sent.
// The pending list is then re-read (read-only), so one that failed
// part-way stays listed. Nothing happens while paused or with an
// incomplete config (the server cannot be told). It shares the sweep's
// running flag, so it never overlaps a sweep (or its prompt) and the same
// row is never posted twice with different scopes.
func (r *Runner) AnswerDeletedCopies(ctx context.Context, rowIDs []string, answer LocalDeleteAnswer) (int, error) {
	if r.paused.Load() {
		return 0, errLocalDeletePaused
	}
	if r.ConfigIncomplete() {
		return 0, ErrConfigIncomplete
	}
	st := &r.localDelete
	st.mu.Lock()
	rep := st.reporter
	if rep == nil {
		st.mu.Unlock()
		return 0, errLocalDeleteNotConfigured
	}
	if st.running {
		st.mu.Unlock()
		return 0, errLocalDeleteBusy
	}
	st.running = true
	st.mu.Unlock()
	defer func() {
		st.mu.Lock()
		st.running = false
		st.mu.Unlock()
	}()

	n, err := rep.Answer(ctx, rowIDs, answer)
	if left, perr := pendingFresh(ctx, rep); perr == nil {
		st.mu.Lock()
		st.pending = left
		st.mu.Unlock()
	}
	return n, err
}

// pendingFresh re-reads the unreported copies under its own short deadline:
// the ctx that just ran Answer may already be spent, and a refresh skipped for
// that would leave answered copies listed until the next sweep.
func pendingFresh(ctx context.Context, rep LocalDeleteReporter) ([]DeletedCopy, error) {
	pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), statusQueueReadTimeout)
	defer cancel()
	return rep.Pending(pctx)
}
