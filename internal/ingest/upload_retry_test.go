package ingest

import (
	"context"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
	"github.com/s3ntin3l8/branchdam-agent/internal/config"
)

func newUploadEngine(u uploader, localRoot string) *Engine {
	e := NewEngine(nil, "test-agent", config.IngestConfig{
		LocalEditRoot: localRoot,
		UploadStream:  new(true),
		PathTemplate:  "2026/{original_name}",
	}, nil)
	e.Uploader = u
	e.Exiftool = &Exiftool{}
	e.IsMetered = func() (bool, error) { return false, nil }
	useExhaustedUploadRetry(e)
	return e
}

// useExhaustedUploadRetry burns the retry budget without sleeping and
// without a successful probe, so a transport-class failure latches the
// pass the way it did before retries existed.
func useExhaustedUploadRetry(e *Engine) {
	e.After = func(time.Duration) <-chan time.Time {
		ch := make(chan time.Time, 1)
		ch <- time.Now()
		return ch
	}
	e.ServerProbe = func(context.Context) error { return errors.New("down") }
}

// scriptedUploader fails or accepts each Upload by call number (1-based).
type scriptedUploader struct {
	recordingUploader
	script func(call int) error
	calls  int
}

func (u *scriptedUploader) Upload(ctx context.Context, r io.Reader, opts branchdam.UploadOptions) (*branchdam.UploadResponse, error) {
	u.calls++
	if err := u.script(u.calls); err != nil {
		_, _ = io.Copy(io.Discard, r)
		return nil, err
	}
	return u.recordingUploader.Upload(ctx, r, opts)
}

func writeRetryCard(t *testing.T, dir string) (card, local string) {
	t.Helper()
	card, local = filepath.Join(dir, "card"), filepath.Join(dir, "local")
	writeUploadCardFile(t, card, "a.JPG", "aaa", time.Time{})
	writeUploadCardFile(t, card, "b.JPG", "bbb", time.Time{})
	writeUploadCardFile(t, card, "c.JPG", "ccc", time.Time{})
	return card, local
}

func TestUploadRetryRecoversFromOneTransportError(t *testing.T) {
	dir := t.TempDir()
	card, local := writeRetryCard(t, dir)
	var probes int
	failed := false
	u := &scriptedUploader{script: func(call int) error {
		if call == 2 && !failed {
			failed = true
			return &branchdam.HTTPError{StatusCode: http.StatusServiceUnavailable}
		}
		return nil
	}}
	e := newUploadEngine(u, local)
	e.ServerProbe = func(context.Context) error {
		probes++
		return nil
	}
	res, err := e.IngestCard(WithInPlace(context.Background()), card)
	if err != nil {
		t.Fatal(err)
	}
	if probes < 1 {
		t.Fatal("expected a probe before the retry")
	}
	if u.calls != 4 {
		t.Fatalf("uploads = %d, want 4 (b failed once, then one retry)", u.calls)
	}
	submitted, deferred := 0, 0
	for _, f := range res.Files {
		if f.Err != nil {
			t.Errorf("%s: %v", f.SourcePath, f.Err)
		}
		if f.Deferred {
			deferred++
		} else if f.NodeUUID != "" {
			submitted++
		}
	}
	if submitted != 3 || deferred != 0 {
		t.Fatalf("submitted = %d deferred = %d, want 3 and 0", submitted, deferred)
	}
}

func TestUploadRetryGivesUpAfterBudget(t *testing.T) {
	dir := t.TempDir()
	card, local := writeRetryCard(t, dir)
	uploads, probes := 0, 0
	u := &scriptedUploader{script: func(int) error {
		uploads++
		return &branchdam.HTTPError{StatusCode: http.StatusServiceUnavailable}
	}}
	e := newUploadEngine(u, local)
	e.ServerProbe = func(context.Context) error {
		probes++
		return errors.New("still down")
	}
	res, err := e.IngestCard(WithInPlace(context.Background()), card)
	if err != nil {
		t.Fatal(err)
	}
	if uploads != 1 {
		t.Fatalf("uploads = %d, want 1 (no upload after the latch)", uploads)
	}
	if probes == 0 {
		t.Fatal("expected probes during the wait")
	}
	probesAfter := probes
	uploadsAfter := uploads
	deferred := 0
	for _, f := range res.Files {
		if !f.Deferred || f.HoldReason != HoldUnreachable {
			t.Errorf("%s deferred=%v hold=%q, want held unreachable", f.SourcePath, f.Deferred, f.HoldReason)
		}
		deferred++
	}
	if deferred != 3 {
		t.Fatalf("deferred = %d, want 3", deferred)
	}
	if uploads != uploadsAfter || probes != probesAfter {
		t.Fatal("network calls continued after the latch")
	}
}

func TestUploadRetryCancelDuringWait(t *testing.T) {
	dir := t.TempDir()
	card, local := writeRetryCard(t, dir)
	u := &scriptedUploader{script: func(call int) error {
		if call >= 2 {
			return &branchdam.HTTPError{StatusCode: http.StatusServiceUnavailable}
		}
		return nil
	}}
	e := newUploadEngine(u, local)
	ctx, cancel := WithFileBoundaryCancel(WithInPlace(context.Background()))
	e.After = func(time.Duration) <-chan time.Time {
		cancel()
		return make(chan time.Time)
	}
	start := time.Now()
	res, err := e.IngestCard(ctx, card)
	if time.Since(start) > time.Second {
		t.Fatalf("cancel during the wait took %s", time.Since(start))
	}
	if !errors.Is(err, ErrCanceled) {
		t.Fatalf("err = %v, want ErrCanceled", err)
	}
	if len(res.Files) < 2 {
		t.Fatalf("files = %d, want the file in flight kept", len(res.Files))
	}
	for _, f := range res.Files {
		if filepath.Base(f.SourcePath) == "c.JPG" {
			t.Fatalf("c.JPG was ingested after cancel: %+v", f)
		}
	}
	if u.calls != 2 {
		t.Fatalf("uploads = %d, want 2 (no retry after cancel)", u.calls)
	}
}

func TestUploadRetryPauseDuringWaitDoesNotLatch(t *testing.T) {
	dir := t.TempDir()
	card, local := writeRetryCard(t, dir)
	u := &scriptedUploader{script: func(call int) error {
		if call >= 2 {
			return &branchdam.HTTPError{StatusCode: http.StatusServiceUnavailable}
		}
		return nil
	}}
	e := newUploadEngine(u, local)
	e.UploadPaused = func() bool { return true }
	res, err := e.IngestCard(WithInPlace(context.Background()), card)
	if err != nil {
		t.Fatal(err)
	}
	if u.calls != 2 {
		t.Fatalf("uploads = %d, want 2 (pause ends the wait; later files make no request)", u.calls)
	}
	var sawHeld, sawStop bool
	for _, f := range res.Files {
		switch filepath.Base(f.SourcePath) {
		case "b.JPG":
			if !f.Deferred || f.HoldReason != HoldUnreachable {
				t.Errorf("b.JPG = deferred %v hold %q, want held without latching the pass", f.Deferred, f.HoldReason)
			}
			sawHeld = true
		case "c.JPG":
			if f.Err != nil || !f.Deferred || f.HoldReason != HoldUnreachable {
				t.Errorf("c.JPG = %+v, want held unreachable, not failed", f)
			}
			sawStop = true
		}
	}
	if !sawHeld || !sawStop {
		t.Fatalf("files = %+v", res.Files)
	}
}

func TestUploadRetryCopyPathRetriesSameFile(t *testing.T) {
	dir := t.TempDir()
	card, local := filepath.Join(dir, "card"), filepath.Join(dir, "local")
	writeUploadCardFile(t, card, "a.JPG", "aaa", time.Time{})
	failed := false
	u := &scriptedUploader{script: func(int) error {
		if !failed {
			failed = true
			return &branchdam.HTTPError{StatusCode: http.StatusServiceUnavailable}
		}
		return nil
	}}
	e := newUploadEngine(u, local)
	e.ServerProbe = func(context.Context) error { return nil }
	res, err := e.IngestCard(context.Background(), card)
	if err != nil {
		t.Fatal(err)
	}
	if u.calls != 2 {
		t.Fatalf("uploads = %d, want 2", u.calls)
	}
	fr := res.Files[0]
	if fr.Err != nil || fr.Deferred || fr.NodeUUID == "" {
		t.Fatalf("file = %+v, want uploaded after the retry", fr)
	}
}

func TestUploadRetryBudgetSurvivesSuccessfulProbe(t *testing.T) {
	dir := t.TempDir()
	card, local := filepath.Join(dir, "card"), filepath.Join(dir, "local")
	writeUploadCardFile(t, card, "a.JPG", "aaa", time.Time{})
	uploads := 0
	u := &scriptedUploader{script: func(int) error {
		uploads++
		return &branchdam.HTTPError{StatusCode: http.StatusServiceUnavailable}
	}}
	e := newUploadEngine(u, local)
	e.ServerProbe = func(context.Context) error { return nil }
	res, err := e.IngestCard(WithInPlace(context.Background()), card)
	if err != nil {
		t.Fatal(err)
	}
	if uploads < 2 || uploads > 20 {
		t.Fatalf("uploads = %d, want the budget to bound retries even when the probe succeeds", uploads)
	}
	fr := res.Files[0]
	if fr.Err != nil || !fr.Deferred || fr.HoldReason != HoldUnreachable {
		t.Fatalf("file = %+v, want held after the budget", fr)
	}
}

func TestUploadRetryCancelKeepsSidecarWithMaster(t *testing.T) {
	dir := t.TempDir()
	card, local := filepath.Join(dir, "card"), filepath.Join(dir, "local")
	writeUploadCardFile(t, card, "a.JPG", "aaa", time.Time{})
	writeUploadCardFile(t, card, "a.xmp", "<xmp>", time.Time{})
	writeUploadCardFile(t, card, "b.JPG", "bbb", time.Time{})
	store, _ := openUploadQueue(t)
	u := &scriptedUploader{script: func(int) error {
		return &branchdam.HTTPError{StatusCode: http.StatusServiceUnavailable}
	}}
	e := newUploadEngine(u, local)
	e.Queue = store
	ctx, cancel := WithFileBoundaryCancel(context.Background())
	e.After = func(time.Duration) <-chan time.Time {
		cancel()
		return make(chan time.Time)
	}
	res, err := e.IngestCard(ctx, card)
	if !errors.Is(err, ErrCanceled) {
		t.Fatalf("err = %v, want ErrCanceled", err)
	}
	if u.calls != 1 {
		t.Fatalf("uploads = %d, want 1", u.calls)
	}
	got := map[string]FileResult{}
	for _, f := range res.Files {
		got[filepath.Base(f.SourcePath)] = f
	}
	if _, ok := got["b.JPG"]; ok {
		t.Fatalf("b.JPG ingested after cancel: %+v", got["b.JPG"])
	}
	for _, name := range []string{"a.JPG", "a.xmp"} {
		f, ok := got[name]
		if !ok {
			t.Fatalf("missing %s in %+v", name, res.Files)
		}
		if f.Err != nil || f.UploadQueueID == "" {
			t.Errorf("%s = err %v queue %q deferred %v, want queued with its master", name, f.Err, f.UploadQueueID, f.Deferred)
		}
	}
}
