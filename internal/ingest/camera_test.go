package ingest

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
)

// fakeExiftoolEnv turns this test binary into a stand-in exiftool that
// prints the variable's value, so metadata entry-point tests also run where
// exiftool is not installed.
const fakeExiftoolEnv = "BRANCHDAM_TEST_FAKE_EXIFTOOL"

func TestMain(m *testing.M) {
	if out := os.Getenv(fakeExiftoolEnv); out != "" {
		fmt.Print(out)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func useFakeExiftool(t *testing.T, e *Engine, output string) {
	t.Helper()
	t.Setenv(fakeExiftoolEnv, output)
	e.Exiftool = &Exiftool{path: os.Args[0]}
}

const (
	neo2Row     = `[{"QuickTime:Encoder":"DJI NEO2"}]`
	neo2LensRow = `[{"QuickTime:Encoder":"DJI NEO2","EXIF:LensModel":"24mm f/2.8"}]`
)

func TestCameraMakeModel(t *testing.T) {
	cases := []struct {
		name                string
		row                 map[string]any
		wantMake, wantModel string
	}{
		{"DJI encoder only", map[string]any{"QuickTime:Encoder": " DJI OsmoAction4 "}, "DJI", "OsmoAction4"},
		{"EXIF:Model wins over the encoder", map[string]any{"EXIF:Model": "FC3582", "QuickTime:Encoder": "DJI NEO2"}, "", "FC3582"},
		{"same make takes the encoder model", map[string]any{"EXIF:Make": "dji", "QuickTime:Encoder": "DJI NEO2"}, "dji", "NEO2"},
		{"another make does not", map[string]any{"EXIF:Make": "Sony", "QuickTime:Encoder": "DJI NEO2"}, "Sony", ""},
		{"later source", map[string]any{"QuickTime:AndroidModel": "Pixel 8"}, "", "Pixel 8"},
		{"non-DJI encoder", map[string]any{"QuickTime:Encoder": "Lavf60.3.100"}, "", ""},
		{"bare DJI", map[string]any{"QuickTime:Encoder": "DJI "}, "", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			mk, md := cameraMakeModel(c.row)
			if mk != c.wantMake || md != c.wantModel {
				t.Errorf("cameraMakeModel() = %q, %q; want %q, %q", mk, md, c.wantMake, c.wantModel)
			}
		})
	}
}

func TestExifReadsDJIEncoderWithRealExiftool(t *testing.T) {
	bin := requireExiftool(t)
	path := filepath.Join(t.TempDir(), "a.mp4")
	if err := os.WriteFile(path, []byte("\x00\x00\x00\x14ftypisom\x00\x00\x02\x00isom\x00\x00\x00\x08moov"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(bin, "-overwrite_original", "-ItemList:Encoder=DJI NEO2", path).CombinedOutput(); err != nil {
		t.Fatalf("write tag: %v: %s", err, out)
	}
	e := NewExiftoolAt(bin)
	defer e.Close()
	res, err := e.Exif(context.Background(), path)
	if err != nil {
		t.Fatalf("Exif: %v", err)
	}
	if res.CameraMake != "DJI" {
		t.Errorf("CameraMake = %q, want DJI", res.CameraMake)
	}
	if res.CameraModel != "NEO2" {
		t.Errorf("CameraModel = %q, want NEO2", res.CameraModel)
	}
}

// writeMasterAndSidecar writes the two card files with mtimes on different
// days, so they share a directory only if the sidecar takes the master's.
func writeMasterAndSidecar(t *testing.T, card, master, sidecar string) {
	t.Helper()
	writeUploadCardFile(t, card, master, "video "+master, time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC))
	writeUploadCardFile(t, card, sidecar, "sidecar "+sidecar, time.Date(2026, 3, 20, 12, 0, 0, 0, time.UTC))
}

// cardModes runs a card through copy-to-archive and offline mode and returns
// each source file's local copy by base name.
var cardModes = []struct {
	name   string
	ingest func(t *testing.T, card string, setup func(*Engine)) map[string]string
}{
	{"copy-to-archive", func(t *testing.T, card string, setup func(*Engine)) map[string]string {
		e := newTestEngine(t, &fakeClient{}, t.TempDir(), t.TempDir())
		e.Ingest.PathTemplate = DefaultPathTemplate
		setup(e)
		res, err := e.IngestCard(context.Background(), card)
		if err != nil {
			t.Fatalf("IngestCard: %v", err)
		}
		paths := map[string]string{}
		for _, f := range res.Files {
			if f.Err != nil {
				t.Fatalf("%s: %v", f.SourcePath, f.Err)
			}
			localRel := relTo(t, e.Ingest.LocalEditRoot, f.LocalPath)
			if archiveRel := relTo(t, e.Ingest.ArchiveRoot, f.ArchivePath); archiveRel != localRel {
				t.Errorf("%s: archive path %q differs from local path %q", f.SourcePath, archiveRel, localRel)
			}
			paths[filepath.Base(f.SourcePath)] = localRel
		}
		return paths
	}},
	{"offline", func(t *testing.T, card string, setup func(*Engine)) map[string]string {
		e := newOfflineTestEngine(t, &fakeClient{}, t.TempDir(), t.TempDir(), "/storage/tier0", openStoreT(t))
		e.Ingest.PathTemplate = DefaultPathTemplate
		n := 0
		e.NewNodeUUID = func() (string, error) { n++; return fmt.Sprintf("node-%d", n), nil }
		setup(e)
		res, err := e.IngestCardOffline(context.Background(), card)
		if err != nil {
			t.Fatalf("IngestCardOffline: %v", err)
		}
		paths := map[string]string{}
		for _, f := range res.Files {
			if f.Err != nil {
				t.Fatalf("%s: %v", f.SourcePath, f.Err)
			}
			paths[filepath.Base(f.SourcePath)] = relTo(t, e.Ingest.LocalEditRoot, f.LocalPath)
		}
		return paths
	}},
}

func relTo(t *testing.T, root, path string) string {
	t.Helper()
	rel, err := filepath.Rel(root, path)
	if err != nil {
		t.Fatal(err)
	}
	return filepath.ToSlash(rel)
}

func TestSidecarLandsWithItsMaster(t *testing.T) {
	cases := []struct {
		name, master, sidecar, exif, template, dir string
	}{
		{"camera from exiftool", "DJI_0001.MP4", "DJI_0001.SRT", neo2Row, DefaultPathTemplate, "2026/2026-03-10_NEO2/"},
		{"no exiftool", "DJI_0001.MP4", "DJI_0001.SRT", "", DefaultPathTemplate, "2026/2026-03-10_unknown_camera/"},
		{"sidecar sorts first", "IMG_0001.mov", "IMG_0001.XMP", neo2Row, DefaultPathTemplate, "2026/2026-03-10_NEO2/"},
		{"camera make from encoder", "DJI_0001.MP4", "DJI_0001.SRT", neo2Row, "{camera_make}/{original_name}", "DJI/"},
		{"media type and lens", "DJI_0001.MP4", "DJI_0001.SRT", neo2LensRow, "{media_type}/{lens_model}/{ext}/{original_name}", "video/24mm f_2.8/MP4/"},
	}
	for _, mode := range cardModes {
		for _, c := range cases {
			t.Run(mode.name+"/"+c.name, func(t *testing.T) {
				card := t.TempDir()
				writeMasterAndSidecar(t, card, c.master, c.sidecar)
				got := mode.ingest(t, card, func(e *Engine) {
					e.Ingest.PathTemplate = c.template
					if c.exif != "" {
						useFakeExiftool(t, e, c.exif)
					}
				})
				for _, name := range []string{c.master, c.sidecar} {
					if got[name] != c.dir+name {
						t.Errorf("%s placed at %q, want %q", name, got[name], c.dir+name)
					}
				}
			})
		}
	}
}

func TestAudioCardIngest(t *testing.T) {
	const stem = "DJI_20260814061618_0027_D"
	type cardFile struct {
		name, dir string
		day       int
		event     bool
	}
	cases := []struct {
		name  string
		files []cardFile
	}{
		{"paired AAC", []cardFile{
			{stem + ".MP4", "video/2026-08-14", 14, true},
			{stem + ".AAC", "video/2026-08-14", 15, true},
			{stem + ".AAC.xmp", "video/2026-08-14", 15, false},
		}},
		{"standalone WAV", []cardFile{{"recording.WAV", "audio/2026-08-15", 15, true}}},
		{"AAC beside a photo", []cardFile{
			{"IMG.JPG", "photo/2026-08-14", 14, true},
			{"IMG.AAC", "audio/2026-08-15", 15, true},
		}},
	}
	for _, mode := range cardModes {
		for _, c := range cases {
			t.Run(mode.name+"/"+c.name, func(t *testing.T) {
				card := t.TempDir()
				for _, f := range c.files {
					writeUploadCardFile(t, card, f.name, f.name, time.Date(2026, 8, f.day, 12, 0, 0, 0, time.UTC))
				}
				client := &fakeClient{}
				paths := mode.ingest(t, card, func(e *Engine) {
					e.Client = client
					e.Ingest.PathTemplate = "{media_type}/{yyyy}-{mm}-{dd}/{original_name}"
				})
				events := make(map[string]int)
				for _, payload := range client.calls {
					events[payload.FileName]++
				}
				for _, f := range c.files {
					if got, want := paths[f.name], f.dir+"/"+f.name; got != want {
						t.Errorf("%s placed at %q, want %q", f.name, got, want)
					}
					if count := events[f.name]; count > 1 || (count == 1) != f.event {
						t.Errorf("%s submitted %d node-created events, want event: %t", f.name, count, f.event)
					}
				}
			})
		}
	}
}

// A run interrupted between a master and its sidecar resumes the master
// from queue.db. The sidecar follows the recorded directory even if the
// same template would render it differently after an agent upgrade.
func TestOfflineResumedMasterStillPlacesNewSidecar(t *testing.T) {
	card, local := t.TempDir(), t.TempDir()
	e := newOfflineTestEngine(t, &fakeClient{}, t.TempDir(), local, "/storage/tier0", openStoreT(t))
	e.Ingest.PathTemplate = "2026-03-10_NEO2/{original_name}"
	n := 0
	e.NewNodeUUID = func() (string, error) { n++; return fmt.Sprintf("node-%d", n), nil }
	useFakeExiftool(t, e, neo2LensRow)
	writeUploadCardFile(t, card, "DJI_0001.MP4", "video", time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC))
	if _, err := e.IngestCardOffline(context.Background(), card); err != nil {
		t.Fatalf("first run: %v", err)
	}
	e.Ingest.PathTemplate = "{yyyy}-{mm}-{dd}_{camera_model}/{media_type}/{lens_model}/{original_name}"
	writeUploadCardFile(t, card, "DJI_0001.SRT", "telemetry", time.Date(2026, 3, 20, 12, 0, 0, 0, time.UTC))
	res, err := e.IngestCardOffline(context.Background(), card)
	if err != nil {
		t.Fatalf("second run: %v", err)
	}
	if len(res.Files) != 2 || !res.Files[0].AlreadyQueued || res.Files[1].Err != nil {
		t.Fatalf("unexpected results: %+v", res.Files)
	}
	if got, want := relTo(t, local, res.Files[1].LocalPath), "2026-03-10_NEO2/DJI_0001.SRT"; got != want {
		t.Errorf("sidecar placed at %q, want %q", got, want)
	}
}

func TestOfflineResumedVideoStillPlacesNewAAC(t *testing.T) {
	card, local := t.TempDir(), t.TempDir()
	client := &fakeClient{}
	e := newOfflineTestEngine(t, client, t.TempDir(), local, "/storage/tier0", openStoreT(t))
	e.Ingest.PathTemplate = "{media_type}/{yyyy}-{mm}-{dd}/{original_name}"
	n := 0
	e.NewNodeUUID = func() (string, error) { n++; return fmt.Sprintf("node-%d", n), nil }
	writeUploadCardFile(t, card, "DJI_0001.MP4", "video", time.Date(2026, 8, 14, 12, 0, 0, 0, time.UTC))
	first, err := e.IngestCardOffline(t.Context(), card)
	if err != nil || len(first.Files) != 1 || !first.Files[0].SubmittedInline {
		t.Fatalf("first run: %+v, %v", first, err)
	}
	e.Ingest.PathTemplate = "new/{media_type}/{original_name}"
	writeUploadCardFile(t, card, "DJI_0001.AAC", "audio", time.Date(2026, 8, 15, 12, 0, 0, 0, time.UTC))
	res, err := e.IngestCardOffline(t.Context(), card)
	if err != nil || len(res.Files) != 2 || !res.Files[0].AlreadyQueued || !res.Files[1].SubmittedInline {
		t.Fatalf("second run: %+v, %v", res, err)
	}
	if got, want := relTo(t, local, res.Files[1].LocalPath), "video/2026-08-14/DJI_0001.AAC"; got != want {
		t.Errorf("AAC placed at %q, want %q", got, want)
	}
	if len(client.calls) != 2 || client.calls[1].FileName != "DJI_0001.AAC" {
		t.Errorf("expected a single new event for the AAC: %+v", client.calls)
	}
}

func TestUploadSendsEncoderCameraModel(t *testing.T) {
	cases := []struct{ name, exif, want string }{
		{"encoder", neo2Row, "NEO2"},
		{"rejected characters", `[{"QuickTime:Encoder":"DJI a/b\\c..d"}]`, "a_b_c_d"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			card, local := t.TempDir(), t.TempDir()
			writeMasterAndSidecar(t, card, "DJI_0001.MP4", "DJI_0001.SRT")
			u := &recordingUploader{relPath: func(o branchdam.UploadOptions) string {
				return "2026/" + o.CameraModel + "/" + o.Filename
			}}
			e := newUploadEngine(u, local)
			useFakeExiftool(t, e, c.exif)
			res, err := e.IngestCard(context.Background(), card)
			if err != nil {
				t.Fatalf("IngestCard: %v", err)
			}
			if len(u.calls) != 2 {
				t.Fatalf("upload calls = %d, want 2", len(u.calls))
			}
			for _, call := range u.calls {
				if call.CameraModel != c.want {
					t.Errorf("%s: CameraModel = %q, want %q", call.Filename, call.CameraModel, c.want)
				}
			}
			for _, f := range res.Files {
				want := "2026/" + c.want + "/" + filepath.Base(f.SourcePath)
				if f.Err != nil || relTo(t, local, f.LocalPath) != want {
					t.Errorf("%s: LocalPath = %q, err %v; want %q", f.SourcePath, f.LocalPath, f.Err, want)
				}
			}
		})
	}
}

func TestUploadPlacesLocalCopiesUnderCameraMake(t *testing.T) {
	for _, deferred := range []bool{false, true} {
		name := "without server relativePath"
		if deferred {
			name = "deferred"
		}
		t.Run(name, func(t *testing.T) {
			card, local := t.TempDir(), t.TempDir()
			const master, sidecar = "DJI_0001.MP4", "DJI_0001.SRT"
			writeMasterAndSidecar(t, card, master, sidecar)
			u := &recordingUploader{relPath: func(branchdam.UploadOptions) string { return "" }}
			e := newUploadEngine(u, local)
			e.Ingest.PathTemplate = "{camera_make}/{original_name}"
			e.Ingest.PauseUploadOnMetered = deferred
			e.IsMetered = func() (bool, error) { return deferred, nil }
			useFakeExiftool(t, e, neo2Row)

			res, err := e.IngestCard(context.Background(), card)
			if err != nil {
				t.Fatalf("IngestCard: %v", err)
			}
			if len(res.Files) != 2 {
				t.Fatalf("ingest results = %d, want 2", len(res.Files))
			}
			for _, f := range res.Files {
				want := filepath.Join(local, "DJI", filepath.Base(f.SourcePath))
				if f.Err != nil || f.LocalPath != want || f.Deferred != deferred {
					t.Errorf("%s: LocalPath = %q, Deferred = %v, err = %v; want %q, Deferred = %v", f.SourcePath, f.LocalPath, f.Deferred, f.Err, want, deferred)
				}
				if _, err := os.Stat(want); err != nil {
					t.Error(err)
				}
			}
		})
	}
}

// A tag value reaches the X-Camera-Model header, where a control character
// would fail the request.
func TestUploadCameraModelIsHeaderSafe(t *testing.T) {
	for in, want := range map[string]string{
		"NEO2":                  "NEO2",
		"Osmo Action 4":         "Osmo Action 4",
		"a/b\\c..d":             "a_b_c_d",
		"a\r\nX-Evil: 1":        "a__X-Evil: 1",
		"a\tb\x00c\x7fd\u0085e": "a_b_c_d_e",
	} {
		if got := uploadCameraModel(in); got != want {
			t.Errorf("uploadCameraModel(%q) = %q, want %q", in, got, want)
		}
	}
}
