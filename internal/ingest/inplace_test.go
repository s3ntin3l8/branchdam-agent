package ingest

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
)

// holdingUploader is a recordingUploader that also answers check-content:
// a hash in known is "already on the server".
type holdingUploader struct {
	*recordingUploader
	known   map[string]bool
	checked []string
}

func (h *holdingUploader) CheckContent(_ context.Context, q branchdam.ContentCheckQuery) (branchdam.ContentCheckResult, error) {
	h.checked = append(h.checked, q.FullHash)
	if h.known[q.FullHash] {
		return branchdam.ContentCheckResult{Found: true, NodeUUID: "existing-node", LifecycleState: "ACTIVE", RelativePath: "2026/held.JPG"}, nil
	}
	return branchdam.ContentCheckResult{}, nil
}

type fileState struct {
	content string
	mtime   time.Time
}

func snapshotTree(t *testing.T, root string) map[string]fileState {
	t.Helper()
	out := map[string]fileState{}
	_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		b, _ := os.ReadFile(p)
		info, _ := d.Info()
		out[p] = fileState{string(b), info.ModTime()}
		return nil
	})
	return out
}

func assertTreeUnchanged(t *testing.T, before, after map[string]fileState) {
	t.Helper()
	if len(before) != len(after) {
		t.Fatalf("tree changed: %d files before, %d after", len(before), len(after))
	}
	for p, b := range before {
		a, ok := after[p]
		if !ok || a.content != b.content || !a.mtime.Equal(b.mtime) {
			t.Errorf("%s changed: %+v -> %+v (present=%v)", p, b, a, ok)
		}
	}
}

func entriesUnder(t *testing.T, root string) []string {
	t.Helper()
	var out []string
	_ = filepath.WalkDir(root, func(p string, _ os.DirEntry, _ error) error {
		if p != root {
			out = append(out, p)
		}
		return nil
	})
	return out
}

func TestInPlaceUploadsSourcesWithoutLocalCopy(t *testing.T) {
	dir := t.TempDir()
	card, localRoot := filepath.Join(dir, "shoot"), filepath.Join(dir, "local")
	if err := os.MkdirAll(localRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	mt := time.Date(2025, 5, 4, 12, 0, 0, 0, time.UTC)
	contents := map[string]string{"IMG_0001.JPG": "first", "IMG_0002.JPG": "second bytes", "IMG_0003.JPG": "third"}
	for n, c := range contents {
		writeUploadCardFile(t, card, n, c, mt)
	}
	before := snapshotTree(t, card)

	u := &recordingUploader{}
	res, err := newUploadEngine(u, localRoot).IngestCard(WithInPlace(context.Background()), card)
	if err != nil {
		t.Fatalf("IngestCard: %v", err)
	}
	if len(u.calls) != 3 {
		t.Fatalf("uploads = %d, want 3", len(u.calls))
	}
	for i, c := range u.calls {
		if want := blake3Bytes(u.bodies[i]); c.Blake3Hash != want {
			t.Errorf("%s: X-Blake3-Hash %s, want %s", c.Filename, c.Blake3Hash, want)
		}
		if string(u.bodies[i]) != contents[c.Filename] {
			t.Errorf("%s: body %q", c.Filename, u.bodies[i])
		}
	}
	for _, f := range res.Files {
		if f.Err != nil || f.Skipped || f.LocalPath != "" || f.NodeUUID == "" {
			t.Errorf("unexpected result %+v", f)
		}
	}
	assertTreeUnchanged(t, before, snapshotTree(t, card))
	if got := entriesUnder(t, localRoot); len(got) != 0 {
		t.Errorf("localEditRoot has %v, want nothing", got)
	}
}

func TestInPlaceFolderInsideLocalEditRoot(t *testing.T) {
	localRoot := t.TempDir()
	card := filepath.Join(localRoot, "organised")
	writeUploadCardFile(t, card, "IMG_0001.JPG", "mine", time.Time{})
	before := snapshotTree(t, localRoot)

	u := &recordingUploader{}
	res, err := newUploadEngine(u, localRoot).IngestCard(WithInPlace(context.Background()), card)
	if err != nil || res.Files[0].Err != nil || len(u.calls) != 1 {
		t.Fatalf("err=%v res=%+v calls=%d", err, res.Files, len(u.calls))
	}
	assertTreeUnchanged(t, before, snapshotTree(t, localRoot))
	noAgentTemps(t, localRoot)
}

func TestInPlaceSkipsFilesTheServerHolds(t *testing.T) {
	dir := t.TempDir()
	card, localRoot := filepath.Join(dir, "shoot"), filepath.Join(dir, "local")
	writeUploadCardFile(t, card, "held.JPG", "already there", time.Time{})
	writeUploadCardFile(t, card, "new.JPG", "brand new", time.Time{})

	u := &holdingUploader{recordingUploader: &recordingUploader{}, known: map[string]bool{blake3Bytes([]byte("already there")): true}}
	res, err := newUploadEngine(u, localRoot).IngestCard(WithInPlace(context.Background()), card)
	if err != nil {
		t.Fatal(err)
	}
	if len(u.calls) != 1 || u.calls[0].Filename != "new.JPG" {
		t.Fatalf("uploads = %+v, want only new.JPG", u.calls)
	}
	held := resultByName(t, res.Files, "held.JPG")
	if !held.Skipped || held.SkipReason != inPlaceDedupReason || held.ExistingNodeUUID != "existing-node" || held.Err != nil {
		t.Errorf("held.JPG = %+v, want skipped as deduplicated", held)
	}
}

func TestInPlaceSourceChangedDuringUploadFailsOnlyThatFile(t *testing.T) {
	dir := t.TempDir()
	card, localRoot := filepath.Join(dir, "shoot"), filepath.Join(dir, "local")
	writeUploadCardFile(t, card, "a.JPG", "aaaa", time.Time{})
	changing := writeUploadCardFile(t, card, "b.JPG", "bbbb", time.Time{})
	writeUploadCardFile(t, card, "c.JPG", "cccc", time.Time{})

	u := &recordingUploader{beforeRead: func(o branchdam.UploadOptions) {
		if o.Filename == "b.JPG" {
			later := time.Now().Add(time.Hour)
			if err := os.WriteFile(changing, []byte("bbbb edited"), 0o644); err != nil {
				t.Fatal(err)
			}
			_ = os.Chtimes(changing, later, later)
		}
	}}
	res, err := newUploadEngine(u, localRoot).IngestCard(WithInPlace(context.Background()), card)
	if err != nil {
		t.Fatal(err)
	}
	if b := resultByName(t, res.Files, "b.JPG"); b.Err == nil {
		t.Error("b.JPG changed during upload but did not fail")
	}
	for _, n := range []string{"a.JPG", "c.JPG"} {
		if f := resultByName(t, res.Files, n); f.Err != nil || f.NodeUUID == "" {
			t.Errorf("%s = %+v, want uploaded", n, f)
		}
	}
}

func TestInPlaceServerUnreachableWritesNoQueueRows(t *testing.T) {
	dir := t.TempDir()
	card, localRoot := filepath.Join(dir, "shoot"), filepath.Join(dir, "local")
	writeUploadCardFile(t, card, "IMG_0001.JPG", "one", time.Time{})
	writeUploadCardFile(t, card, "IMG_0002.JPG", "two", time.Time{})
	writeUploadCardFile(t, card, "IMG_0002.xmp", "<xmp/>", time.Time{})

	client := startFlakyServer(t, &flakyUploadServer{down: true})
	store, _ := openUploadQueue(t)
	e := newUploadEngine(client, localRoot)
	e.Queue = store
	res, err := e.IngestCard(WithInPlace(context.Background()), card)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Files) != 3 {
		t.Fatalf("files = %d, want 3", len(res.Files))
	}
	for _, f := range res.Files {
		if f.Err != nil || !f.Deferred || !f.Skipped || f.HoldReason != HoldUnreachable || f.UploadQueueID != "" || f.Queued {
			t.Errorf("%s = %+v, want deferred as unreachable, not queued", f.SourcePath, f)
		}
	}
	if rows := allRows(t, store); len(rows) != 0 {
		t.Errorf("queue.db has %d rows, want none", len(rows))
	}
	if got := entriesUnder(t, localRoot); len(got) != 0 {
		t.Errorf("localEditRoot has %v, want nothing", got)
	}
}

func TestInPlaceUnreachableAtStartHoldsEverything(t *testing.T) {
	dir := t.TempDir()
	card, localRoot := filepath.Join(dir, "shoot"), filepath.Join(dir, "local")
	writeUploadCardFile(t, card, "IMG_0001.JPG", "one", time.Time{})
	u := &recordingUploader{}
	ctx := WithUploadHold(WithInPlace(context.Background()), HoldUnreachable)
	res, err := newUploadEngine(u, localRoot).IngestCard(ctx, card)
	if err != nil || len(u.calls) != 0 || !res.Files[0].Deferred {
		t.Fatalf("err=%v calls=%d res=%+v", err, len(u.calls), res.Files)
	}
}

func TestInPlaceMeteredHoldsWithoutQueue(t *testing.T) {
	dir := t.TempDir()
	card, localRoot := filepath.Join(dir, "shoot"), filepath.Join(dir, "local")
	writeUploadCardFile(t, card, "IMG_0001.JPG", "one", time.Time{})
	store, _ := openUploadQueue(t)
	e := newUploadEngine(&recordingUploader{}, localRoot)
	e.Ingest.PauseUploadOnMetered = true
	e.IsMetered = func() (bool, error) { return true, nil }
	e.Queue = store
	res, err := e.IngestCard(WithInPlace(context.Background()), card)
	if err != nil {
		t.Fatal(err)
	}
	if f := res.Files[0]; !f.Deferred || f.HoldReason != HoldMetered || f.Queued {
		t.Errorf("file = %+v", f)
	}
	if rows := allRows(t, store); len(rows) != 0 {
		t.Errorf("queue.db has %d rows, want none", len(rows))
	}
}

func TestInPlaceSidecarFollowsMasterName(t *testing.T) {
	dir := t.TempDir()
	card, localRoot := filepath.Join(dir, "shoot"), filepath.Join(dir, "local")
	writeUploadCardFile(t, card, "IMG_0001.JPG", "pixels", time.Time{})
	writeUploadCardFile(t, card, "IMG_0001.xmp", "<xmp/>", time.Time{})
	u := &recordingUploader{relPath: func(o branchdam.UploadOptions) string {
		if o.Filename == "IMG_0001.JPG" {
			return "2026/IMG_0001 (2).JPG"
		}
		return "2026/" + o.Filename
	}}
	res, err := newUploadEngine(u, localRoot).IngestCard(WithInPlace(context.Background()), card)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range res.Files {
		if f.Err != nil {
			t.Fatalf("%s: %v", f.SourcePath, f.Err)
		}
	}
	if len(u.calls) != 2 || u.calls[1].Filename != "IMG_0001 (2).xmp" {
		t.Errorf("uploads = %+v, want the sidecar renamed after its master", u.calls)
	}
	if got := entriesUnder(t, localRoot); len(got) != 0 {
		t.Errorf("localEditRoot has %v", got)
	}
}

func TestInPlaceRefusedInNASMode(t *testing.T) {
	e := newUploadEngine(&recordingUploader{}, t.TempDir())
	e.Ingest.UploadStream = new(false)
	_, err := e.IngestCard(WithInPlace(context.Background()), t.TempDir())
	if !errors.Is(err, ErrInPlaceNeedsUploadMode) {
		t.Fatalf("err = %v, want ErrInPlaceNeedsUploadMode", err)
	}
}

func TestInPlaceOfDefaultsOff(t *testing.T) {
	ctx := context.Background()
	if InPlaceOf(ctx) || !InPlaceOf(WithInPlace(ctx)) || InPlaceOf(WithoutInPlace(WithInPlace(ctx))) {
		t.Error("InPlaceOf does not follow WithInPlace/WithoutInPlace")
	}
}

// A file past the tus threshold is sent over tus straight from its source,
// pre-screened once, and nothing is recorded under LocalEditRoot.
func TestInPlaceTusUploadsFromSource(t *testing.T) {
	dir := t.TempDir()
	card, localRoot := filepath.Join(dir, "card"), filepath.Join(dir, "local")
	writeUploadCardFile(t, card, "IMG_0001.JPG", tusPayload+"IMG_0001.JPG", time.Time{})
	before := snapshotTree(t, card)

	f := newTusFake(t)
	res, err := tusEngine(f, localRoot, 1).IngestCard(WithInPlace(context.Background()), card)
	if err != nil || res.Files[0].Err != nil || res.Files[0].NodeUUID == "" {
		t.Fatalf("err=%v res=%+v log=%v", err, res.Files, f.log)
	}
	if f.count("CHECK") != 1 || f.count("CREATE") != 1 || f.count("UPLOAD") != 0 {
		t.Errorf("requests = %v, want one check-content then a tus upload", f.log)
	}
	assertTreeUnchanged(t, before, snapshotTree(t, card))
	if got := entriesUnder(t, localRoot); len(got) != 0 {
		t.Errorf("localEditRoot has %v", got)
	}
}

func TestInPlaceUploadsSymlinkedSource(t *testing.T) {
	dir := t.TempDir()
	card, localRoot, elsewhere := filepath.Join(dir, "shoot"), filepath.Join(dir, "local"), filepath.Join(dir, "elsewhere")
	for _, d := range []string{localRoot} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	mt := time.Date(2025, 5, 4, 12, 0, 0, 0, time.UTC)
	target := []byte("bytes much longer than the link target path is")
	writeUploadCardFile(t, elsewhere, "REAL_0001.JPG", string(target), mt)
	writeUploadCardFile(t, card, "placeholder.JPG", "x", mt)
	link := filepath.Join(card, "IMG_0001.JPG")
	if err := os.Symlink(filepath.Join(elsewhere, "REAL_0001.JPG"), link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	u := &recordingUploader{}
	res, err := newUploadEngine(u, localRoot).IngestCard(WithInPlace(context.Background()), card)
	if err != nil {
		t.Fatalf("IngestCard: %v", err)
	}
	if len(res.Files) != 2 {
		t.Fatalf("files = %d, want 2", len(res.Files))
	}
	seen := map[string]bool{}
	for _, f := range res.Files {
		seen[filepath.Base(f.SourcePath)] = true
		if f.Err != nil {
			t.Errorf("%s: %v", f.SourcePath, f.Err)
		}
	}
	for _, n := range []string{"IMG_0001.JPG", "placeholder.JPG"} {
		if !seen[n] {
			t.Errorf("no result for %s: %v", n, seen)
		}
	}
	found := false
	for i, c := range u.calls {
		if c.Filename != "IMG_0001.JPG" {
			continue
		}
		found = true
		if want := blake3Bytes(target); c.Blake3Hash != want || string(u.bodies[i]) != string(target) {
			t.Errorf("symlinked upload hash %s body %q, want target bytes with hash %s", c.Blake3Hash, u.bodies[i], want)
		}
	}
	if !found {
		t.Errorf("IMG_0001.JPG was not uploaded: %+v", u.calls)
	}
}
