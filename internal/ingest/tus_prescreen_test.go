package ingest

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/queue"
)

// The check-content pre-screen before a tus upload (tusPreScreen, issue
// #386): a large file the server already holds is not sent at all.

const preScreenRel = "2025/2025-01-01/KNOWN.JPG"

// tusFileHash is the BLAKE3 of the card file ingestTusCard writes for name.
func tusFileHash(name string) string {
	return blake3Bytes([]byte(tusPayload + name))
}

func drainTusOpts(t *testing.T, f *tusFake, store *queue.Store, now time.Time, opts ...DrainOption) DrainStats {
	t.Helper()
	stats, err := Drain(context.Background(), f.client(), store, "agent-1", fixedNow(now), opts...)
	if err != nil {
		t.Fatalf("Drain: %v", err)
	}
	return stats
}

// TestIngestTusPreScreenHit: a large file the server already holds is not
// sent over tus; its verified copy is placed at LocalEditRoot/<relativePath>
// with the server's node.
func TestIngestTusPreScreenHit(t *testing.T) {
	localRoot := filepath.Join(t.TempDir(), "local")
	f := newTusFake(t)
	f.set(func(f *tusFake) { f.known = map[string]string{tusFileHash("IMG_0001.JPG"): preScreenRel} })
	fr := ingestTusCard(t, tusEngine(f, localRoot, 1), "IMG_0001.JPG")[0]
	if fr.Err != nil || fr.NodeUUID != "srv-known" || fr.ArchivePath != preScreenRel {
		t.Fatalf("Err = %v node = %q archive = %q log = %v", fr.Err, fr.NodeUUID, fr.ArchivePath, f.log)
	}
	if f.count("CHECK") != 1 || f.count("CREATE") != 0 || f.count("PATCH") != 0 || f.count("UPLOAD") != 0 {
		t.Fatalf("requests = %v, want one check-content and no upload", f.log)
	}
	want := filepath.Join(localRoot, filepath.FromSlash(preScreenRel))
	if fr.LocalPath != want {
		t.Errorf("LocalPath = %q, want %q", fr.LocalPath, want)
	}
	if b, err := os.ReadFile(want); err != nil || string(b) != tusPayload+"IMG_0001.JPG" {
		t.Errorf("placed copy: %v", err)
	}
	noAgentTemps(t, localRoot)
}

// TestIngestTusPreScreenFallsThrough: not found (a PossibleMatch alone), a
// 500, a hit without relativePath, an unsafe relativePath or a trashed node
// all upload over tus as before.
func TestIngestTusPreScreenFallsThrough(t *testing.T) {
	cases := []struct {
		name  string
		setup func(f *tusFake)
	}{
		{"not found", func(*tusFake) {}},
		{"possible match with a path", func(f *tusFake) { f.maybeRel = preScreenRel }},
		{"500", func(f *tusFake) { f.checkStatus = http.StatusInternalServerError }},
		{"no relativePath", func(f *tusFake) {
			f.known = map[string]string{tusFileHash("IMG_0001.JPG"): preScreenRel}
			f.noRelPath = true
		}},
		{"unsafe relativePath", func(f *tusFake) {
			f.known = map[string]string{tusFileHash("IMG_0001.JPG"): "../escape.JPG"}
		}},
		{"trashed node", func(f *tusFake) {
			f.known = map[string]string{tusFileHash("IMG_0001.JPG"): preScreenRel}
			f.checkState = "TRASHED"
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			localRoot := filepath.Join(t.TempDir(), "local")
			f := newTusFake(t)
			f.set(tc.setup)
			fr := ingestTusCard(t, tusEngine(f, localRoot, 1), "IMG_0001.JPG")[0]
			if fr.Err != nil || fr.NodeUUID != "srv-tus-up1" {
				t.Fatalf("Err = %v node = %q log = %v", fr.Err, fr.NodeUUID, f.log)
			}
			if f.count("CHECK") != 1 || f.count("CREATE") != 1 || f.count("PATCH") != 1 {
				t.Fatalf("requests = %v, want a check-content then a tus upload", f.log)
			}
		})
	}
}

// TestIngestTusPreScreenLatch: after a check-content transport failure the
// rest of the pass skips the pre-screen; the next pass asks again.
func TestIngestTusPreScreenLatch(t *testing.T) {
	localRoot := filepath.Join(t.TempDir(), "local")
	f := newTusFake(t)
	f.set(func(f *tusFake) { f.checkDrop = true })
	e := tusEngine(f, localRoot, 1)
	files := ingestTusCard(t, e, "IMG_0001.JPG", "IMG_0002.JPG")
	for _, fr := range files {
		if fr.Err != nil {
			t.Errorf("%s: %v", fr.SourcePath, fr.Err)
		}
	}
	// The transport may retry the dropped GET itself, so count by hash.
	if f.count("CHECK "+tusFileHash("IMG_0001.JPG")) == 0 || f.count("CHECK "+tusFileHash("IMG_0002.JPG")) != 0 {
		t.Fatalf("requests = %v, want the second file's pre-screen skipped", f.log)
	}
	if f.count("CREATE") != 2 {
		t.Fatalf("requests = %v, want both files over tus", f.log)
	}

	f.resetLog()
	f.set(func(f *tusFake) { f.checkDrop = false })
	ingestTusCard(t, e, "IMG_0003.JPG")
	if f.count("CHECK "+tusFileHash("IMG_0003.JPG")) != 1 {
		t.Errorf("next pass requests = %v, want the pre-screen again", f.log)
	}
}

// TestIngestTusPreScreenSkipped: below the tus threshold, or with
// preflightTimeoutSecs -1, there is no check-content call.
func TestIngestTusPreScreenSkipped(t *testing.T) {
	t.Run("below threshold", func(t *testing.T) {
		f := newTusFake(t)
		f.set(func(f *tusFake) { f.known = map[string]string{tusFileHash("IMG_0001.JPG"): preScreenRel} })
		e := tusEngine(f, filepath.Join(t.TempDir(), "local"), int64(len(tusPayload))+100)
		if fr := ingestTusCard(t, e, "IMG_0001.JPG")[0]; fr.Err != nil {
			t.Fatal(fr.Err)
		}
		if f.count("CHECK") != 0 || f.count("UPLOAD") != 1 {
			t.Fatalf("requests = %v, want one single-request upload and no check-content", f.log)
		}
	})
	t.Run("disabled", func(t *testing.T) {
		f := newTusFake(t)
		f.set(func(f *tusFake) { f.known = map[string]string{tusFileHash("IMG_0001.JPG"): preScreenRel} })
		e := tusEngine(f, filepath.Join(t.TempDir(), "local"), 1)
		e.Ingest.PreflightTimeoutSecs = -1
		if fr := ingestTusCard(t, e, "IMG_0001.JPG")[0]; fr.Err != nil || fr.NodeUUID != "srv-tus-up1" {
			t.Fatalf("Err = %v node = %q", fr.Err, fr.NodeUUID)
		}
		if f.count("CHECK") != 0 || f.count("CREATE") != 1 {
			t.Fatalf("requests = %v, want a tus upload and no check-content", f.log)
		}
	})
}

// TestDrainTusPreScreenHit: a queued large upload the server already holds
// is finished without a tus request: the row is DONE with the server's node
// and the copy moved to LocalEditRoot/<relativePath>.
func TestDrainTusPreScreenHit(t *testing.T) {
	localRoot := filepath.Join(t.TempDir(), "local")
	store, _ := openUploadQueue(t)
	node, local := queuedTusRow(t, store, localRoot)
	f := newTusFake(t)
	f.set(func(f *tusFake) { f.known = map[string]string{blake3Bytes([]byte(tusPayload)): preScreenRel} })
	stats := drainTus(t, f, store, time.Now(), 1)
	if f.count("CHECK") != 1 || f.count("CREATE") != 0 || f.count("PATCH") != 0 || f.count("UPLOAD") != 0 {
		t.Fatalf("requests = %v, want one check-content and no upload", f.log)
	}
	want := filepath.Join(localRoot, filepath.FromSlash(preScreenRel))
	r := rowByNode(t, store, node)
	if stats.UploadsDone != 1 || r.UploadStatus != queue.StatusDone || r.ServerNodeUUID != "srv-known" ||
		r.ServerRelativePath != preScreenRel || r.LocalPath != want {
		t.Fatalf("row = %+v stats = %+v", r, stats)
	}
	if _, err := os.Stat(want); err != nil {
		t.Errorf("moved copy: %v", err)
	}
	if _, err := os.Stat(local); !os.IsNotExist(err) {
		t.Errorf("the queued copy should have moved: %v", err)
	}
}

// TestDrainTusPreScreenRewrittenCopy: a queued copy rewritten with the same
// size and mtime since it was queued slips past the stat tripwire; a
// pre-screen hit on the recorded hash must not finish the row from it. The
// copy is re-hashed, the hit is refused, and the row fails without a tus
// upload (its bytes can never verify); the rewritten copy never reaches the
// server's relativePath.
func TestDrainTusPreScreenRewrittenCopy(t *testing.T) {
	localRoot := filepath.Join(t.TempDir(), "local")
	store, _ := openUploadQueue(t)
	node, local := queuedTusRow(t, store, localRoot)
	info, err := os.Stat(local)
	if err != nil {
		t.Fatal(err)
	}
	rewritten := []byte(tusPayload)
	rewritten[0] ^= 0xff
	if err := os.WriteFile(local, rewritten, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(local, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	f := newTusFake(t)
	f.set(func(f *tusFake) { f.known = map[string]string{blake3Bytes([]byte(tusPayload)): preScreenRel} })
	stats := drainTus(t, f, store, time.Now(), 1)
	if f.count("CHECK") < 1 || f.count("CREATE") != 0 || f.count("PATCH") != 0 {
		t.Fatalf("requests = %v, want the hit refused and no tus upload", f.log)
	}
	r := rowByNode(t, store, node)
	if stats.UploadsDone != 0 || stats.UploadsFailed != 1 || r.UploadStatus != queue.StatusFailed || r.ServerNodeUUID == "srv-known" {
		t.Fatalf("row = %+v stats = %+v, want the row failed, not finished from the pre-screen", r, stats)
	}
	if _, err := os.Stat(filepath.Join(localRoot, filepath.FromSlash(preScreenRel))); !os.IsNotExist(err) {
		t.Errorf("the rewritten copy must not be placed at the server's path: %v", err)
	}
}

// TestDrainTusPreScreenFallsThrough: not found, a 500, or a hit without
// relativePath uploads the queued row over tus as before.
func TestDrainTusPreScreenFallsThrough(t *testing.T) {
	hash := blake3Bytes([]byte(tusPayload))
	cases := []struct {
		name  string
		setup func(f *tusFake)
	}{
		{"not found", func(*tusFake) {}},
		{"possible match with a path", func(f *tusFake) { f.maybeRel = preScreenRel }},
		{"500", func(f *tusFake) { f.checkStatus = http.StatusInternalServerError }},
		{"no relativePath", func(f *tusFake) {
			f.known = map[string]string{hash: preScreenRel}
			f.noRelPath = true
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			localRoot := filepath.Join(t.TempDir(), "local")
			store, _ := openUploadQueue(t)
			node, _ := queuedTusRow(t, store, localRoot)
			f := newTusFake(t)
			f.set(tc.setup)
			stats := drainTus(t, f, store, time.Now(), 1)
			if f.count("CHECK") != 1 || f.count("CREATE") != 1 || f.count("PATCH") != 1 {
				t.Fatalf("requests = %v, want a check-content then a tus upload", f.log)
			}
			if r := rowByNode(t, store, node); stats.UploadsDone != 1 || r.UploadStatus != queue.StatusDone || r.ServerNodeUUID != "srv-tus-up1" {
				t.Fatalf("row = %+v stats = %+v", r, stats)
			}
		})
	}
}

// TestDrainTusPreScreenLatch: after a check-content transport failure the
// rest of the Drain pass skips the pre-screen; both rows still upload.
func TestDrainTusPreScreenLatch(t *testing.T) {
	localRoot := filepath.Join(t.TempDir(), "local")
	store, _ := openUploadQueue(t)
	node1, _ := queuedTusRow(t, store, localRoot)
	// A second row with other bytes (and so another hash).
	card := filepath.Join(t.TempDir(), "card")
	writeUploadCardFile(t, card, "IMG_0002.JPG", tusPayload+"2", time.Time{})
	node2 := ingestOne(t, meteredQueueEngine(t, localRoot, store), card)[0].UploadQueueID
	f := newTusFake(t)
	f.set(func(f *tusFake) { f.checkDrop = true })
	stats := drainTus(t, f, store, time.Now(), 1)
	h1, h2 := blake3Bytes([]byte(tusPayload)), blake3Bytes([]byte(tusPayload+"2"))
	// The transport may retry the dropped GET itself, so count by hash:
	// only the first row's hash may appear.
	if (f.count("CHECK "+h1) == 0) == (f.count("CHECK "+h2) == 0) {
		t.Fatalf("requests = %v, want exactly one row pre-screened", f.log)
	}
	if f.count("CREATE") != 2 || stats.UploadsDone != 2 {
		t.Fatalf("requests = %v stats = %+v, want both rows over tus", f.log, stats)
	}
	for _, n := range []string{node1, node2} {
		if r := rowByNode(t, store, n); r.UploadStatus != queue.StatusDone {
			t.Fatalf("row = %+v", r)
		}
	}
}

// TestDrainTusPreScreenSkipped: a row with a saved resume URL resumes
// without asking check-content first; below the threshold or with the
// pre-flight disabled (WithPreflightTimeoutSecs(-1)) there is no
// check-content call.
func TestDrainTusPreScreenSkipped(t *testing.T) {
	hash := blake3Bytes([]byte(tusPayload))
	t.Run("saved resume URL", func(t *testing.T) {
		localRoot := filepath.Join(t.TempDir(), "local")
		store, _ := openUploadQueue(t)
		node, _ := queuedTusRow(t, store, localRoot)
		f := newTusFake(t)
		f.set(func(f *tusFake) { f.cuts = []int64{tusCut} })
		now := time.Now()
		drainTus(t, f, store, now, 1) // leaves a saved URL with a partial
		if r := rowByNode(t, store, node); r.UploadResumeURL == "" {
			t.Fatalf("row = %+v, want a saved URL", r)
		}

		f.resetLog()
		f.set(func(f *tusFake) { f.known = map[string]string{hash: preScreenRel} })
		drainTus(t, f, store, now.Add(time.Hour), 1)
		if f.count("CHECK") != 0 || f.count("HEAD up1") != 1 || f.count("CREATE") != 0 {
			t.Fatalf("requests = %v, want a resume with no check-content", f.log)
		}
		if r := rowByNode(t, store, node); r.UploadStatus != queue.StatusDone || r.ServerNodeUUID != "srv-tus-up1" {
			t.Fatalf("row = %+v", r)
		}
	})
	t.Run("below threshold", func(t *testing.T) {
		localRoot := filepath.Join(t.TempDir(), "local")
		store, _ := openUploadQueue(t)
		queuedTusRow(t, store, localRoot)
		f := newTusFake(t)
		f.set(func(f *tusFake) { f.known = map[string]string{hash: preScreenRel} })
		drainTus(t, f, store, time.Now(), int64(len(tusPayload))+100)
		if f.count("CHECK") != 0 || f.count("UPLOAD") != 1 {
			t.Fatalf("requests = %v, want one single-request upload and no check-content", f.log)
		}
	})
	t.Run("disabled", func(t *testing.T) {
		localRoot := filepath.Join(t.TempDir(), "local")
		store, _ := openUploadQueue(t)
		queuedTusRow(t, store, localRoot)
		f := newTusFake(t)
		f.set(func(f *tusFake) { f.known = map[string]string{hash: preScreenRel} })
		drainTusOpts(t, f, store, time.Now(), WithResumableUploadMinBytes(1), WithPreflightTimeoutSecs(-1))
		if f.count("CHECK") != 0 || f.count("CREATE") != 1 {
			t.Fatalf("requests = %v, want a tus upload and no check-content", f.log)
		}
	})
}
