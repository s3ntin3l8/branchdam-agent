package tray

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/s3ntin3l8/branchdam-agent/internal/ingest"
)

type fakeResorter struct {
	r        *Runner
	root     string
	counts   map[string]int
	planErr  error
	planGate bool // the gate was held while planning
	applyGate,
	gateDuringPrompt bool
	planned, applied int
	appliedPath      string
}

func (f *fakeResorter) PickRoot(context.Context) (string, error) { return f.root, nil }

func (f *fakeResorter) Plan(context.Context, string) (ResortPlanInfo, error) {
	f.planned++
	f.planGate = f.r.GateHeld()
	if f.planErr != nil {
		return ResortPlanInfo{}, f.planErr
	}
	return ResortPlanInfo{PlanPath: "/cfg/resort-plan-1.json", Counts: f.counts}, nil
}

func (f *fakeResorter) Apply(_ context.Context, planPath string) (ResortApplyInfo, error) {
	f.applied++
	f.appliedPath = planPath
	f.applyGate = f.r.GateHeld()
	return ResortApplyInfo{ResultPath: "/cfg/resort-result-1.json", Counts: map[string]int{ingest.ResortMoved: 3}}, nil
}

func newResortRunner(t *testing.T, answers ...ResortAnswer) (*Runner, *fakeResorter, *[]string, *[]string) {
	t.Helper()
	r := NewRunner(&fakeIngester{}, nil, "")
	f := &fakeResorter{r: r, root: "/edit", counts: map[string]int{ingest.ResortMove: 3, ingest.ResortNotOnServer: 1, ingest.ResortTrashedOnServer: 1}}
	var texts, revealed []string
	i := 0
	r.SetResorter(f, func(_ context.Context, text string, allowShow bool) ResortAnswer {
		texts = append(texts, text)
		f.gateDuringPrompt = f.gateDuringPrompt || r.GateHeld()
		if i >= len(answers) {
			return ResortCancel
		}
		i++
		return answers[i-1]
	}, func(p string) error { revealed = append(revealed, p); return nil })
	return r, f, &texts, &revealed
}

func TestResortCancelMovesNothing(t *testing.T) {
	r, f, texts, _ := newResortRunner(t, ResortCancel)
	sum, ran := r.TriggerResort(context.Background())
	if !ran || f.planned != 1 || f.applied != 0 {
		t.Fatalf("ran=%v planned=%d applied=%d", ran, f.planned, f.applied)
	}
	if !f.planGate {
		t.Error("the plan did not run under the gate")
	}
	if f.gateDuringPrompt {
		t.Error("the gate was held across the dialog")
	}
	want := "3 files to move, 2 left as they are (1 not on the server, 1 trashed on the server)"
	if len(*texts) != 1 || !strings.Contains((*texts)[0], want) {
		t.Errorf("prompt = %q, want it to contain %q", *texts, want)
	}
	if sum.PlanPath == "" || sum.ResultPath != "" || r.GateHeld() {
		t.Errorf("summary = %+v, gate held = %v", sum, r.GateHeld())
	}
}

func TestResortMoveAppliesUnderGate(t *testing.T) {
	r, f, _, _ := newResortRunner(t, ResortMove)
	sum, ran := r.TriggerResort(context.Background())
	if !ran || f.applied != 1 || f.appliedPath != "/cfg/resort-plan-1.json" {
		t.Fatalf("ran=%v applied=%d path=%q", ran, f.applied, f.appliedPath)
	}
	if !f.applyGate {
		t.Error("the apply did not run under the gate")
	}
	if r.GateHeld() {
		t.Error("the gate was not released")
	}
	if sum.Err != nil || sum.ResultPath == "" || !strings.Contains(sum.Text, "moved 3 files") {
		t.Errorf("summary = %+v", sum)
	}
}

func TestResortShowPlanThenCancel(t *testing.T) {
	r, f, texts, revealed := newResortRunner(t, ResortShowPlan, ResortCancel)
	if _, ran := r.TriggerResort(context.Background()); !ran {
		t.Fatal("not run")
	}
	if len(*revealed) != 1 || (*revealed)[0] != "/cfg/resort-plan-1.json" || len(*texts) != 2 || f.applied != 0 {
		t.Errorf("revealed=%v prompts=%d applied=%d", *revealed, len(*texts), f.applied)
	}
}

func TestResortBusyGateNeverWaits(t *testing.T) {
	r, f, _, _ := newResortRunner(t, ResortMove)
	release, ok := r.TryLockIdle()
	if !ok {
		t.Fatal("could not take the gate")
	}
	defer release()
	sum, ran := r.TriggerResort(context.Background())
	if !ran || !errors.Is(sum.Err, ErrGateBusy) || f.applied != 0 {
		t.Errorf("ran=%v err=%v applied=%d", ran, sum.Err, f.applied)
	}
}

func TestResortNothingToMoveAsksNothing(t *testing.T) {
	r, f, texts, _ := newResortRunner(t, ResortMove)
	f.counts = map[string]int{ingest.ResortNotOnServer: 2}
	sum, ran := r.TriggerResort(context.Background())
	if !ran || len(*texts) != 0 || f.applied != 0 || !strings.Contains(sum.Text, "nothing to move") {
		t.Errorf("ran=%v prompts=%v applied=%d text=%q", ran, *texts, f.applied, sum.Text)
	}
}

func TestResortPlanErrorIsReported(t *testing.T) {
	r, f, texts, _ := newResortRunner(t, ResortMove)
	f.planErr = errors.New("server unreachable")
	sum, ran := r.TriggerResort(context.Background())
	if !ran || sum.Err == nil || len(*texts) != 0 || f.applied != 0 {
		t.Errorf("ran=%v err=%v prompts=%v applied=%d", ran, sum.Err, *texts, f.applied)
	}
}

func TestResortNotWiredOrIncomplete(t *testing.T) {
	r := NewRunner(&fakeIngester{}, nil, "")
	if _, ran := r.TriggerResort(context.Background()); ran || r.ResortAvailable() {
		t.Error("an unwired re-sort ran")
	}
	r2, f, _, _ := newResortRunner(t, ResortMove)
	r2.SetConfigIncomplete(true, []string{"server.apiKey"})
	if _, ran := r2.TriggerResort(context.Background()); ran || f.planned != 0 {
		t.Error("a re-sort ran with an incomplete config")
	}
}

func TestResortPausedDoesNotRun(t *testing.T) {
	r, f, _, _ := newResortRunner(t, ResortMove)
	r.SetPaused(true)
	if _, ran := r.TriggerResort(context.Background()); ran || f.planned != 0 {
		t.Error("a re-sort ran while paused")
	}
}

type blockingResorter struct {
	fakeResorter
	started chan struct{}
}

func (b *blockingResorter) Plan(ctx context.Context, _ string) (ResortPlanInfo, error) {
	close(b.started)
	<-ctx.Done()
	return ResortPlanInfo{}, ctx.Err()
}

func TestCancelIngestStopsAResortPlan(t *testing.T) {
	r := NewRunner(&fakeIngester{}, nil, "")
	b := &blockingResorter{fakeResorter: fakeResorter{r: r, root: "/edit"}, started: make(chan struct{})}
	r.SetResorter(b, func(context.Context, string, bool) ResortAnswer { return ResortMove }, nil)
	done := make(chan ResortSummary, 1)
	go func() { s, _ := r.TriggerResort(context.Background()); done <- s }()
	<-b.started
	if _, _, busy := r.Busy(); !busy {
		t.Error("Status().Busy is false while a re-sort plan runs")
	}
	if !r.CancelIngest() {
		t.Fatal("CancelIngest found nothing to stop")
	}
	if s := <-done; s.Err != nil || !strings.Contains(s.Text, "cancelled") {
		t.Errorf("summary = %+v", s)
	}
	if r.GateHeld() {
		t.Error("the gate was left held")
	}
	if _, _, busy := r.Busy(); busy {
		t.Error("Busy stayed set after the plan ended")
	}
}
