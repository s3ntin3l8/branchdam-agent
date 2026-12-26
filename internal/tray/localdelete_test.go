package tray

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"
)

type fakeLocalDeleteReporter struct {
	awaiting []DeletedCopy
	ask      bool
	answers  []LocalDeleteAnswer
	rows     [][]string
	review   bool
}

func (f *fakeLocalDeleteReporter) Sweep(context.Context) (LocalDeleteSweep, error) {
	return LocalDeleteSweep{Awaiting: f.awaiting, Ask: f.ask, Review: f.review}, nil
}

func (f *fakeLocalDeleteReporter) Pending(context.Context) ([]DeletedCopy, error) {
	return f.awaiting, nil
}

func (f *fakeLocalDeleteReporter) Answer(_ context.Context, rowIDs []string, answer LocalDeleteAnswer) (int, error) {
	f.answers = append(f.answers, answer)
	f.rows = append(f.rows, rowIDs)
	n := len(f.awaiting)
	f.awaiting = nil
	return n, nil
}

func TestLocalDeleteAskWaitsForAnswer(t *testing.T) {
	r := NewRunner(&fakeIngester{}, nil, "")
	rep := &fakeLocalDeleteReporter{ask: true, awaiting: []DeletedCopy{{NodeUUID: "u1", FileName: "a.jpg"}}}
	answer := LocalDeleteLater
	prompts := 0
	r.SetLocalDeleteReporter(rep, func(_ context.Context, n int, _ bool) LocalDeleteAnswer {
		prompts++
		if n != len(rep.awaiting) {
			t.Errorf("prompt n = %d, want %d", n, len(rep.awaiting))
		}
		return answer
	})

	// Dismissed: nothing sent, the copy stays listed on the status page.
	r.TriggerLocalDeleteSweep(context.Background())
	if len(rep.answers) != 0 {
		t.Fatalf("answers = %v before the operator answered", rep.answers)
	}
	if got := r.Status(UpdateStatus{}).DeletedCopies; len(got) != 1 || got[0].FileName != "a.jpg" {
		t.Fatalf("status DeletedCopies = %+v", got)
	}
	// Not asked again straight away for the same copy.
	r.TriggerLocalDeleteSweep(context.Background())
	if prompts != 1 {
		t.Fatalf("prompts = %d, want 1", prompts)
	}

	// A new deletion re-prompts; "Trash on server" sends everywhere.
	rep.awaiting = append(rep.awaiting, DeletedCopy{NodeUUID: "u2"})
	answer = LocalDeleteTrash
	r.TriggerLocalDeleteSweep(context.Background())
	if len(rep.answers) != 1 || rep.answers[0] != LocalDeleteTrash {
		t.Fatalf("answers = %v, want one trash", rep.answers)
	}
	if got := r.Status(UpdateStatus{}).DeletedCopies; len(got) != 0 {
		t.Fatalf("still listed after answering: %+v", got)
	}
}

type removalReporter struct {
	fakeLocalDeleteReporter
	sum RemovalSummary
}

func (f *removalReporter) RemoveTrashed(context.Context) (RemovalSummary, bool, error) {
	return f.sum, true, nil
}

func TestRemovalSummaryOnStatus(t *testing.T) {
	r := NewRunner(&fakeIngester{}, nil, "")
	rep := &removalReporter{sum: NewRemovalSummary(time.Now(), 3, 1, 0, 0)}
	r.SetLocalDeleteReporter(rep, nil)
	if r.Status(UpdateStatus{}).LastRemoval != nil {
		t.Fatal("LastRemoval set before any pass")
	}
	r.TriggerLocalDeleteSweep(context.Background())
	got := r.Status(UpdateStatus{}).LastRemoval
	want := "Removed 3 local copies the server trashed; kept 1 edited copy"
	if got == nil || got.Text != want {
		t.Fatalf("LastRemoval = %+v, want text %q", got, want)
	}
	if one := NewRemovalSummary(time.Now(), 1, 0, 0, 0).Text; one != "Removed 1 local copy the server trashed" {
		t.Fatalf("singular text = %q", one)
	}
}

func TestRunnerAnswerDeletedCopies(t *testing.T) {
	r := NewRunner(&fakeIngester{}, nil, "")
	if _, err := r.AnswerDeletedCopies(context.Background(), []string{"u1"}, LocalDeleteTrash); err == nil {
		t.Error("no reporter: want an error")
	}
	rep := &fakeLocalDeleteReporter{awaiting: []DeletedCopy{{NodeUUID: "u1", FileName: "a.jpg"}}}
	r.SetLocalDeleteReporter(rep, nil)
	r.paused.Store(true)
	if _, err := r.AnswerDeletedCopies(context.Background(), []string{"u1"}, LocalDeleteTrash); err == nil {
		t.Error("paused: want an error, and no send")
	}
	r.paused.Store(false)
	if len(rep.answers) != 0 {
		t.Errorf("paused answer reached the reporter: %v", rep.answers)
	}
	n, err := r.AnswerDeletedCopies(context.Background(), []string{"u1"}, LocalDeleteKeep)
	if err != nil || n != 1 {
		t.Fatalf("AnswerDeletedCopies = %d, %v; want 1, nil", n, err)
	}
	if len(rep.answers) != 1 || rep.answers[0] != LocalDeleteKeep {
		t.Errorf("answers = %v, want keep on server", rep.answers)
	}
	if got := r.DeletedCopies(); len(got) != 0 {
		t.Errorf("DeletedCopies after answer = %v, want empty", got)
	}
}

// partialReporter fails its answer part-way and counts Sweep calls, so a
// post-answer refresh that sweeps (re-applying the device default to the
// leftovers) is caught.
type partialReporter struct {
	fakeLocalDeleteReporter
	sweeps int
	left   []DeletedCopy
}

func (p *partialReporter) Sweep(ctx context.Context) (LocalDeleteSweep, error) {
	p.sweeps++
	return p.fakeLocalDeleteReporter.Sweep(ctx)
}

func (p *partialReporter) Answer(context.Context, []string, LocalDeleteAnswer) (int, error) {
	p.awaiting = p.left
	return 1, context.DeadlineExceeded
}

func TestAnswerDeletedCopiesRefreshesWithoutSweeping(t *testing.T) {
	r := NewRunner(&fakeIngester{}, nil, "")
	left := []DeletedCopy{{NodeUUID: "u2", FileName: "b.jpg"}}
	rep := &partialReporter{left: left}
	rep.awaiting = []DeletedCopy{{NodeUUID: "u1"}, left[0]}
	r.SetLocalDeleteReporter(rep, nil)
	n, err := r.AnswerDeletedCopies(context.Background(), []string{"u1"}, LocalDeleteKeep)
	if err == nil || n != 1 {
		t.Fatalf("AnswerDeletedCopies = %d, %v; want 1 and the send error", n, err)
	}
	if rep.sweeps != 0 {
		t.Errorf("answer refresh swept %d times; a sweep would send leftovers with the device default scope", rep.sweeps)
	}
	if got := r.DeletedCopies(); len(got) != 1 || got[0].NodeUUID != "u2" {
		t.Errorf("DeletedCopies = %+v, want the unsent leftover", got)
	}
}

func TestAnswerDeletedCopiesRefusesWhileSweepRuns(t *testing.T) {
	r := NewRunner(&fakeIngester{}, nil, "")
	rep := &fakeLocalDeleteReporter{awaiting: []DeletedCopy{{NodeUUID: "u1"}}}
	r.SetLocalDeleteReporter(rep, nil)
	r.localDelete.running = true
	if _, err := r.AnswerDeletedCopies(context.Background(), []string{"u1"}, LocalDeleteTrash); !errors.Is(err, errLocalDeleteBusy) {
		t.Fatalf("err = %v, want errLocalDeleteBusy", err)
	}
	if len(rep.answers) != 0 {
		t.Errorf("busy answer reached the reporter: %v", rep.answers)
	}
}

// A copy deleted while the prompt is open is not covered by its answer.
func TestLocalDeletePromptAnswersOnlyTheCountedCopies(t *testing.T) {
	r := NewRunner(&fakeIngester{}, nil, "")
	rep := &fakeLocalDeleteReporter{ask: true, awaiting: []DeletedCopy{{RowID: "r1"}, {RowID: "r2"}}}
	r.SetLocalDeleteReporter(rep, func(context.Context, int, bool) LocalDeleteAnswer {
		rep.awaiting = append(rep.awaiting, DeletedCopy{RowID: "r3"})
		return LocalDeleteTrash
	})
	r.TriggerLocalDeleteSweep(context.Background())
	if len(rep.rows) != 1 || !slices.Equal(rep.rows[0], []string{"r1", "r2"}) {
		t.Fatalf("answered rows = %v, want [r1 r2]", rep.rows)
	}
}

func TestLocalDeletePromptOffersReviewWhenTheServerDoes(t *testing.T) {
	for _, review := range []bool{true, false} {
		r := NewRunner(&fakeIngester{}, nil, "")
		rep := &fakeLocalDeleteReporter{ask: true, review: review, awaiting: []DeletedCopy{{RowID: "r1"}}}
		offered := !review
		r.SetLocalDeleteReporter(rep, func(_ context.Context, _ int, got bool) LocalDeleteAnswer {
			offered = got
			return LocalDeleteLater
		})
		r.TriggerLocalDeleteSweep(context.Background())
		if offered != review || r.Status(UpdateStatus{}).DeletedCopiesReview != review {
			t.Errorf("review = %v: prompt offered %v, status %v", review, offered, r.DeletedCopiesReview())
		}
	}
}
