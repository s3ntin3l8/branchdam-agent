package tray

import (
	"context"
	"log/slog"
	"sync"
	"time"
)

// DeletedCopy is one local edit copy the operator deleted that the server
// has not been told about yet (waiting on the "ask" answer, or a send that
// will be retried): what the status page lists.
type DeletedCopy struct {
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
	// Ask is true when the device's delete default is "ask": Awaiting then
	// wait for the operator's answer rather than a retry.
	Ask bool
}

// LocalDeleteReporter detects deleted local edit copies and reports them
// per the device's delete default. Implemented in cmd/branchdam-agent over
// internal/localdelete, so internal/tray never imports internal/queue.
type LocalDeleteReporter interface {
	Sweep(ctx context.Context) (LocalDeleteSweep, error)
	// Answer reports every pending deletion with scope everywhere (trash)
	// or here (keep), returning how many were sent.
	Answer(ctx context.Context, trash bool) (int, error)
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
)

// LocalDeletePrompt asks the operator "N local copies deleted. Also trash
// on server?" with Trash on server / Keep on server buttons.
type LocalDeletePrompt func(ctx context.Context, n int) LocalDeleteAnswer

// localDeleteReprompt is how long a dismissed prompt stays quiet when no
// further copy has been deleted since.
const localDeleteReprompt = time.Hour

type localDeleteState struct {
	mu        sync.Mutex
	reporter  LocalDeleteReporter
	prompt    LocalDeletePrompt
	pending   []DeletedCopy
	promptAt  time.Time
	promptedN int
	running   bool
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

	res, err := rep.Sweep(ctx)
	if err != nil {
		// A failed send keeps its items unreported; they are retried.
		logLocalDelete("sweep", err)
	}
	st.mu.Lock()
	st.pending = res.Awaiting
	n := len(res.Awaiting)
	remind := res.Ask && n > 0 && prompt != nil &&
		(n > st.promptedN || time.Since(st.promptAt) >= localDeleteReprompt)
	if n == 0 {
		st.promptedN = 0
	}
	st.mu.Unlock()
	if !remind {
		return
	}

	ans := prompt(ctx, n)
	st.mu.Lock()
	st.promptAt, st.promptedN = time.Now(), n
	st.mu.Unlock()
	if ans == LocalDeleteLater {
		return
	}
	if _, err := rep.Answer(ctx, ans == LocalDeleteTrash); err != nil {
		logLocalDelete("answer", err)
	}
	// Re-read what is still unreported (an answer that failed part-way).
	if after, err := rep.Sweep(ctx); err == nil {
		st.mu.Lock()
		st.pending = after.Awaiting
		st.mu.Unlock()
	}
}

func logLocalDelete(what string, err error) {
	slog.Warn("local deletions: "+what+" failed; unreported copies are retried", "err", err)
}
