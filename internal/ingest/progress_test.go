package ingest

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// TestEngineProgressReportsCopyingAndVerifyingPhases confirms
// Engine.Progress -- wired via IngestCard's real ingestFile path, not a
// direct DualWrite/Verify call -- receives both phases in order, each
// reaching the file's full size, and that nil Progress (every other test
// in this package) changes nothing about the result.
func TestEngineProgressReportsCopyingAndVerifyingPhases(t *testing.T) {
	dir := t.TempDir()
	cardRoot := filepath.Join(dir, "card")
	if err := os.MkdirAll(cardRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	content := make([]byte, 64*1024)
	if err := os.WriteFile(filepath.Join(cardRoot, "IMG_0001.jpg"), content, 0o644); err != nil {
		t.Fatal(err)
	}

	client := &fakeClient{}
	e := newTestEngine(t, client, filepath.Join(dir, "archive"), filepath.Join(dir, "local"))

	var events []ProgressEvent
	e.Progress = func(ev ProgressEvent) { events = append(events, ev) }

	res, err := e.IngestCard(context.Background(), cardRoot)
	if err != nil {
		t.Fatalf("IngestCard: %v", err)
	}
	if res.Files[0].Err != nil {
		t.Fatalf("file error: %v", res.Files[0].Err)
	}

	if len(events) == 0 {
		t.Fatal("expected at least one progress event")
	}

	var sawCopying, sawVerifying bool
	for _, ev := range events {
		if ev.TotalBytes != int64(len(content)) {
			t.Errorf("event %+v: TotalBytes = %d, want %d", ev, ev.TotalBytes, len(content))
		}
		switch ev.Phase {
		case ProgressPhaseCopying:
			sawCopying = true
		case ProgressPhaseVerifying:
			sawVerifying = true
		default:
			t.Errorf("unexpected phase %q", ev.Phase)
		}
	}
	if !sawCopying {
		t.Error("expected at least one copying-phase event")
	}
	if !sawVerifying {
		t.Error("expected at least one verifying-phase event (both archive and local copies get verified)")
	}
	if first := events[0]; first.Phase != ProgressPhaseCopying {
		t.Errorf("first event's phase = %q, want copying (DualWrite runs before either Verify)", first.Phase)
	}
}

// TestDualWriteReportsProgress confirms WithProgress's cumulative byte
// count reaches exactly the source size and never decreases -- the
// contract a live "N of M bytes" readout depends on.
func TestDualWriteReportsProgress(t *testing.T) {
	dir := t.TempDir()
	src := writeSourceFile(t, dir, 3*1024*1024)
	archivePath := filepath.Join(dir, "archive", "photo.bin")
	localPath := filepath.Join(dir, "local", "photo.bin")

	var samples []int64
	_, err := DualWrite(src, archivePath, localPath, WithProgress(func(n int64) {
		samples = append(samples, n)
	}))
	if err != nil {
		t.Fatalf("DualWrite: %v", err)
	}
	assertMonotonicProgress(t, samples, 3*1024*1024)
}

func TestWriteLocalReportsProgress(t *testing.T) {
	dir := t.TempDir()
	src := writeSourceFile(t, dir, 2*1024*1024)
	localPath := filepath.Join(dir, "local", "photo.bin")

	var samples []int64
	_, err := WriteLocal(src, localPath, WithProgress(func(n int64) {
		samples = append(samples, n)
	}))
	if err != nil {
		t.Fatalf("WriteLocal: %v", err)
	}
	assertMonotonicProgress(t, samples, 2*1024*1024)
}

func TestVerifyReportsProgress(t *testing.T) {
	dir := t.TempDir()
	src := writeSourceFile(t, dir, 2*1024*1024)
	localPath := filepath.Join(dir, "local", "photo.bin")

	writeRes, err := WriteLocal(src, localPath)
	if err != nil {
		t.Fatal(err)
	}

	var samples []int64
	vr, err := Verify(localPath, writeRes.FullHash, WithProgress(func(n int64) {
		samples = append(samples, n)
	}))
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if !vr.Verified {
		t.Fatal("expected Verify to succeed")
	}
	assertMonotonicProgress(t, samples, 2*1024*1024)
}

func TestCopyToArchiveReportsProgress(t *testing.T) {
	dir := t.TempDir()
	src := writeSourceFile(t, dir, 2*1024*1024)
	localPath := filepath.Join(dir, "local", "photo.bin")
	archivePath := filepath.Join(dir, "archive", "photo.bin")

	writeRes, err := WriteLocal(src, localPath)
	if err != nil {
		t.Fatal(err)
	}

	// opts must apply only to CopyToArchive's own copy loop, never to its
	// two internal Verify calls (its own idempotency safety net) -- a
	// Hermes review finding on this PR: those verify-phase re-reads must
	// never be mislabeled as "copying" by a caller like Drain that wraps
	// this callback in a ProgressPhaseCopying event. With that fixed, this
	// is a single monotonic pass exactly like DualWrite/WriteLocal/Verify.
	var samples []int64
	err = CopyToArchive(localPath, archivePath, writeRes.FullHash, WithProgress(func(n int64) {
		samples = append(samples, n)
	}))
	if err != nil {
		t.Fatalf("CopyToArchive: %v", err)
	}
	assertMonotonicProgress(t, samples, 2*1024*1024)
}

// TestCopyToArchiveAlreadyVerifiedReportsNoProgress locks in the fix
// above from the other direction: when archivePath already exists and
// verifies (the idempotent-resume fast path), CopyToArchive's own internal
// Verify call must not emit any progress at all -- opts is scoped to the
// copy loop, which this path never reaches.
func TestCopyToArchiveAlreadyVerifiedReportsNoProgress(t *testing.T) {
	dir := t.TempDir()
	src := writeSourceFile(t, dir, 64*1024)
	localPath := filepath.Join(dir, "local", "photo.bin")
	archivePath := filepath.Join(dir, "archive", "photo.bin")

	writeRes, err := WriteLocal(src, localPath)
	if err != nil {
		t.Fatal(err)
	}
	// Pre-populate archivePath with matching content, simulating a
	// previous successful copy.
	if err := CopyToArchive(localPath, archivePath, writeRes.FullHash); err != nil {
		t.Fatal(err)
	}

	var samples []int64
	if err := CopyToArchive(localPath, archivePath, writeRes.FullHash, WithProgress(func(n int64) {
		samples = append(samples, n)
	})); err != nil {
		t.Fatalf("CopyToArchive (already verified): %v", err)
	}
	if len(samples) != 0 {
		t.Errorf("expected no progress samples on the already-verified fast path, got %v", samples)
	}
}

// TestDrainReportsProgressDuringArchiveCopy confirms WithDrainProgress
// reaches a real callback during Drain's phase 2 archive copy -- the
// plumbing PR6's tray timer will actually consume.
func TestDrainReportsProgressDuringArchiveCopy(t *testing.T) {
	dir := t.TempDir()
	store := openStoreT(t)
	content := make([]byte, 1024*1024)
	seedMediaRow(t, store, dir, "uuid-progress", content)
	archivePath := filepath.Join(dir, "archive", "uuid-progress.bin")

	var events []ProgressEvent
	client := &fakeDrainClient{}
	_, err := Drain(context.Background(), client, store, "agent-1", fixedNow(time.Unix(1_800_000_000, 0)),
		WithDrainProgress(func(ev ProgressEvent) {
			events = append(events, ev)
		}))
	if err != nil {
		t.Fatal(err)
	}

	if len(events) == 0 {
		t.Fatal("expected at least one progress event during Drain's archive copy")
	}
	for _, ev := range events {
		if ev.Path != archivePath {
			t.Errorf("event.Path = %q, want %q", ev.Path, archivePath)
		}
		if ev.Phase != ProgressPhaseCopying {
			t.Errorf("event.Phase = %q, want %q", ev.Phase, ProgressPhaseCopying)
		}
		if ev.TotalBytes != int64(len(content)) {
			t.Errorf("event.TotalBytes = %d, want %d", ev.TotalBytes, len(content))
		}
	}
	if last := events[len(events)-1].BytesDone; last != int64(len(content)) {
		t.Errorf("final event.BytesDone = %d, want %d", last, len(content))
	}
}

// assertMonotonicProgress is the shared shape for the single-pass cases
// (DualWrite, WriteLocal, Verify): each is exactly one copy loop over the
// file, so progress must be strictly increasing and its last sample must
// equal the file's full size.
func assertMonotonicProgress(t *testing.T, samples []int64, wantFinal int64) {
	t.Helper()
	if len(samples) == 0 {
		t.Fatal("expected at least one progress sample")
	}
	prev := int64(0)
	for i, s := range samples {
		if s <= prev {
			t.Errorf("sample %d (%d) did not increase over previous (%d)", i, s, prev)
		}
		prev = s
	}
	if got := samples[len(samples)-1]; got != wantFinal {
		t.Errorf("final sample = %d, want %d", got, wantFinal)
	}
}

func TestRunProgressModesAndFilters(t *testing.T) {
	modes := []struct {
		name         string
		uploadStream bool
		offline      bool
	}{
		{name: "copy-to-archive"},
		{name: "upload", uploadStream: true},
		{name: "offline", offline: true},
	}

	for _, tc := range modes {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			card := filepath.Join(dir, "card")
			archiveRoot := filepath.Join(dir, "archive")
			localRoot := filepath.Join(dir, "local")

			img1 := []byte("image-one-payload-bytes-0123456789")
			img2 := []byte("image-two-payload-bytes-abcdef")
			xmp1 := []byte("<xmp>sidecar</xmp>")
			writeProgressTestFile(t, filepath.Join(card, "DCIM", "IMG_0001.JPG"), img1)
			writeProgressTestFile(t, filepath.Join(card, "DCIM", "IMG_0001.JPG.xmp"), xmp1)
			writeProgressTestFile(t, filepath.Join(card, "DCIM", "IMG_0002.JPG"), img2)
			writeProgressTestFile(t, filepath.Join(card, "DCIM", ".DS_Store"), []byte("os-junk"))
			writeProgressTestFile(t, filepath.Join(card, ".Trashes", "deleted.jpg"), []byte("trashed-bytes"))
			writeProgressTestFile(t, filepath.Join(card, "DCIM", "notes.txt"), []byte("filtered-out"))

			wantFiles := 3
			wantBytes := int64(len(img1) + len(xmp1) + len(img2))

			var e *Engine
			if tc.uploadStream {
				client := &fakeUploaderClient{}
				e = newTestEngine(t, client, archiveRoot, localRoot)
				e.Uploader = client
				e.Ingest.UploadStream = new(true)
			} else {
				client := &fakeClient{}
				e = newTestEngine(t, client, archiveRoot, localRoot)
				e.Ingest.UploadStream = new(false)
			}
			e.Ingest.AllowedExtensions = []string{"jpg", "xmp"}
			if tc.offline {
				e.Queue = openStoreT(t)
				e.Tier0ContainerRoot = "/tier0"
				var seq int
				e.NewNodeUUID = func() (string, error) {
					seq++
					return fmt.Sprintf("0000000-fake-uuid-%d", seq), nil
				}
			}

			var mu sync.Mutex
			var events []RunProgress
			e.RunProgress = func(rp RunProgress) {
				mu.Lock()
				events = append(events, rp)
				mu.Unlock()
			}

			if tc.offline {
				if _, err := e.IngestCardOffline(context.Background(), card); err != nil {
					t.Fatalf("IngestCardOffline: %v", err)
				}
			} else {
				if _, err := e.IngestCard(context.Background(), card); err != nil {
					t.Fatalf("IngestCard: %v", err)
				}
			}

			if len(events) == 0 {
				t.Fatal("expected RunProgress events")
			}
			assertRunProgressInvariants(t, events, wantFiles, wantBytes)
			last := events[len(events)-1]
			if last.BytesWorked != wantBytes {
				t.Errorf("final BytesWorked = %d, want %d", last.BytesWorked, wantBytes)
			}
			if tc.offline && (last.FilesQueued != 2 || last.FilesFailed != 0) {
				t.Errorf("final offline FilesQueued/FilesFailed = (%d, %d), want (2, 0)", last.FilesQueued, last.FilesFailed)
			}
			if !tc.offline && (last.FilesQueued != 0 || last.FilesFailed != 0) {
				t.Errorf("final online FilesQueued/FilesFailed = (%d, %d), want (0, 0)", last.FilesQueued, last.FilesFailed)
			}
		})
	}
}

func TestRunProgressSingleMultiPassFileCountsBytesOnce(t *testing.T) {
	for _, upload := range []bool{false, true} {
		name := "copy-to-archive"
		if upload {
			name = "upload"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			card := filepath.Join(dir, "card")
			data := make([]byte, 256*1024)
			writeProgressTestFile(t, filepath.Join(card, "DCIM", "CLIP_0001.MOV"), data)

			client := &fakeUploaderClient{}
			e := newTestEngine(t, client, filepath.Join(dir, "archive"), filepath.Join(dir, "local"))
			e.Uploader = client
			e.Ingest.UploadStream = new(upload)

			var events []RunProgress
			e.RunProgress = func(rp RunProgress) {
				events = append(events, rp)
			}
			if _, err := e.IngestCard(context.Background(), card); err != nil {
				t.Fatalf("IngestCard: %v", err)
			}
			assertRunProgressInvariants(t, events, 1, int64(len(data)))
		})
	}
}

func TestRunProgressOfflineRerunBytesWorkedZero(t *testing.T) {
	dir := t.TempDir()
	card := filepath.Join(dir, "card")
	data := []byte("offline-rerun-payload")
	writeProgressTestFile(t, filepath.Join(card, "DCIM", "IMG_0001.JPG"), data)

	store := openStoreT(t)
	e := newTestEngine(t, &fakeClient{}, filepath.Join(dir, "archive"), filepath.Join(dir, "local"))
	e.Queue = store
	e.Tier0ContainerRoot = "/tier0"

	if _, err := e.IngestCardOffline(context.Background(), card); err != nil {
		t.Fatalf("first IngestCardOffline: %v", err)
	}

	var events []RunProgress
	e.RunProgress = func(rp RunProgress) {
		events = append(events, rp)
	}
	if _, err := e.IngestCardOffline(context.Background(), card); err != nil {
		t.Fatalf("second IngestCardOffline: %v", err)
	}
	assertRunProgressInvariants(t, events, 1, int64(len(data)))
	last := events[len(events)-1]
	if last.BytesWorked != 0 {
		t.Errorf("second offline run BytesWorked = %d, want 0", last.BytesWorked)
	}
	if last.FilesQueued != 0 {
		t.Errorf("second offline run FilesQueued = %d, want 0 (resumed files must not count as queued)", last.FilesQueued)
	}
}

func TestRunProgressCancelAtFileBoundaryAndPreWalk(t *testing.T) {
	t.Run("stop after first file", func(t *testing.T) {
		dir := t.TempDir()
		card := filepath.Join(dir, "card")
		writeProgressTestFile(t, filepath.Join(card, "DCIM", "IMG_0001.JPG"), []byte("file-1"))
		writeProgressTestFile(t, filepath.Join(card, "DCIM", "IMG_0002.JPG"), []byte("file-2"))

		ctx, stop := WithFileBoundaryCancel(context.Background())
		defer stop()

		e := newTestEngine(t, &fakeClient{}, filepath.Join(dir, "archive"), filepath.Join(dir, "local"))
		var events []RunProgress
		e.RunProgress = func(rp RunProgress) {
			events = append(events, rp)
			if rp.FilesDone == 1 {
				stop()
			}
		}

		_, err := e.IngestCard(ctx, card)
		if err == nil {
			t.Fatal("expected ErrCanceled")
		}
		if len(events) == 0 {
			t.Fatal("expected RunProgress events")
		}
		last := events[len(events)-1]
		if last.FilesDone >= last.FilesTotal {
			t.Errorf("expected FilesDone < FilesTotal on stop, got %d/%d", last.FilesDone, last.FilesTotal)
		}
	})

	t.Run("stop before pre-walk copies nothing", func(t *testing.T) {
		dir := t.TempDir()
		card := filepath.Join(dir, "card")
		writeProgressTestFile(t, filepath.Join(card, "DCIM", "IMG_0001.JPG"), []byte("file-1"))

		ctx, stop := WithFileBoundaryCancel(context.Background())
		stop()

		e := newTestEngine(t, &fakeClient{}, filepath.Join(dir, "archive"), filepath.Join(dir, "local"))
		var events []RunProgress
		e.RunProgress = func(rp RunProgress) {
			events = append(events, rp)
		}

		res, err := e.IngestCard(ctx, card)
		if err == nil {
			t.Fatal("expected ErrCanceled")
		}
		if len(res.Files) != 0 {
			t.Errorf("expected no files copied on pre-walk stop, got %d", len(res.Files))
		}
		if len(events) != 0 {
			t.Errorf("expected no RunProgress events on pre-walk stop, got %d", len(events))
		}
	})
}

func TestRunProgressEdgeCasesAndConcurrency(t *testing.T) {
	// Empty card and zero-byte file: no panic, no division by zero.
	dir := t.TempDir()
	emptyCard := filepath.Join(dir, "empty")
	if err := os.MkdirAll(emptyCard, 0o755); err != nil {
		t.Fatal(err)
	}
	e := newTestEngine(t, &fakeClient{}, filepath.Join(dir, "archive"), filepath.Join(dir, "local"))
	var emptyEvents []RunProgress
	e.RunProgress = func(rp RunProgress) { emptyEvents = append(emptyEvents, rp) }
	if _, err := e.IngestCard(context.Background(), emptyCard); err != nil {
		t.Fatalf("empty card: %v", err)
	}
	assertRunProgressInvariants(t, emptyEvents, 0, 0)

	zeroCard := filepath.Join(dir, "zero")
	writeProgressTestFile(t, filepath.Join(zeroCard, "DCIM", "EMPTY.JPG"), nil)
	var zeroEvents []RunProgress
	e.RunProgress = func(rp RunProgress) { zeroEvents = append(zeroEvents, rp) }
	if _, err := e.IngestCard(context.Background(), zeroCard); err != nil {
		t.Fatalf("zero-byte card: %v", err)
	}
	assertRunProgressInvariants(t, zeroEvents, 1, 0)

	// File growing between pre-walk and walk: BytesDone clamped to BytesTotal,
	// concurrent onPassBytes calls are race-free.
	var mu sync.Mutex
	var events []RunProgress
	rt := newRunTracker(func(rp RunProgress) {
		mu.Lock()
		events = append(events, rp)
		mu.Unlock()
	}, time.Now(), cardCounts{
		files: 1,
		bytes: 100,
		sizes: map[string]int64{"/card/a.jpg": 100},
	})
	rt.emitInitial()
	rt.startFile("/card/a.jpg", 3)
	tokA := rt.currentToken()
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(pass int) {
			defer wg.Done()
			rt.onPassBytes(tokA, pass%3, 500) // larger than counted 100 bytes
		}(i)
	}
	wg.Wait()
	rt.finishFile(false, false)
	assertRunProgressInvariants(t, events, 1, 100)

	// A straggler sample from file A arriving after finishFile (and after file B's
	// startFile) must not credit BytesWorked to file B.
	var stragglerEvents []RunProgress
	rt2 := newRunTracker(func(rp RunProgress) {
		stragglerEvents = append(stragglerEvents, rp)
	}, time.Now(), cardCounts{
		files: 2,
		bytes: 300,
		sizes: map[string]int64{"/card/a.jpg": 100, "/card/b.jpg": 200},
	})
	rt2.startFile("/card/a.jpg", 3)
	tok1 := rt2.currentToken()
	rt2.onPassBytes(tok1, 0, 100)
	rt2.finishFile(false, false)
	// Between files: straggler is ignored.
	rt2.onPassBytes(tok1, 2, 100)
	// Next file starts, completes without reading bytes (e.g. skipped/deferred):
	// straggler from tok1 must not mark file B as worked.
	rt2.startFile("/card/b.jpg", 3)
	rt2.onPassBytes(tok1, 2, 100)
	rt2.finishFile(false, false)
	last := stragglerEvents[len(stragglerEvents)-1]
	if last.BytesWorked != 100 || last.BytesDone != 300 {
		t.Fatalf("straggler sample leaked into next file: got BytesDone=%d BytesWorked=%d, want (300, 100)", last.BytesDone, last.BytesWorked)
	}
}

func TestRunProgressTracksFailedAndQueued(t *testing.T) {
	var events []RunProgress
	rt := newRunTracker(func(rp RunProgress) {
		events = append(events, rp)
	}, time.Now(), cardCounts{
		files: 3,
		bytes: 300,
		sizes: map[string]int64{"/card/a.jpg": 100, "/card/b.jpg": 100, "/card/c.jpg": 100},
	})
	rt.startFile("/card/a.jpg", 2)
	rt.finishFile(true, false)
	rt.startFile("/card/b.jpg", 2)
	rt.finishFile(false, true)
	rt.startFile("/card/c.jpg", 2)
	rt.finishFile(false, false)
	// Extra file beyond filesTotal (e.g. added between countCard and walk):
	// filesFailed/filesQueued stay bounded by filesTotal.
	rt.startFile("/card/d.jpg", 2)
	rt.finishFile(true, false)

	last := events[len(events)-1]
	if last.FilesDone != 3 || last.FilesTotal != 3 || last.FilesFailed != 1 || last.FilesQueued != 1 {
		t.Fatalf("got %+v, want FilesDone=3 FilesTotal=3 FilesFailed=1 FilesQueued=1", last)
	}

	// Production call sites: upload failure reports FilesFailed; offline failure
	// (empty Tier0ContainerRoot) reports FilesFailed.
	t.Run("upload failure", func(t *testing.T) {
		dir := t.TempDir()
		card := filepath.Join(dir, "card")
		writeProgressTestFile(t, filepath.Join(card, "DCIM", "IMG_0001.JPG"), []byte("upload-fail"))

		client := &fakeUploaderClient{uploadErr: os.ErrPermission}
		e := newTestEngine(t, client, filepath.Join(dir, "archive"), filepath.Join(dir, "local"))
		e.Uploader = client
		e.Ingest.UploadStream = new(true)
		var evs []RunProgress
		e.RunProgress = func(rp RunProgress) { evs = append(evs, rp) }

		_, _ = e.IngestCard(context.Background(), card)
		assertRunProgressInvariants(t, evs, 1, int64(len("upload-fail")))
		got := evs[len(evs)-1]
		if got.FilesFailed != 1 || got.FilesQueued != 0 {
			t.Fatalf("got FilesFailed=%d FilesQueued=%d, want (1, 0)", got.FilesFailed, got.FilesQueued)
		}
	})

	t.Run("offline failure", func(t *testing.T) {
		dir := t.TempDir()
		card := filepath.Join(dir, "card")
		writeProgressTestFile(t, filepath.Join(card, "DCIM", "IMG_0001.JPG"), []byte("offline-fail"))

		e := newTestEngine(t, &fakeClient{}, filepath.Join(dir, "archive"), filepath.Join(dir, "local"))
		e.Queue = openStoreT(t)
		e.Tier0ContainerRoot = "" // forces per-file OfflineOutcomeFailed
		var evs []RunProgress
		e.RunProgress = func(rp RunProgress) { evs = append(evs, rp) }

		_, _ = e.IngestCardOffline(context.Background(), card)
		assertRunProgressInvariants(t, evs, 1, int64(len("offline-fail")))
		got := evs[len(evs)-1]
		if got.FilesFailed != 1 || got.FilesQueued != 0 {
			t.Fatalf("got FilesFailed=%d FilesQueued=%d, want (1, 0)", got.FilesFailed, got.FilesQueued)
		}
	})
}

func assertRunProgressInvariants(t *testing.T, events []RunProgress, wantFiles int, wantBytes int64) {
	t.Helper()
	if len(events) == 0 {
		t.Fatal("expected at least one RunProgress event")
	}
	var prevFiles, prevFailed, prevQueued int
	var prevBytes, prevWorked int64
	for i, ev := range events {
		if ev.FilesTotal != wantFiles || ev.BytesTotal != wantBytes {
			t.Fatalf("event %d totals = (%d, %d), want (%d, %d)", i, ev.FilesTotal, ev.BytesTotal, wantFiles, wantBytes)
		}
		if ev.FilesDone < prevFiles || ev.FilesFailed < prevFailed || ev.FilesQueued < prevQueued || ev.BytesDone < prevBytes || ev.BytesWorked < prevWorked {
			t.Fatalf("event %d went backwards: %+v < prev (%d, %d, %d, %d, %d)", i, ev, prevFiles, prevFailed, prevQueued, prevBytes, prevWorked)
		}
		if ev.FilesDone > ev.FilesTotal || ev.FilesFailed+ev.FilesQueued > ev.FilesDone || ev.BytesDone > ev.BytesTotal || ev.BytesWorked > ev.BytesTotal {
			t.Fatalf("event %d exceeded totals: %+v", i, ev)
		}
		prevFiles, prevFailed, prevQueued, prevBytes, prevWorked = ev.FilesDone, ev.FilesFailed, ev.FilesQueued, ev.BytesDone, ev.BytesWorked
	}
	last := events[len(events)-1]
	if last.FilesDone != wantFiles || last.BytesDone != wantBytes {
		t.Errorf("final RunProgress = (%d/%d files, %d/%d bytes), want (%d/%d files, %d/%d bytes)",
			last.FilesDone, last.FilesTotal, last.BytesDone, last.BytesTotal, wantFiles, wantFiles, wantBytes, wantBytes)
	}
}

func writeProgressTestFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}
