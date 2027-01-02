package tray

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"

	"github.com/s3ntin3l8/branchdam-agent/internal/ingest"
)

// Re-sort scratch to match server (tray menu "Re-sort scratch to match
// server…"): plan the move of local edit copies to the server's current
// paths, ask the operator, then apply. The planning and applying logic is
// internal/ingest's (resort.go); this file is the Runner-side driver. It
// shares Runner.gate with ingest, prune and self-update, taken separately
// for the plan and for the apply -- never across the dialog, which can stay
// open for minutes and must not block a card insert.

// ResortPlanInfo is what a finished plan reports to the tray.
type ResortPlanInfo struct {
	PlanPath string
	// Counts is the plan's item count per ingest.Resort* status.
	Counts map[string]int
}

// ResortApplyInfo is what a finished apply reports to the tray.
type ResortApplyInfo struct {
	ResultPath string
	// Counts is the result's item count per outcome (ingest.ResortMoved, ...).
	Counts map[string]int
}

// Resorter is the tray's view of the re-sort. Implemented in
// cmd/branchdam-agent over internal/ingest, so internal/tray never reaches
// into config or the queue.
type Resorter interface {
	// PickRoot asks the operator for the folder to re-sort (defaulting to
	// the local edit root). An error or an empty path cancels the flow.
	PickRoot(ctx context.Context) (string, error)
	// Plan is the read-only plan step; it writes the plan file.
	Plan(ctx context.Context, root string) (ResortPlanInfo, error)
	// Apply moves the files of the plan at planPath.
	Apply(ctx context.Context, planPath string) (ResortApplyInfo, error)
}

// ResortAnswer is the operator's reply to ResortPrompt.
type ResortAnswer int

const (
	// ResortCancel is "Cancel" (and a dismissed or failed dialog): nothing moves.
	ResortCancel ResortAnswer = iota
	// ResortMove is "Move".
	ResortMove
	// ResortShowPlan is "Show plan": reveal the plan file, then ask again.
	ResortShowPlan
)

// ResortPrompt asks "N files to move, M left as they are (...)" with Move,
// Show plan (only when allowShow) and Cancel.
type ResortPrompt func(ctx context.Context, text string, allowShow bool) ResortAnswer

// ResortSummary is the outcome of a re-sort flow that got past the folder
// picker.
type ResortSummary struct {
	// PlanPath is the plan file ("" when planning failed).
	PlanPath string
	// ResultPath is the result file ("" when nothing was applied).
	ResultPath string
	// Text is a one-line description of what happened.
	Text string
	Err  error
}

type resortState struct {
	mu       sync.Mutex
	resorter Resorter
	prompt   ResortPrompt
	reveal   func(path string) error
	running  bool
	// cancelPlan stops an in-flight plan (CancelIngest calls it): a plan
	// holds the gate while it hashes, which can take long on a big tree.
	cancelPlan context.CancelFunc
}

// SetResorter wires the re-sort (nil rs disables the menu item). reveal
// shows a file in Finder or Explorer.
func (r *Runner) SetResorter(rs Resorter, prompt ResortPrompt, reveal func(path string) error) {
	r.resort.mu.Lock()
	defer r.resort.mu.Unlock()
	r.resort.resorter, r.resort.prompt, r.resort.reveal = rs, prompt, reveal
}

// ResortAvailable reports whether a re-sort is wired and the config is
// complete (a plan needs the server).
func (r *Runner) ResortAvailable() bool {
	r.resort.mu.Lock()
	ok := r.resort.resorter != nil
	r.resort.mu.Unlock()
	return ok && !r.ConfigIncomplete()
}

// resortLabels names each non-move status in the prompt, in display order.
var resortLabels = []struct{ status, label string }{
	{ingest.ResortNotOnServer, "not on the server"},
	{ingest.ResortTrashedOnServer, "trashed on the server"},
	{ingest.ResortAlreadyInPlace, "already in place"},
	{ingest.ResortTargetExists, "target exists"},
	{ingest.ResortDuplicate, "duplicate"},
	{ingest.ResortUnsafePath, "unsafe server path"},
}

// ResortPromptText is "N files to move, M left as they are (K not on the
// server, ...)".
func ResortPromptText(counts map[string]int) string {
	moves := counts[ingest.ResortMove]
	kept := 0
	var parts []string
	for _, l := range resortLabels {
		if n := counts[l.status]; n > 0 {
			kept += n
			parts = append(parts, fmt.Sprintf("%d %s", n, l.label))
		}
	}
	text := fmt.Sprintf("%d %s to move, %d left as they are", moves, copyNoun(moves, "file", "files"), kept)
	if len(parts) > 0 {
		text += " (" + strings.Join(parts, ", ") + ")"
	}
	return text + ".\n\nMoving local copies breaks editors (Luminar, Resolve, ...) that point at the old paths."
}

func resortApplyText(counts map[string]int) string {
	text := fmt.Sprintf("Re-sort: moved %d %s", counts[ingest.ResortMoved], copyNoun(counts[ingest.ResortMoved], "file", "files"))
	var skipped []string
	for _, l := range []struct{ status, label string }{
		{ingest.ResortChanged, "changed since the plan"},
		{ingest.ResortTargetExists, "target exists"},
		{ingest.ResortCrossDevice, "on another volume"},
		{ingest.ResortUnsafePath, "unsafe path"},
		{ingest.ResortFailed, "failed"},
	} {
		if n := counts[l.status]; n > 0 {
			skipped = append(skipped, fmt.Sprintf("%d %s", n, l.label))
		}
	}
	if len(skipped) > 0 {
		text += "; skipped " + strings.Join(skipped, ", ")
	}
	return text
}

// TriggerResort runs the whole flow: pick a folder, plan under the gate,
// ask, and (on "Move") apply under the gate again. ran is false when no
// re-sort is wired, the config is incomplete, or another flow is already
// open; the returned summary is meaningful only when ran is true. It never
// waits for the gate: an ingest, a prune or an update in progress ends the
// flow with ErrGateBusy.
func (r *Runner) TriggerResort(ctx context.Context) (summary ResortSummary, ran bool) {
	r.resort.mu.Lock()
	rs, prompt, reveal := r.resort.resorter, r.resort.prompt, r.resort.reveal
	if rs == nil || r.resort.running || r.ConfigIncomplete() || r.paused.Load() {
		r.resort.mu.Unlock()
		return ResortSummary{}, false
	}
	r.resort.running = true
	r.resort.mu.Unlock()
	defer func() {
		r.resort.mu.Lock()
		r.resort.running = false
		r.resort.mu.Unlock()
	}()

	root, err := rs.PickRoot(ctx)
	if err != nil || strings.TrimSpace(root) == "" {
		return ResortSummary{}, false // the picker was dismissed.
	}

	planCtx, cancelPlan := context.WithCancel(ctx)
	r.resort.mu.Lock()
	r.resort.cancelPlan = cancelPlan
	r.resort.mu.Unlock()
	info, err := resortUnderGate(r, func() (ResortPlanInfo, error) {
		// Show the plan as running work: Status().Busy is what the window's
		// Cancel button keys on, and CancelIngest stops the plan.
		r.setBusy(true, busyResort)
		defer r.setBusy(false, "")
		return rs.Plan(planCtx, root)
	})
	r.resort.mu.Lock()
	r.resort.cancelPlan = nil
	r.resort.mu.Unlock()
	cancelPlan()
	if errors.Is(err, context.Canceled) {
		summary.Text = "Re-sort: cancelled; nothing moved."
		r.resortNotify(summary.Text)
		return summary, true
	}
	if err != nil {
		return r.resortFailed(ResortSummary{Text: "Re-sort: planning failed: " + err.Error(), Err: err}), true
	}
	summary.PlanPath = info.PlanPath
	if info.Counts[ingest.ResortMove] == 0 {
		summary.Text = "Re-sort: nothing to move. " + strings.SplitN(ResortPromptText(info.Counts), "\n", 2)[0]
		r.resortNotify(summary.Text)
		return summary, true
	}

	if prompt == nil {
		summary.Text = "Re-sort: no dialog available; nothing moved."
		return summary, true
	}
	text := ResortPromptText(info.Counts)
	allowShow := reveal != nil
	answer := prompt(ctx, text, allowShow)
	for answer == ResortShowPlan && allowShow {
		if err := reveal(info.PlanPath); err != nil {
			slog.Warn("re-sort: could not reveal the plan", "path", info.PlanPath, "err", err)
		}
		allowShow = false
		answer = prompt(ctx, text, allowShow)
	}
	if answer != ResortMove {
		summary.Text = "Re-sort: cancelled; nothing moved."
		return summary, true
	}

	applied, err := resortUnderGate(r, func() (ResortApplyInfo, error) { return rs.Apply(ctx, info.PlanPath) })
	summary.ResultPath = applied.ResultPath
	if err != nil {
		summary.Err = err
		summary.Text = "Re-sort failed: " + err.Error()
		if applied.Counts != nil {
			summary.Text += " (" + resortApplyText(applied.Counts) + ")"
		}
		return r.resortFailed(summary), true
	}
	summary.Text = resortApplyText(applied.Counts)
	r.resortNotify(summary.Text)
	return summary, true
}

// resortUnderGate runs fn while holding Runner.gate, or returns
// ErrGateBusy at once when an ingest, prune or update holds it.
func resortUnderGate[T any](r *Runner, fn func() (T, error)) (T, error) {
	release, ok := r.TryLockIdle()
	if !ok {
		var zero T
		return zero, ErrGateBusy
	}
	defer release()
	return fn()
}

func (r *Runner) resortFailed(s ResortSummary) ResortSummary {
	r.resortNotify(s.Text)
	return s
}

func (r *Runner) resortNotify(msg string) {
	r.mu.Lock()
	notifier := r.notifier
	r.mu.Unlock()
	if notifier != nil {
		notifier("branchDAM Agent", msg)
	}
}

// cancelResortPlan stops a plan in flight and reports whether there was one.
func (r *Runner) cancelResortPlan() bool {
	r.resort.mu.Lock()
	cancel := r.resort.cancelPlan
	r.resort.mu.Unlock()
	if cancel == nil {
		return false
	}
	cancel()
	return true
}
