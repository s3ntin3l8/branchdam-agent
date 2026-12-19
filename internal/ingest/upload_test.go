package ingest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zeebo/blake3"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
	"github.com/s3ntin3l8/branchdam-agent/internal/config"
)

// recordingUploader is a fake /upload endpoint: it reads the body,
// records what it was sent, and answers with a relativePath chosen by
// relPath (default "2026/<filename>").
type recordingUploader struct {
	fakeClient
	noTus
	calls      []branchdam.UploadOptions
	bodies     [][]byte
	beforeRead func(opts branchdam.UploadOptions)
	relPath    func(opts branchdam.UploadOptions) string
	status     string  // default "UPLOADED"
	lifecycle  string  // the answer's lifecycleState; "" like an older server
	blake3Hash *string // when non-nil, overrides Blake3Hash in the response
	err        error
}

func (u *recordingUploader) Upload(_ context.Context, r io.Reader, opts branchdam.UploadOptions) (*branchdam.UploadResponse, error) {
	if u.beforeRead != nil {
		u.beforeRead(opts)
	}
	u.calls = append(u.calls, opts)
	body, err := io.ReadAll(r)
	if err != nil {
		return nil, err
	}
	u.bodies = append(u.bodies, body)
	if u.err != nil {
		return nil, u.err
	}
	rel := "2026/" + opts.Filename
	if u.relPath != nil {
		rel = u.relPath(opts)
	}
	status := "UPLOADED"
	if u.status != "" {
		status = u.status
	}
	respHash := blake3Bytes(body)
	if u.blake3Hash != nil {
		respHash = *u.blake3Hash
	}
	return &branchdam.UploadResponse{
		NodeUUID:       fmt.Sprintf("node-%d", len(u.calls)),
		Status:         status,
		BytesWritten:   int64(len(body)),
		Blake3Hash:     respHash,
		RelativePath:   rel,
		LifecycleState: u.lifecycle,
	}, nil
}

func blake3Bytes(b []byte) string {
	h := blake3.New()
	_, _ = h.Write(b)
	return fmt.Sprintf("%x", h.Sum(nil))
}

func newUploadEngine(u uploader, localRoot string) *Engine {
	e := NewEngine(nil, "test-agent", config.IngestConfig{
		LocalEditRoot: localRoot,
		UploadStream:  new(true),
		PathTemplate:  "2026/{original_name}",
	}, nil)
	e.Uploader = u
	e.Exiftool = &Exiftool{}
	e.IsMetered = func() (bool, error) { return false, nil }
	return e
}

func writeUploadCardFile(t *testing.T, cardRoot, name, content string, mtime time.Time) string {
	t.Helper()
	p := filepath.Join(cardRoot, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	if !mtime.IsZero() {
		if err := os.Chtimes(p, mtime, mtime); err != nil {
			t.Fatal(err)
		}
	}
	return p
}

// noAgentTemps fails if any .branchdam-agent-tmp file is left under root.
func noAgentTemps(t *testing.T, root string) {
	t.Helper()
	_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err == nil && strings.HasSuffix(p, agentTempSuffix) {
			t.Errorf("leftover agent temp file %s", p)
		}
		return nil
	})
}

func TestUploadStreamRemovesEmptyStagingDirectories(t *testing.T) {
	dir := t.TempDir()
	cardRoot, localRoot := filepath.Join(dir, "card"), filepath.Join(dir, "local")
	writeUploadCardFile(t, cardRoot, "clip.mp4", "card bytes", time.Unix(0, 0))

	staging := filepath.Join(localRoot, "2026", "08")
	ingestTime := time.Date(2026, 8, 18, 12, 0, 0, 0, time.UTC)
	u := &recordingUploader{
		relPath: func(branchdam.UploadOptions) string { return "2025/03/clip.mp4" },
		beforeRead: func(opts branchdam.UploadOptions) {
			if opts.CaptureTimestamp != 0 {
				t.Errorf("upload capture timestamp = %d, want unset so the server can probe", opts.CaptureTimestamp)
			}
			if _, err := os.Stat(agentTempName(filepath.Join(staging, "clip.mp4"))); err != nil {
				t.Errorf("expected a staged copy under the ingest date: %v", err)
			}
		},
	}
	e := newUploadEngine(u, localRoot)
	e.Ingest.PathTemplate = "{yyyy}/{mm}/{original_name}"
	e.Now = func() time.Time { return ingestTime }
	res, err := e.IngestCard(context.Background(), cardRoot)
	if err != nil || len(res.Files) != 1 || res.Files[0].Err != nil {
		t.Fatalf("ingest result = %+v, err = %v", res, err)
	}
	if b, err := os.ReadFile(filepath.Join(localRoot, "2025", "03", "clip.mp4")); err != nil || string(b) != "card bytes" {
		t.Errorf("copy at the server's path = %q, %v", b, err)
	}
	if _, err := os.Stat(filepath.Dir(staging)); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("staging directory tree still present: %v", err)
	}
}

// TestUploadStreamReadsCardOnceAndSendsHash pins the A8 core: the upload
// body is the verified local copy, not a second read of the card, and it
// carries the BLAKE3 of what left the card. The fake server rewrites the
// card file before it reads the body -- a body streamed from the card
// would then carry the new bytes.
func TestUploadStreamReadsCardOnceAndSendsHash(t *testing.T) {
	dir := t.TempDir()
	cardRoot := filepath.Join(dir, "card")
	localRoot := filepath.Join(dir, "local")
	const original = "original card bytes"
	src := writeUploadCardFile(t, cardRoot, "IMG_0001.JPG", original, time.Time{})

	u := &recordingUploader{beforeRead: func(branchdam.UploadOptions) {
		if err := os.WriteFile(src, []byte("CARD CHANGED AFTER COPY"), 0o644); err != nil {
			t.Fatal(err)
		}
	}}
	res, err := newUploadEngine(u, localRoot).IngestCard(context.Background(), cardRoot)
	if err != nil {
		t.Fatalf("IngestCard: %v", err)
	}
	fr := res.Files[0]
	if fr.Err != nil {
		t.Fatalf("file error: %v", fr.Err)
	}
	if len(u.calls) != 1 {
		t.Fatalf("upload calls = %d, want 1", len(u.calls))
	}
	if got := string(u.bodies[0]); got != original {
		t.Errorf("uploaded body = %q, want the bytes copied off the card (%q)", got, original)
	}
	want := blake3Bytes([]byte(original))
	if u.calls[0].Blake3Hash != want {
		t.Errorf("X-Blake3-Hash = %q, want %q", u.calls[0].Blake3Hash, want)
	}
	if u.calls[0].SizeBytes != int64(len(original)) {
		t.Errorf("SizeBytes = %d, want %d", u.calls[0].SizeBytes, len(original))
	}
	local := filepath.Join(localRoot, "2026", "IMG_0001.JPG")
	if fr.LocalPath != local {
		t.Errorf("LocalPath = %q, want %q", fr.LocalPath, local)
	}
	if b, err := os.ReadFile(local); err != nil || string(b) != original {
		t.Errorf("local copy = %q, %v; want %q", b, err, original)
	}
	if !fr.LocalVerify.Verified {
		t.Error("local copy not verified")
	}
	noAgentTemps(t, localRoot)
}

func TestSafeRelativePath(t *testing.T) {
	ok := map[string]string{
		"2026/IMG_0001.JPG":       filepath.Join("2026", "IMG_0001.JPG"),
		"a/./b.jpg":               filepath.Join("a", "b.jpg"),
		"IMG.JPG":                 "IMG.JPG",
		"2026/..foo/IMG_0001.JPG": filepath.Join("2026", "..foo", "IMG_0001.JPG"),
	}
	for in, want := range ok {
		got, err := safeRelativePath(in)
		if err != nil || got != want {
			t.Errorf("safeRelativePath(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{
		"", ".", "/etc/passwd", "../evil.jpg", "2026/../../evil.jpg", "a/../b.jpg",
		"C:/Windows/evil.jpg", "c:evil.jpg", `..\evil.jpg`, `2026\IMG.JPG`, "a/\x00b",
	} {
		if got, err := safeRelativePath(in); !errors.Is(err, errUnsafeRelativePath) {
			t.Errorf("safeRelativePath(%q) = %q, %v; want errUnsafeRelativePath", in, got, err)
		}
	}
}

// TestUploadStreamRefusesEscapingRelativePath: a server relativePath that
// climbs out of LocalEditRoot fails the file and writes nothing outside.
func TestUploadStreamRefusesEscapingRelativePath(t *testing.T) {
	for _, rel := range []string{"../../escaped.jpg", "/abs/escaped.jpg"} {
		t.Run(rel, func(t *testing.T) {
			dir := t.TempDir()
			cardRoot := filepath.Join(dir, "card")
			localRoot := filepath.Join(dir, "a", "local")
			writeUploadCardFile(t, cardRoot, "IMG_0001.JPG", "bytes", time.Time{})

			u := &recordingUploader{relPath: func(branchdam.UploadOptions) string { return rel }}
			res, err := newUploadEngine(u, localRoot).IngestCard(context.Background(), cardRoot)
			if err != nil {
				t.Fatalf("IngestCard: %v", err)
			}
			if fr := res.Files[0]; !errors.Is(fr.Err, errUnsafeRelativePath) {
				t.Fatalf("Err = %v, want errUnsafeRelativePath", fr.Err)
			}
			if _, err := os.Stat(filepath.Join(dir, "escaped.jpg")); !os.IsNotExist(err) {
				t.Errorf("file written outside LocalEditRoot (stat err = %v)", err)
			}
			if _, err := os.Stat("/abs/escaped.jpg"); !os.IsNotExist(err) {
				t.Errorf("file written at an absolute path (stat err = %v)", err)
			}
			if _, err := os.Stat(filepath.Join(localRoot, "2026")); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("staging directory still present: %v", err)
			}
			noAgentTemps(t, localRoot)
		})
	}
}

// TestUploadStreamMeteredRetryReusesLocalCopy pins the O_EXCL retry
// failure: re-inserting a card while still metered used to fail on the
// local copy the first pass left; the unmetered pass then uploads and
// keeps that same copy.
func TestUploadStreamMeteredRetryReusesLocalCopy(t *testing.T) {
	dir := t.TempDir()
	cardRoot := filepath.Join(dir, "card")
	localRoot := filepath.Join(dir, "local")
	writeUploadCardFile(t, cardRoot, "IMG_0001.JPG", "metered bytes", time.Time{})
	local := filepath.Join(localRoot, "2026", "IMG_0001.JPG")

	u := &recordingUploader{}
	e := newUploadEngine(u, localRoot)
	e.Ingest.PauseUploadOnMetered = true
	e.IsMetered = func() (bool, error) { return true, nil }

	for pass := 1; pass <= 2; pass++ {
		res, err := e.IngestCard(context.Background(), cardRoot)
		if err != nil {
			t.Fatalf("pass %d: IngestCard: %v", pass, err)
		}
		fr := res.Files[0]
		if fr.Err != nil {
			t.Fatalf("pass %d: file error: %v", pass, fr.Err)
		}
		if !fr.Deferred || !fr.Skipped {
			t.Errorf("pass %d: Deferred=%v Skipped=%v, want both", pass, fr.Deferred, fr.Skipped)
		}
		if fr.LocalPath != local {
			t.Errorf("pass %d: LocalPath = %q, want %q", pass, fr.LocalPath, local)
		}
	}
	if len(u.calls) != 0 {
		t.Fatalf("upload calls while metered = %d, want 0", len(u.calls))
	}

	e.IsMetered = func() (bool, error) { return false, nil }
	res, err := e.IngestCard(context.Background(), cardRoot)
	if err != nil {
		t.Fatalf("unmetered: IngestCard: %v", err)
	}
	fr := res.Files[0]
	if fr.Err != nil || fr.Deferred {
		t.Fatalf("unmetered: Err=%v Deferred=%v", fr.Err, fr.Deferred)
	}
	if len(u.calls) != 1 || fr.LocalPath != local {
		t.Fatalf("unmetered: calls=%d LocalPath=%q, want 1 and %q", len(u.calls), fr.LocalPath, local)
	}
	entries, _ := os.ReadDir(filepath.Dir(local))
	if len(entries) != 1 {
		t.Errorf("local dir holds %d entries, want just the one copy", len(entries))
	}
	noAgentTemps(t, localRoot)
}

// TestUploadStreamSidecarFollowsMaster: a sidecar is uploaded after its
// master with the master's capture time and final (server-suffixed) stem,
// so the server renders it into the master's directory under the
// master's name -- even when the walk reaches the sidecar first.
func TestUploadStreamSidecarFollowsMaster(t *testing.T) {
	dir := t.TempDir()
	cardRoot := filepath.Join(dir, "card")
	localRoot := filepath.Join(dir, "local")
	masterTime := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	sidecarTime := time.Date(2026, 9, 9, 9, 0, 0, 0, time.UTC)
	// "IMG_0001.XMP" sorts before "IMG_0001.dng" ('X' < 'd').
	writeUploadCardFile(t, cardRoot, "DCIM/IMG_0001.XMP", "<xmp/>", sidecarTime)
	writeUploadCardFile(t, cardRoot, "DCIM/IMG_0001.dng", "raw bytes", masterTime)
	writeUploadCardFile(t, cardRoot, "DCIM/ORPHAN.srt", "1\n", sidecarTime)

	u := &recordingUploader{relPath: func(o branchdam.UploadOptions) string {
		// The server already has an IMG_0001.dng: it suffixes the new one.
		if o.Filename == "IMG_0001.dng" {
			return "2026/IMG_0001_1.dng"
		}
		return "2026/" + o.Filename
	}}
	res, err := newUploadEngine(u, localRoot).IngestCard(context.Background(), cardRoot)
	if err != nil {
		t.Fatalf("IngestCard: %v", err)
	}
	for _, fr := range res.Files {
		if fr.Err != nil {
			t.Fatalf("%s: %v", fr.SourcePath, fr.Err)
		}
	}
	if len(u.calls) != 3 {
		t.Fatalf("upload calls = %d, want 3", len(u.calls))
	}
	if u.calls[0].Filename != "IMG_0001.dng" {
		t.Fatalf("first upload = %q, want the master", u.calls[0].Filename)
	}
	byName := map[string]branchdam.UploadOptions{}
	for _, c := range u.calls[1:] {
		byName[c.Filename] = c
	}
	xmp, ok := byName["IMG_0001_1.XMP"]
	if !ok {
		t.Fatalf("sidecar not renamed after the master's final stem; uploads: %+v", u.calls)
	}
	if xmp.CaptureTimestamp != masterTime.Unix() {
		t.Errorf("sidecar X-Capture-Timestamp = %d, want the master's %d", xmp.CaptureTimestamp, masterTime.Unix())
	}
	orphan, ok := byName["ORPHAN.srt"]
	if !ok || orphan.CaptureTimestamp != sidecarTime.Unix() {
		t.Errorf("orphan sidecar = %+v (found=%v), want its own name and mtime", orphan, ok)
	}
	if _, err := os.Stat(filepath.Join(localRoot, "2026", "IMG_0001_1.XMP")); err != nil {
		t.Errorf("sidecar local copy not next to the master's: %v", err)
	}
}

// TestUploadStreamSidecarHeldWhenMasterFails: a sidecar whose master
// failed is not uploaded on its own (it would land detached).
func TestUploadStreamSidecarHeldWhenMasterFails(t *testing.T) {
	dir := t.TempDir()
	cardRoot := filepath.Join(dir, "card")
	writeUploadCardFile(t, cardRoot, "DJI_0001.MP4", "video", time.Time{})
	writeUploadCardFile(t, cardRoot, "DJI_0001.SRT", "1\n", time.Time{})

	u := &recordingUploader{err: errors.New("server down")}
	res, err := newUploadEngine(u, filepath.Join(dir, "local")).IngestCard(context.Background(), cardRoot)
	if err != nil {
		t.Fatalf("IngestCard: %v", err)
	}
	if len(res.Files) != 2 {
		t.Fatalf("files = %d, want 2", len(res.Files))
	}
	if len(u.calls) != 1 {
		t.Errorf("upload calls = %d, want only the master's", len(u.calls))
	}
	if sc := res.Files[1]; sc.Err == nil || !strings.Contains(sc.Err.Error(), "held back") {
		t.Errorf("sidecar Err = %v, want held back", sc.Err)
	}
	noAgentTemps(t, filepath.Join(dir, "local"))
}

// TestUploadStreamSidecarDeferredWithMaster: on a metered link the
// sidecar's local copy goes next to the master's deferred copy.
func TestUploadStreamSidecarDeferredWithMaster(t *testing.T) {
	dir := t.TempDir()
	cardRoot := filepath.Join(dir, "card")
	localRoot := filepath.Join(dir, "local")
	writeUploadCardFile(t, cardRoot, "DJI_0001.MP4", "video", time.Time{})
	writeUploadCardFile(t, cardRoot, "DJI_0001.SRT", "1\n", time.Time{})

	u := &recordingUploader{}
	e := newUploadEngine(u, localRoot)
	e.Ingest.PauseUploadOnMetered = true
	e.IsMetered = func() (bool, error) { return true, nil }
	res, err := e.IngestCard(context.Background(), cardRoot)
	if err != nil {
		t.Fatalf("IngestCard: %v", err)
	}
	for _, fr := range res.Files {
		if fr.Err != nil || !fr.Deferred {
			t.Errorf("%s: Err=%v Deferred=%v", fr.SourcePath, fr.Err, fr.Deferred)
		}
	}
	if got, want := res.Files[1].LocalPath, filepath.Join(localRoot, "2026", "DJI_0001.SRT"); got != want {
		t.Errorf("sidecar LocalPath = %q, want %q", got, want)
	}
	if len(u.calls) != 0 {
		t.Errorf("upload calls = %d, want 0", len(u.calls))
	}

	// Re-inserting the card while still metered reuses both local copies:
	// neither the master nor its sidecar is copied off the card again.
	res, err = e.IngestCard(context.Background(), cardRoot)
	if err != nil {
		t.Fatalf("second IngestCard: %v", err)
	}
	for _, fr := range res.Files {
		if fr.Err != nil || !fr.Deferred || fr.Write.SizeBytes != 0 {
			t.Errorf("%s on re-insert: Err=%v Deferred=%v copied=%d bytes; want deferred with no copy",
				fr.SourcePath, fr.Err, fr.Deferred, fr.Write.SizeBytes)
		}
	}
	noAgentTemps(t, localRoot)
}

// TestUploadStreamSidecarStagesInItsMastersDirectory: a sidecar renders
// its master's directory (capture date, camera model), so staging its temp
// copy leaves no empty directory of its own behind.
func TestUploadStreamSidecarStagesInItsMastersDirectory(t *testing.T) {
	dir := t.TempDir()
	cardRoot := filepath.Join(dir, "card")
	localRoot := filepath.Join(dir, "local")
	writeUploadCardFile(t, cardRoot, "DCIM/IMG_0001.dng", "raw bytes", time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC))
	writeUploadCardFile(t, cardRoot, "DCIM/IMG_0001.xmp", "<xmp/>", time.Date(2026, 9, 9, 9, 0, 0, 0, time.UTC))

	u := &recordingUploader{relPath: func(o branchdam.UploadOptions) string { return "2026/03_unknown_camera/" + o.Filename }}
	e := newUploadEngine(u, localRoot)
	e.Ingest.PathTemplate = "{yyyy}/{mm}_{camera_model}/{original_name}"
	res, err := e.IngestCard(context.Background(), cardRoot)
	if err != nil {
		t.Fatalf("IngestCard: %v", err)
	}
	for _, fr := range res.Files {
		if fr.Err != nil {
			t.Fatalf("%s: %v", fr.SourcePath, fr.Err)
		}
	}
	if _, err := os.Stat(filepath.Join(localRoot, "2026", "09_unknown_camera")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the sidecar's own date directory exists (err %v); it must stage in its master's", err)
	}
	if _, err := os.Stat(filepath.Join(localRoot, "2026", "03_unknown_camera", "IMG_0001.xmp")); err != nil {
		t.Errorf("sidecar local copy: %v", err)
	}
	noAgentTemps(t, localRoot)
}

func TestUploadStreamPairedAACPlacement(t *testing.T) {
	const video = "DJI_20260814061618_0027_D.MP4"
	const audio = "DJI_20260814061618_0027_D.AAC"
	const audioBytes = "audio bytes"
	for _, mode := range []string{"server path", "no server path", "older deferred path"} {
		t.Run(mode, func(t *testing.T) {
			cardRoot, localRoot := t.TempDir(), t.TempDir()
			videoTime := time.Date(2026, 8, 14, 6, 16, 18, 0, time.UTC)
			writeUploadCardFile(t, cardRoot, video, "video bytes", videoTime)
			writeUploadCardFile(t, cardRoot, audio, audioBytes, videoTime.AddDate(0, 0, 1))

			u := &recordingUploader{relPath: func(o branchdam.UploadOptions) string {
				if mode == "no server path" {
					return ""
				}
				return "server/video/" + o.Filename
			}}
			e := newUploadEngine(u, localRoot)
			e.Ingest.PathTemplate = "{media_type}/{yyyy}-{mm}-{dd}/{original_name}"
			e.Ingest.PauseUploadOnMetered = true
			e.IsMetered = func() (bool, error) { return true, nil }

			wantDir := filepath.Join(localRoot, "video", "2026-08-14")
			res, err := e.IngestCard(context.Background(), cardRoot)
			if err != nil || len(res.Files) != 2 {
				t.Fatalf("metered IngestCard: %d files, error %v", len(res.Files), err)
			}
			for _, fr := range res.Files {
				if fr.Err != nil || !fr.Deferred || filepath.Dir(fr.LocalPath) != wantDir {
					t.Fatalf("%s: local path %q, deferred %v, error %v", fr.SourcePath, fr.LocalPath, fr.Deferred, fr.Err)
				}
			}
			prior := filepath.Join(wantDir, audio)
			if mode == "older deferred path" {
				older := filepath.Join(localRoot, "audio", "2026-08-15", audio)
				if err := moveNoClobber(prior, older); err != nil {
					t.Fatal(err)
				}
				prior = older
			}

			e.IsMetered = func() (bool, error) { return false, nil }
			res, err = e.IngestCard(context.Background(), cardRoot)
			if err != nil {
				t.Fatalf("unmetered IngestCard: %v", err)
			}
			assertUploadCardOrder(t, cardRoot, res, u, []string{video, audio}, []string{video, audio})
			if mode != "no server path" {
				wantDir = filepath.Join(localRoot, "server", "video")
			}
			want := filepath.Join(wantDir, audio)
			if b, err := os.ReadFile(want); err != nil || string(b) != audioBytes {
				t.Errorf("AAC at %s = %q, %v", want, b, err)
			}
			if prior != want {
				if _, err := os.Stat(prior); !errors.Is(err, fs.ErrNotExist) {
					t.Errorf("earlier AAC copy at %s was left behind: stat error %v", prior, err)
				}
			}
			noAgentTemps(t, localRoot)
		})
	}
}

// TestUploadStreamReinsertMovesTheDeferredCopy: a metered pass left the
// copy at the agent's own name; when the server then places the node
// elsewhere, the re-insert moves that copy there instead of leaving two
// identical files. A copy that was edited meanwhile stays where it is.
func TestUploadStreamReinsertMovesTheDeferredCopy(t *testing.T) {
	for _, tc := range []struct {
		name   string
		edited bool
	}{
		{"unchanged deferred copy is moved", false},
		{"edited deferred copy is left alone", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			cardRoot := filepath.Join(dir, "card")
			localRoot := filepath.Join(dir, "local")
			const content = "card bytes"
			src := writeUploadCardFile(t, cardRoot, "IMG_0001.JPG", content, time.Time{})

			u := &recordingUploader{relPath: func(branchdam.UploadOptions) string { return "server/IMG_0001_2.JPG" }}
			e := newUploadEngine(u, localRoot)
			e.Ingest.PauseUploadOnMetered = true
			e.IsMetered = func() (bool, error) { return true, nil }
			if _, err := e.IngestCard(context.Background(), cardRoot); err != nil {
				t.Fatalf("metered IngestCard: %v", err)
			}
			deferred := filepath.Join(localRoot, "2026", "IMG_0001.JPG")
			if _, err := os.Stat(deferred); err != nil {
				t.Fatalf("deferred copy: %v", err)
			}
			if tc.edited {
				// Same size, so the identity check still finds it; the full
				// hash is what tells it apart.
				if err := os.WriteFile(deferred, []byte("card BYTES"), 0o644); err != nil {
					t.Fatal(err)
				}
			}

			// The lookup must not read the card again: once the file is
			// copied off it, the card is rewritten (same size, other bytes)
			// before the upload body is read -- and so before the lookup. A
			// lookup that sampled the card would no longer match the
			// deferred copy and would leave it behind.
			u.beforeRead = func(branchdam.UploadOptions) {
				if err := os.WriteFile(src, []byte("CARD BYTES"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			e.IsMetered = func() (bool, error) { return false, nil }
			res, err := e.IngestCard(context.Background(), cardRoot)
			if err != nil {
				t.Fatalf("unmetered IngestCard: %v", err)
			}
			fr := res.Files[0]
			if fr.Err != nil {
				t.Fatalf("file error: %v", fr.Err)
			}
			server := filepath.Join(localRoot, "server", "IMG_0001_2.JPG")
			if b, err := os.ReadFile(server); err != nil || string(b) != content {
				t.Errorf("copy at the server's path = %q, %v; want %q", b, err, content)
			}
			_, err = os.Stat(deferred)
			if tc.edited && err != nil {
				t.Errorf("edited deferred copy was touched: %v", err)
			}
			if !tc.edited && !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("deferred copy still at its own name (err %v); want it moved", err)
			}
			if !tc.edited {
				if _, err := os.Stat(filepath.Dir(deferred)); !errors.Is(err, fs.ErrNotExist) {
					t.Errorf("old deferred directory still present: %v", err)
				}
			}
			noAgentTemps(t, localRoot)
		})
	}
}

// TestUploadStreamReinsertMovesADeferredSidecar checks that the held
// sidecar is moved from the agent's rendered path when the server renames
// its master or places it in a different directory.
func TestUploadStreamReinsertMovesADeferredSidecar(t *testing.T) {
	for _, serverDir := range []string{"2026", "server/photo/2026"} {
		t.Run(serverDir, func(t *testing.T) {
			dir := t.TempDir()
			cardRoot := filepath.Join(dir, "card")
			localRoot := filepath.Join(dir, "local")
			writeUploadCardFile(t, cardRoot, "IMG_0001.JPG", "jpeg bytes", time.Time{})
			writeUploadCardFile(t, cardRoot, "IMG_0001.xmp", "<xmp/>", time.Time{})

			u := &recordingUploader{relPath: func(o branchdam.UploadOptions) string {
				if o.Filename == "IMG_0001.JPG" {
					return serverDir + "/IMG_0001_2.JPG"
				}
				return serverDir + "/" + o.Filename
			}}
			e := newUploadEngine(u, localRoot)
			e.Ingest.PauseUploadOnMetered = true
			e.IsMetered = func() (bool, error) { return true, nil }
			if _, err := e.IngestCard(context.Background(), cardRoot); err != nil {
				t.Fatalf("metered IngestCard: %v", err)
			}
			for _, name := range []string{"IMG_0001.JPG", "IMG_0001.xmp"} {
				if _, err := os.Stat(filepath.Join(localRoot, "2026", name)); err != nil {
					t.Fatalf("deferred copy %s: %v", name, err)
				}
			}

			e.IsMetered = func() (bool, error) { return false, nil }
			res, err := e.IngestCard(context.Background(), cardRoot)
			if err != nil {
				t.Fatalf("unmetered IngestCard: %v", err)
			}
			for _, fr := range res.Files {
				if fr.Err != nil {
					t.Fatalf("%s: %v", fr.SourcePath, fr.Err)
				}
			}
			for _, name := range []string{"IMG_0001_2.JPG", "IMG_0001_2.xmp"} {
				if _, err := os.Stat(filepath.Join(localRoot, serverDir, name)); err != nil {
					t.Errorf("copy at the server's path %s: %v", name, err)
				}
			}
			for _, name := range []string{"IMG_0001.JPG", "IMG_0001.xmp"} {
				if _, err := os.Stat(filepath.Join(localRoot, "2026", name)); !errors.Is(err, fs.ErrNotExist) {
					t.Errorf("deferred copy %s still at its own name (err %v); want it moved", name, err)
				}
			}
			noAgentTemps(t, localRoot)
		})
	}
}

// TestUploadStreamReinsertMovesASuffixedDeferredCopy: when the metered
// pass found its name taken by another file, its copy took a collision
// suffix; the re-insert's sweep still finds that copy and moves it to the
// server's path, and the file that held the name is left alone.
func TestUploadStreamReinsertMovesASuffixedDeferredCopy(t *testing.T) {
	dir := t.TempDir()
	cardRoot := filepath.Join(dir, "card")
	localRoot := filepath.Join(dir, "local")
	const content = "card bytes"
	writeUploadCardFile(t, cardRoot, "IMG_0001.JPG", content, time.Time{})
	other := filepath.Join(localRoot, "2026", "IMG_0001.JPG")
	if err := os.MkdirAll(filepath.Dir(other), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(other, []byte("a user's own file"), 0o644); err != nil {
		t.Fatal(err)
	}

	u := &recordingUploader{relPath: func(branchdam.UploadOptions) string { return "2026/IMG_0001_7.JPG" }}
	e := newUploadEngine(u, localRoot)
	e.Ingest.PauseUploadOnMetered = true
	e.IsMetered = func() (bool, error) { return true, nil }
	if _, err := e.IngestCard(context.Background(), cardRoot); err != nil {
		t.Fatalf("metered IngestCard: %v", err)
	}
	deferred := filepath.Join(localRoot, "2026", "IMG_0001_2.JPG")
	if b, err := os.ReadFile(deferred); err != nil || string(b) != content {
		t.Fatalf("suffixed deferred copy = %q, %v; want %q", b, err, content)
	}

	e.IsMetered = func() (bool, error) { return false, nil }
	res, err := e.IngestCard(context.Background(), cardRoot)
	if err != nil {
		t.Fatalf("unmetered IngestCard: %v", err)
	}
	if fr := res.Files[0]; fr.Err != nil {
		t.Fatalf("file error: %v", fr.Err)
	}
	server := filepath.Join(localRoot, "2026", "IMG_0001_7.JPG")
	if b, err := os.ReadFile(server); err != nil || string(b) != content {
		t.Errorf("copy at the server's path = %q, %v; want %q", b, err, content)
	}
	if _, err := os.Stat(deferred); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("suffixed deferred copy still in place (err %v); want it moved", err)
	}
	if b, err := os.ReadFile(other); err != nil || string(b) != "a user's own file" {
		t.Errorf("the file holding the unsuffixed name = %q, %v; want it untouched", b, err)
	}
	noAgentTemps(t, localRoot)
}

// TestUploadStreamReinsertMovesADeferredCopyPastAGap: suffixes are
// taken in order, but a copy can be deleted by hand afterwards; a missing
// _2 must not hide a live _3.
func TestUploadStreamReinsertMovesADeferredCopyPastAGap(t *testing.T) {
	dir := t.TempDir()
	cardRoot := filepath.Join(dir, "card")
	localRoot := filepath.Join(dir, "local")
	const content = "card bytes"
	writeUploadCardFile(t, cardRoot, "IMG_0001.JPG", content, time.Time{})
	other := filepath.Join(localRoot, "2026", "IMG_0001.JPG")
	if err := os.MkdirAll(filepath.Dir(other), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(other, []byte("a user's own file"), 0o644); err != nil {
		t.Fatal(err)
	}

	u := &recordingUploader{relPath: func(branchdam.UploadOptions) string { return "2026/IMG_0001_7.JPG" }}
	e := newUploadEngine(u, localRoot)
	e.Ingest.PauseUploadOnMetered = true
	e.IsMetered = func() (bool, error) { return true, nil }
	if _, err := e.IngestCard(context.Background(), cardRoot); err != nil {
		t.Fatalf("metered IngestCard: %v", err)
	}
	// The deferred copy took _2; move it to _3 as if _2 had been deleted
	// by hand after an earlier copy took _3.
	second := filepath.Join(localRoot, "2026", "IMG_0001_2.JPG")
	third := filepath.Join(localRoot, "2026", "IMG_0001_3.JPG")
	if err := os.Rename(second, third); err != nil {
		t.Fatal(err)
	}

	e.IsMetered = func() (bool, error) { return false, nil }
	res, err := e.IngestCard(context.Background(), cardRoot)
	if err != nil {
		t.Fatalf("unmetered IngestCard: %v", err)
	}
	if fr := res.Files[0]; fr.Err != nil {
		t.Fatalf("file error: %v", fr.Err)
	}
	server := filepath.Join(localRoot, "2026", "IMG_0001_7.JPG")
	if b, err := os.ReadFile(server); err != nil || string(b) != content {
		t.Errorf("copy at the server's path = %q, %v; want %q", b, err, content)
	}
	if _, err := os.Stat(third); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("deferred copy past the gap still in place (err %v); want it moved", err)
	}
	noAgentTemps(t, localRoot)
}

// TestUploadStreamDeferredSweepStopsWhenHashBudgetSpent: every same-size
// candidate costs a full BLAKE3, so the sweep stops with a WARN once
// deferredSweepHashBudget would be overrun, leaving later copies where
// they are; with the default budget the same layout finds and moves the
// copy.
func TestUploadStreamDeferredSweepStopsWhenHashBudgetSpent(t *testing.T) {
	const content = "card bytes"
	const decoy = "0123456789" // same size as content, different bytes
	run := func(t *testing.T) (deferred, server string, logs *bytes.Buffer) {
		t.Helper()
		dir := t.TempDir()
		cardRoot := filepath.Join(dir, "card")
		localRoot := filepath.Join(dir, "local")
		writeUploadCardFile(t, cardRoot, "IMG_0001.JPG", content, time.Time{})
		day := filepath.Join(localRoot, "2026")
		if err := os.MkdirAll(day, 0o755); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"IMG_0001.JPG", "IMG_0001_2.JPG", "IMG_0001_3.JPG"} {
			if err := os.WriteFile(filepath.Join(day, name), []byte(decoy), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		deferred = filepath.Join(day, "IMG_0001_4.JPG")
		if err := os.WriteFile(deferred, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		logs = captureSlog(t)
		u := &recordingUploader{relPath: func(branchdam.UploadOptions) string { return "2026/IMG_0001_7.JPG" }}
		res, err := newUploadEngine(u, localRoot).IngestCard(context.Background(), cardRoot)
		if err != nil {
			t.Fatalf("IngestCard: %v", err)
		}
		if fr := res.Files[0]; fr.Err != nil {
			t.Fatalf("file error: %v", fr.Err)
		}
		server = filepath.Join(day, "IMG_0001_7.JPG")
		if b, err := os.ReadFile(server); err != nil || string(b) != content {
			t.Errorf("copy at the server's path = %q, %v; want %q", b, err, content)
		}
		noAgentTemps(t, localRoot)
		return deferred, server, logs
	}

	t.Run("budget spent", func(t *testing.T) {
		t.Cleanup(setDeferredSweepHashBudget(2 * int64(len(content)))) // two candidates' worth

		deferred, _, logs := run(t)
		if b, err := os.ReadFile(deferred); err != nil || string(b) != content {
			t.Errorf("deferred copy past the budget = %q, %v; want it left in place", b, err)
		}
		if !strings.Contains(logs.String(), `"level":"WARN"`) || !strings.Contains(logs.String(), "hash budget spent") {
			t.Errorf("no budget WARN logged; logs:\n%s", logs.String())
		}
	})

	t.Run("default budget", func(t *testing.T) {
		deferred, _, logs := run(t)
		if _, err := os.Stat(deferred); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("deferred copy still in place (err %v); want it moved", err)
		}
		if strings.Contains(logs.String(), "hash budget spent") {
			t.Errorf("budget WARN logged with the default budget; logs:\n%s", logs.String())
		}
	})
}

// TestUploadStreamReinsertWarnsForEveryDeferredCopyLeftBehind: when the
// server's path is already taken, no deferred copy can move there; each
// verified copy found is named in its own WARN rather than the sweep
// stopping at the first.
func TestUploadStreamReinsertWarnsForEveryDeferredCopyLeftBehind(t *testing.T) {
	dir := t.TempDir()
	cardRoot := filepath.Join(dir, "card")
	localRoot := filepath.Join(dir, "local")
	const content = "card bytes"
	writeUploadCardFile(t, cardRoot, "IMG_0001.JPG", content, time.Time{})
	day := filepath.Join(localRoot, "2026")
	if err := os.MkdirAll(day, 0o755); err != nil {
		t.Fatal(err)
	}
	// Two identical earlier copies, and one already at the server's path.
	for _, name := range []string{"IMG_0001.JPG", "IMG_0001_2.JPG", "IMG_0001_9.JPG"} {
		if err := os.WriteFile(filepath.Join(day, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	logs := captureSlog(t)

	u := &recordingUploader{relPath: func(branchdam.UploadOptions) string { return "2026/IMG_0001_9.JPG" }}
	res, err := newUploadEngine(u, localRoot).IngestCard(context.Background(), cardRoot)
	if err != nil {
		t.Fatalf("IngestCard: %v", err)
	}
	if fr := res.Files[0]; fr.Err != nil {
		t.Fatalf("file error: %v", fr.Err)
	}
	for _, name := range []string{"IMG_0001.JPG", "IMG_0001_2.JPG", "IMG_0001_9.JPG"} {
		if b, err := os.ReadFile(filepath.Join(day, name)); err != nil || string(b) != content {
			t.Errorf("%s = %q, %v; want it kept", name, b, err)
		}
	}
	warned := map[string]bool{}
	dec := json.NewDecoder(bytes.NewReader(logs.Bytes()))
	for {
		var rec map[string]any
		if err := dec.Decode(&rec); err != nil {
			break
		}
		if rec["level"] == "WARN" && strings.Contains(fmt.Sprint(rec["msg"]), "earlier deferred copy stays") {
			warned[filepath.Base(fmt.Sprint(rec["deferred"]))] = true
		}
	}
	if !warned["IMG_0001.JPG"] || !warned["IMG_0001_2.JPG"] || len(warned) != 2 {
		t.Errorf("WARNs named %v, want IMG_0001.JPG and IMG_0001_2.JPG", warned)
	}
	noAgentTemps(t, localRoot)
}

// TestUploadStreamFailureLeavesNoLocalFiles: a failed upload removes the
// staged copy -- no temp and nothing at a final name.
func TestUploadStreamFailureLeavesNoLocalFiles(t *testing.T) {
	dir := t.TempDir()
	cardRoot := filepath.Join(dir, "card")
	localRoot := filepath.Join(dir, "local")
	writeUploadCardFile(t, cardRoot, "IMG_0001.JPG", "bytes", time.Time{})

	// 500, not 502/503/504: those are transport-class and keep the copy
	// (TestUploadMidCardTransportErrorQueuesRest).
	u := &recordingUploader{err: &branchdam.HTTPError{StatusCode: 500}}
	res, err := newUploadEngine(u, localRoot).IngestCard(context.Background(), cardRoot)
	if err != nil {
		t.Fatalf("IngestCard: %v", err)
	}
	if res.Files[0].Err == nil {
		t.Fatal("want an error")
	}
	_ = filepath.WalkDir(localRoot, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			t.Errorf("left %s behind", p)
		}
		return nil
	})
}

// TestUploadStreamLocalConflictNeverOverwrites: a different file at the
// server's relativePath under LocalEditRoot is left alone.
func TestUploadStreamLocalConflictNeverOverwrites(t *testing.T) {
	dir := t.TempDir()
	cardRoot := filepath.Join(dir, "card")
	localRoot := filepath.Join(dir, "local")
	writeUploadCardFile(t, cardRoot, "IMG_0001.JPG", "new card bytes", time.Time{})
	existing := writeUploadCardFile(t, localRoot, "2025/03/IMG_0001.JPG", "someone else's edit", time.Time{})

	u := &recordingUploader{relPath: func(branchdam.UploadOptions) string { return "2025/03/IMG_0001.JPG" }}
	res, err := newUploadEngine(u, localRoot).IngestCard(context.Background(), cardRoot)
	if err != nil {
		t.Fatalf("IngestCard: %v", err)
	}
	if fr := res.Files[0]; !errors.Is(fr.Err, errLocalCopyConflict) {
		t.Fatalf("Err = %v, want errLocalCopyConflict", fr.Err)
	}
	if b, _ := os.ReadFile(existing); string(b) != "someone else's edit" {
		t.Errorf("existing local file changed to %q", b)
	}
	if _, err := os.Stat(filepath.Join(localRoot, "2026")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("staging directory still present: %v", err)
	}
	noAgentTemps(t, localRoot)
}

// TestUploadStreamDeduplicatedPlacesAtExistingPath: the server already
// holds the content and answers DEDUPLICATED with the existing node's
// relativePath. The verified local copy lands at that path (not the
// template's), and when an identical file is already there it is kept as
// is -- the upload is a success either way, and nothing is overwritten.
func TestUploadStreamDeduplicatedPlacesAtExistingPath(t *testing.T) {
	const content = "already archived bytes"
	for _, tc := range []struct {
		name        string
		preexisting bool
	}{
		{"placed at the existing path", false},
		{"identical file already there is kept", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			cardRoot := filepath.Join(dir, "card")
			localRoot := filepath.Join(dir, "local")
			writeUploadCardFile(t, cardRoot, "IMG_0002.JPG", content, time.Time{})
			want := filepath.Join(localRoot, "2025", "EARLIER.JPG")
			if tc.preexisting {
				writeUploadCardFile(t, localRoot, "2025/EARLIER.JPG", content, time.Time{})
			}

			u := &recordingUploader{
				status:  "DEDUPLICATED",
				relPath: func(branchdam.UploadOptions) string { return "2025/EARLIER.JPG" },
			}
			res, err := newUploadEngine(u, localRoot).IngestCard(context.Background(), cardRoot)
			if err != nil {
				t.Fatalf("IngestCard: %v", err)
			}
			fr := res.Files[0]
			if fr.Err != nil {
				t.Fatalf("file error: %v", fr.Err)
			}
			if fr.LocalPath != want {
				t.Errorf("LocalPath = %q, want the existing node's path %q", fr.LocalPath, want)
			}
			if b, err := os.ReadFile(want); err != nil || string(b) != content {
				t.Errorf("local copy = %q, %v; want %q", b, err, content)
			}
			if _, err := os.Stat(filepath.Join(localRoot, "2026", "IMG_0002.JPG")); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("template path has a file (err %v); the copy belongs only at the server's path", err)
			}
			if len(u.calls) != 1 {
				t.Errorf("upload calls = %d, want 1", len(u.calls))
			}
			noAgentTemps(t, localRoot)
		})
	}
}

func TestUploadStreamOperatorStopFinishesSidecars(t *testing.T) {
	for _, tc := range []struct {
		master  string
		sidecar string
		later   string
	}{
		{"A.MP4", "A.SRT", "B.MP4"},
		{"IMG.CR3", "IMG.CR3.xmp", "Z.MP4"},
		{"IMG.dng", "IMG.XMP", "Z.MP4"}, // Sidecar sorts before its master.
	} {
		t.Run(tc.sidecar, func(t *testing.T) {
			dir := t.TempDir()
			cardRoot := filepath.Join(dir, "card")
			writeUploadCardFile(t, cardRoot, tc.master, "master bytes", time.Time{})
			writeUploadCardFile(t, cardRoot, tc.sidecar, "sidecar bytes", time.Time{})
			writeUploadCardFile(t, cardRoot, tc.later, "later video bytes", time.Time{})

			ctx, stop := WithFileBoundaryCancel(context.Background())
			defer stop()
			u := &recordingUploader{beforeRead: func(o branchdam.UploadOptions) {
				if o.Filename == tc.master {
					stop()
				}
			}}
			res, err := newUploadEngine(u, filepath.Join(dir, "local")).IngestCard(ctx, cardRoot)
			if !errors.Is(err, ErrCanceled) {
				t.Fatalf("IngestCard err = %v, want ErrCanceled", err)
			}
			assertUploadCardOrder(t, cardRoot, res, u, []string{tc.master, tc.sidecar}, []string{tc.master, tc.sidecar})
		})
	}
}

func TestUploadStreamSidecarMasterSelection(t *testing.T) {
	for _, tc := range []struct {
		name        string
		files       []string
		allowed     []string
		wantSources []string
		wantUploads []string
	}{
		{
			name:        "first RAW or JPEG wins a shared stem",
			files:       []string{"IMG.CR3", "IMG.JPG", "IMG.xmp"},
			wantSources: []string{"IMG.CR3", "IMG.xmp", "IMG.JPG"},
			wantUploads: []string{"IMG.CR3", "IMG.xmp", "IMG.JPG"},
		},
		{
			name:        "proxy yields to video",
			files:       []string{"X.LRF", "X.MP4", "X.SRT"},
			wantSources: []string{"X.LRF", "X.MP4", "X.SRT"},
			wantUploads: []string{"X.LRF", "X.MP4", "X_1.SRT"},
		},
		{
			name:        "proxy remains a fallback",
			files:       []string{"X.LRF", "X.MP4", "X.SRT", "Y.JPG"},
			allowed:     []string{"LRF", "SRT", "JPG"},
			wantSources: []string{"X.LRF", "X.SRT", "X.MP4", "Y.JPG"},
			wantUploads: []string{"X.LRF", "X.SRT", "Y.JPG"},
		},
		{
			name:        "orphan follows the walk when no eligible master remains",
			files:       []string{"A.CR3", "A.xmp", "B.JPG", "other/A.JPG"},
			allowed:     []string{"XMP", "JPG"},
			wantSources: []string{"A.CR3", "B.JPG", "other/A.JPG", "A.xmp"},
			wantUploads: []string{"B.JPG", "A.JPG", "A.xmp"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			cardRoot := filepath.Join(dir, "card")
			for _, name := range tc.files {
				writeUploadCardFile(t, cardRoot, name, name+" bytes", time.Time{})
			}
			u := &recordingUploader{relPath: func(o branchdam.UploadOptions) string {
				if o.Filename == "X.MP4" {
					return "2026/X_1.MP4"
				}
				return "2026/" + o.Filename
			}}
			e := newUploadEngine(u, filepath.Join(dir, "local"))
			e.Ingest.AllowedExtensions = tc.allowed
			res, err := e.IngestCard(context.Background(), cardRoot)
			if err != nil {
				t.Fatal(err)
			}
			assertUploadCardOrder(t, cardRoot, res, u, tc.wantUploads, tc.wantSources)
		})
	}
}

func assertUploadCardOrder(t *testing.T, cardRoot string, res CardResult, u *recordingUploader, wantUploads, wantSources []string) {
	t.Helper()
	var uploads, sources []string
	for _, call := range u.calls {
		uploads = append(uploads, call.Filename)
	}
	for _, fr := range res.Files {
		if fr.Err != nil {
			t.Errorf("%s: %v", fr.SourcePath, fr.Err)
		}
		rel, err := filepath.Rel(cardRoot, fr.SourcePath)
		if err != nil {
			t.Fatal(err)
		}
		sources = append(sources, filepath.ToSlash(rel))
	}
	if !slices.Equal(uploads, wantUploads) || !slices.Equal(sources, wantSources) {
		t.Errorf("uploads %v, files %v; want uploads %v, files %v", uploads, sources, wantUploads, wantSources)
	}
}

func TestUploadStreamParentCancelStopsBeforeNextSidecar(t *testing.T) {
	dir := t.TempDir()
	cardRoot := filepath.Join(dir, "card")
	writeUploadCardFile(t, cardRoot, "A.JPG", "a", time.Time{})
	writeUploadCardFile(t, cardRoot, "A.xmp", "<xmp>a</xmp>", time.Time{})
	writeUploadCardFile(t, cardRoot, "B.JPG", "b", time.Time{})
	writeUploadCardFile(t, cardRoot, "B.xmp", "<xmp>b</xmp>", time.Time{})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	u := &recordingUploader{}
	u.beforeRead = func(o branchdam.UploadOptions) {
		if o.Filename == "B.JPG" {
			cancel()
			u.err = context.Canceled
		}
	}
	e := newUploadEngine(u, filepath.Join(dir, "local"))
	res, err := e.IngestCard(ctx, cardRoot)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("IngestCard err = %v, want context.Canceled", err)
	}
	if len(res.Files) != 3 || !errors.Is(res.Files[2].Err, context.Canceled) {
		t.Fatalf("files = %+v, want A.JPG and A.xmp followed by interrupted B.JPG", res.Files)
	}
	assertUploadCardOrder(t, cardRoot, CardResult{Files: res.Files[:2]}, u, []string{"A.JPG", "A.xmp", "B.JPG"}, []string{"A.JPG", "A.xmp"})

	u.calls, u.beforeRead, u.err = nil, nil, nil
	res, err = e.IngestCard(context.Background(), cardRoot)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"A.JPG", "A.xmp", "B.JPG", "B.xmp"}
	assertUploadCardOrder(t, cardRoot, res, u, want, want)
}

// noTus gives a fake uploader the tus methods it never reaches: these fakes
// run with files far below the resumable threshold, so a call means the
// routing is wrong.
type noTus struct{}

var errNoTusFake = errors.New("test fake: no tus")

func (noTus) TusCreate(context.Context, int64, branchdam.UploadOptions) (string, error) {
	return "", errNoTusFake
}

func (noTus) TusOffset(context.Context, string) (int64, error) { return 0, errNoTusFake }

func (noTus) TusPatch(context.Context, string, io.Reader, int64, int64, branchdam.UploadOptions) (*branchdam.UploadResponse, error) {
	return nil, errNoTusFake
}

func (noTus) TusDelete(context.Context, string) error { return errNoTusFake }

func TestLogicalCardName(t *testing.T) {
	for _, tc := range []struct {
		input, name string
		mangled     bool
	}{
		{"X.SRT 2", "X 2.SRT", true},
		{"X.mp4 10", "X 10.mp4", true},
		{"X 2.SRT", "X 2.SRT", false},
		{"notes.txt 2", "notes.txt 2", false},
		{"a.my file", "a.my file", false},
		{"README", "README", false},
		{"X.JPG 002", "X 002.JPG", true},
		{"X.SRT 2 extra", "X.SRT 2 extra", false},
	} {
		name, mangled := logicalCardName(filepath.Join("DCIM", tc.input))
		if name != tc.name || mangled != tc.mangled {
			t.Errorf("logicalCardName(%q) = %q, %t; want %q, %t", tc.input, name, mangled, tc.name, tc.mangled)
		}
	}
}

func TestUploadFinderDuplicates(t *testing.T) {
	type file struct {
		source, upload string
		duplicate      bool
		captureIndex   int
	}
	for _, tc := range []struct {
		name    string
		files   []file // existing walk order; an empty upload was filtered
		allowed []string
		status  string
	}{
		{
			name: "pairs with copy, keeping the copy first",
			files: []file{
				{"X 2.MP4", "X 2.MP4", true, 0},
				{"X.SRT 2", "X 2.SRT", true, 0},
				{"X.MP4", "X.MP4", false, 2},
				{"X.SRT", "X.SRT", false, 2},
				{"notes.txt 2", "notes.txt 2", false, 4},
			},
		},
		{
			name: "orphan keeps its own capture time",
			files: []file{
				{"X.MP4", "X.MP4", false, 0},
				{"X.SRT 2", "X 2.SRT", true, 1},
			},
		},
		{
			name: "duplicate detection ignores case",
			files: []file{
				{"X 2.MOV", "X 2.MOV", true, 0},
				{"x.mov", "x.mov", false, 1},
			},
		},
		{
			name: "allowlist and already-held response",
			files: []file{
				{"X.MP4", "", false, 0},
				{"X.SRT 2", "X 2.SRT", true, 1},
			},
			allowed: []string{"srt"},
			status:  "DEDUPLICATED",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cardRoot := t.TempDir()
			mtime := time.Date(2026, 8, 11, 12, 0, 0, 0, time.UTC)
			contents := make(map[string]string)
			for i, f := range tc.files {
				contents[f.source] = "bytes of " + f.source
				writeUploadCardFile(t, cardRoot, f.source, contents[f.source], mtime.Add(time.Duration(i)*24*time.Hour))
			}
			u := &recordingUploader{status: tc.status}
			e := newUploadEngine(u, t.TempDir())
			e.Ingest.AllowedExtensions = tc.allowed
			res, err := e.IngestCard(t.Context(), cardRoot)
			if err != nil {
				t.Fatal(err)
			}

			var wantUploads, wantSources []string
			for i, f := range tc.files {
				wantSources = append(wantSources, f.source)
				if f.upload != "" {
					wantUploads = append(wantUploads, f.upload)
				}
				if i < len(res.Files) && res.Files[i].Duplicate != f.duplicate {
					t.Errorf("%s: Duplicate = %t, want %t", f.source, res.Files[i].Duplicate, f.duplicate)
				}
			}
			assertUploadCardOrder(t, cardRoot, res, u, wantUploads, wantSources)
			i := 0
			for _, f := range tc.files {
				if f.upload == "" || i >= len(u.calls) {
					continue
				}
				opts := u.calls[i]
				wantCapture := mtime.Add(time.Duration(f.captureIndex) * 24 * time.Hour).Unix()
				if opts.CaptureTimestamp != wantCapture {
					t.Errorf("%s: capture timestamp = %d, want %d", f.source, opts.CaptureTimestamp, wantCapture)
				}
				if opts.SourcePathHash != sourcePathHash(filepath.Join(cardRoot, f.source)) || string(u.bodies[i]) != contents[f.source] {
					t.Errorf("upload %d did not use the real source %s", i, f.source)
				}
				i++
			}
			assertFinderCardFiles(t, cardRoot, contents)
		})
	}
}

func assertFinderCardFiles(t *testing.T, cardRoot string, contents map[string]string) {
	t.Helper()
	entries, err := os.ReadDir(cardRoot)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != len(contents) {
		t.Errorf("card has %d entries, want %d", len(entries), len(contents))
	}
	for name, want := range contents {
		assertFinderFile(t, filepath.Join(cardRoot, name), want)
	}
}

func assertFinderFile(t *testing.T, path, want string) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil || string(got) != want {
		t.Errorf("%s: contents = %q, %v; want %q", path, got, err, want)
	}
}

// TestUploadStreamDeduplicatedWithDifferentHash: a DEDUPLICATED answer whose
// BLAKE3 differs from (or is empty compared to) the sent bytes is accepted as
// a successful upload with the returned node UUID and local copy kept, whereas
// UPLOADED with a differing hash still fails.
func TestUploadStreamDeduplicatedWithDifferentHash(t *testing.T) {
	const content = "rewritten on server bytes"
	differentHash := strings.Repeat("ff", 32)
	emptyHash := ""

	for _, tc := range []struct {
		name     string
		status   string
		respHash *string
		wantErr  bool
	}{
		{name: "DEDUPLICATED different hash", status: "DEDUPLICATED", respHash: &differentHash},
		{name: "deduplicated lowercase empty hash", status: "deduplicated", respHash: &emptyHash},
		{name: "UPLOADED different hash fails", status: "UPLOADED", respHash: &differentHash, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			cardRoot := filepath.Join(dir, "card")
			localRoot := filepath.Join(dir, "local")
			writeUploadCardFile(t, cardRoot, "IMG_0003.JPG", content, time.Time{})

			u := &recordingUploader{
				status:     tc.status,
				blake3Hash: tc.respHash,
				relPath:    func(branchdam.UploadOptions) string { return "2025/REWRITTEN.JPG" },
			}
			res, err := newUploadEngine(u, localRoot).IngestCard(context.Background(), cardRoot)
			if err != nil {
				t.Fatalf("IngestCard: %v", err)
			}
			fr := res.Files[0]
			if tc.wantErr {
				if fr.Err == nil {
					t.Fatalf("fr.Err = nil, want failure")
				}
				return
			}
			if fr.Err != nil || fr.Deferred || fr.Queued {
				t.Fatalf("unexpected file result: %+v", fr)
			}
			if fr.NodeUUID != "node-1" {
				t.Errorf("NodeUUID = %q, want node-1", fr.NodeUUID)
			}
			wantLocal := filepath.Join(localRoot, "2025", "REWRITTEN.JPG")
			if fr.LocalPath != wantLocal {
				t.Errorf("LocalPath = %q, want %q", fr.LocalPath, wantLocal)
			}
			if b, err := os.ReadFile(wantLocal); err != nil || string(b) != content {
				t.Errorf("local copy = %q, %v; want %q", b, err, content)
			}
			if len(u.calls) != 1 {
				t.Errorf("upload calls = %d, want 1", len(u.calls))
			}
			noAgentTemps(t, localRoot)
		})
	}
}
