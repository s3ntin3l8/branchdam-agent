package tray

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/ingest"
)

// pauseGate pauses the runner while the import prompt is open, then accepts.
type pauseGate struct{ r *Runner }

func (g pauseGate) Confirm(context.Context, string, string) (bool, error) {
	g.r.SetPaused(true)
	return true, nil
}

func TestPauseDuringPromptHoldsDetectedCard(t *testing.T) {
	fi := &fakeIngester{}
	r := NewRunner(fi, nil, "")
	r.SetIngestGate(pauseGate{r})

	sum := r.TriggerDetectedIngest(context.Background(), "/media/card")
	if sum.Err != nil || len(fi.calls) != 0 {
		t.Fatalf("Err = %v, ingest calls = %v; want neither", sum.Err, fi.calls)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.pausedInserts["/media/card"] {
		t.Error("card was not held for the next resume")
	}
}

// TestPauseWhileWaitingForGate: the second of two queued imports must not
// start when the tray is paused during the first.
func TestPauseWhileWaitingForGate(t *testing.T) {
	for _, detection := range []bool{false, true} {
		fi := &fakeIngester{}
		r := NewRunner(fi, nil, "")
		// The first import holds the gate while the second one waits.
		r.lockGate()
		waiting := make(chan struct{})
		r.SetIngestGate(signalGate{waiting})
		done := make(chan IngestSummary, 1)
		go func() {
			if detection {
				done <- r.TriggerDetectedIngest(context.Background(), "/two")
				return
			}
			close(waiting)
			done <- r.TriggerIngest(context.Background(), "/two")
		}()
		<-waiting
		// Nothing observable marks the blocked Lock; if the goroutine is not
		// there yet, an earlier check stops it and the test still passes.
		time.Sleep(50 * time.Millisecond)
		r.SetPaused(true)
		r.unlockGate()
		sum := <-done

		if len(fi.calls) != 0 {
			t.Errorf("detection=%v: started %v while paused", detection, fi.calls)
		}
		if !detection && !errors.Is(sum.Err, ErrPaused) {
			t.Errorf("manual Err = %v, want ErrPaused", sum.Err)
		}
		r.mu.Lock()
		held := r.pausedInserts["/two"]
		r.mu.Unlock()
		if held != detection {
			t.Errorf("detection=%v: held = %v", detection, held)
		}
	}
}

// signalGate accepts the import and reports that the prompt was answered.
type signalGate struct{ answered chan struct{} }

func (g signalGate) Confirm(context.Context, string, string) (bool, error) {
	close(g.answered)
	return true, nil
}

func TestActionIngestWhilePausedReturnsError(t *testing.T) {
	r := NewRunner(&fakeIngester{}, nil, "")
	r.SetPaused(true)
	s := &StatusServer{Actions: r}

	card := t.TempDir()
	body, err := json.Marshal(ingestActionRequest{CardPath: card})
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	s.handleActionIngest(rec, httptest.NewRequest(http.MethodPost, "/api/actions/ingest", bytes.NewReader(body)))

	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), ErrPaused.Error()) {
		t.Errorf("status %d, body %s; want the paused error", rec.Code, rec.Body)
	}
}

func TestMenuImportsWhilePausedNotify(t *testing.T) {
	r := NewRunner(&fakeIngester{}, nil, "")
	var notes []string
	r.SetErrorNotifier(func(_, msg string) { notes = append(notes, msg) })
	r.SetPaused(true)

	r.ingestNowVolumes(context.Background(), []string{"/media/a", "/media/b"})
	if len(notes) != 1 {
		t.Errorf("Ingest now notifications = %q, want exactly one", notes)
	}

	picked := false
	var msg string
	handleImportFolder(context.Background(), r,
		func(context.Context) (string, error) { picked = true; return "/some/folder", nil },
		func(_ context.Context, m string) { msg = m })
	if picked || msg != ErrPaused.Error() {
		t.Errorf("picker opened = %v, notice = %q; want the paused notice and no picker", picked, msg)
	}
}

func TestImportFolderPausedInPickerNotifies(t *testing.T) {
	fi := &fakeIngester{result: ingest.CardResult{}}
	r := NewRunner(fi, nil, "")
	var msg string
	handleImportFolder(context.Background(), r,
		func(context.Context) (string, error) { r.SetPaused(true); return "/some/folder", nil },
		func(_ context.Context, m string) { msg = m })
	if len(fi.calls) != 0 || !strings.Contains(msg, "paused") {
		t.Errorf("ingest calls = %v, notice = %q", fi.calls, msg)
	}
}

// twoVolumes is a real *Runner with a fixed "Ingest now" volume list.
type twoVolumes struct {
	*Runner
	vols []string
}

func (v twoVolumes) IngestNowVolumes() []string { return v.vols }

// pausingIngester pauses the runner while it is importing.
type pausingIngester struct {
	*fakeIngester
	r *Runner
}

func (p *pausingIngester) IngestCard(ctx context.Context, cardRoot string) (ingest.CardResult, error) {
	p.r.SetPaused(true)
	return p.fakeIngester.IngestCard(ctx, cardRoot)
}

// TestIngestStartStopsWhenPausedMidBatch: a pause during the first volume of
// an ingest-start batch ends the batch and notifies exactly once.
func TestIngestStartStopsWhenPausedMidBatch(t *testing.T) {
	fi := &fakeIngester{}
	ing := &pausingIngester{fakeIngester: fi}
	r := NewRunner(ing, nil, "")
	ing.r = r
	var notes []string
	r.SetErrorNotifier(func(_, msg string) { notes = append(notes, msg) })

	a := twoVolumes{r, []string{"/media/a", "/media/b", "/media/c"}}
	s := &StatusServer{Addr: "127.0.0.1:38080", Token: "tok", Actions: a}
	mux := http.NewServeMux()
	s.registerAPIRoutes(mux)
	if code, got := postIngestStart(t, mux, ""); code != http.StatusAccepted || !got.Started {
		t.Fatalf("ingest-start = %d %+v, want 202 started", code, got)
	}
	// The batch flag clears after the goroutine's last write to fi and notes.
	deadline := time.Now().Add(5 * time.Second)
	for s.ingestBatch.Load() {
		if time.Now().After(deadline) {
			t.Fatal("batch still marked running")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if len(fi.calls) != 1 || fi.calls[0] != "/media/a" {
		t.Errorf("ingest calls = %v, want only /media/a", fi.calls)
	}
	if len(notes) != 1 || notes[0] != pausedNotice("/media/b") {
		t.Errorf("notifications = %q, want exactly one for /media/b", notes)
	}
}

// quittingIngester requests Quit while it is importing.
type quittingIngester struct {
	*fakeIngester
	r *Runner
}

func (q *quittingIngester) IngestCard(ctx context.Context, cardRoot string) (ingest.CardResult, error) {
	q.r.SetQuitting()
	return q.fakeIngester.IngestCard(ctx, cardRoot)
}

// TestQuittingStartsNothingNew: after Quit is requested during the first
// volume, neither the rest of the batch nor a detected card is imported.
func TestQuittingStartsNothingNew(t *testing.T) {
	fi := &fakeIngester{}
	ing := &quittingIngester{fakeIngester: fi}
	r := NewRunner(ing, nil, "")
	ing.r = r
	var notes []string
	r.SetErrorNotifier(func(_, msg string) { notes = append(notes, msg) })

	r.ingestNowVolumes(context.Background(), []string{"/media/a", "/media/b", "/media/c"})
	if len(fi.calls) != 1 || fi.calls[0] != "/media/a" {
		t.Fatalf("ingest calls = %v, want only /media/a", fi.calls)
	}
	if len(notes) != 1 || notes[0] != quittingNotice("/media/b") {
		t.Errorf("notifications = %q, want exactly one for /media/b", notes)
	}

	r.ingestNowVolumes(context.Background(), []string{"/media/d"})
	if sum := r.TriggerDetectedIngest(context.Background(), "/media/e"); sum.Err != nil {
		t.Errorf("detected Err = %v, want none", sum.Err)
	}
	if len(fi.calls) != 1 {
		t.Errorf("ingest calls = %v, want nothing new", fi.calls)
	}
}

// TestQuittingWhileWaitingForGate: an ingest queued behind the running one
// does not start once Quit is requested.
func TestQuittingWhileWaitingForGate(t *testing.T) {
	fi := &fakeIngester{}
	r := NewRunner(fi, nil, "")
	r.lockGate()
	waiting := make(chan struct{})
	r.SetIngestGate(signalGate{waiting})
	done := make(chan IngestSummary, 1)
	go func() { done <- r.TriggerDetectedIngest(context.Background(), "/two") }()
	<-waiting
	time.Sleep(50 * time.Millisecond)
	r.SetQuitting()
	r.unlockGate()
	<-done
	if len(fi.calls) != 0 {
		t.Errorf("started %v while quitting", fi.calls)
	}
}

// TestIngestStartRefusedWhileQuitting: the window's batch is refused up front.
func TestIngestStartRefusedWhileQuitting(t *testing.T) {
	fi := &fakeIngester{}
	r := NewRunner(fi, nil, "")
	r.SetQuitting()
	s := &StatusServer{Addr: "127.0.0.1:38080", Token: "tok", Actions: twoVolumes{r, []string{"/media/a"}}}
	mux := http.NewServeMux()
	s.registerAPIRoutes(mux)
	code, got := postIngestStart(t, mux, "")
	if code != http.StatusOK || got.Started || got.Err != ErrQuitting.Error() {
		t.Errorf("ingest-start = %d %+v, want refused with ErrQuitting", code, got)
	}
	if len(fi.calls) != 0 {
		t.Errorf("ingest calls = %v, want none", fi.calls)
	}
}
