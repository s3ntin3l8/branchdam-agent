package ingest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
)

func TestFrameSetContract(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "branchdam", "testdata", "contract", "frame_set_paths.json"))
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		SourceFolder string `json:"sourceFolder"`
		FileName     string `json:"fileName"`
		CameraModel  string `json:"cameraModel"`
		CapturedAt   int64  `json:"capturedAt"`
		Template     string `json:"template"`
		Expected     string `json:"expected"`
	}
	if err := json.Unmarshal(b, &cases); err != nil {
		t.Fatal(err)
	}
	if len(cases) == 0 {
		t.Fatal("no cases in frame_set_paths.json")
	}
	for _, c := range cases {
		got := RenderPath(c.Template, TemplateVars{
			CapturedAt:   time.Unix(c.CapturedAt, 0),
			CameraModel:  c.CameraModel,
			OriginalName: c.FileName,
			SourceFolder: c.SourceFolder,
		})
		if got != c.Expected {
			t.Errorf("RenderPath(%q, %s/%s) = %q, want %q", c.Template, c.SourceFolder, c.FileName, got, c.Expected)
		}
	}
}

const (
	frameTemplate = "{yyyy}/{yyyy}-{mm}-{dd}/{original_name}"
	djiFile       = "DCIM/DJI_001/DJI_20260829_0011_D.JPG"
	panoFile      = "DCIM/PANORAMA/001_0023/PANO_0001.JPG"
)

var frameTime = time.Date(2026, 8, 29, 12, 0, 0, 0, time.UTC)

// frameCard writes each name (slash-separated) under a new card root, with
// content of its own so no two files can pass as already ingested.
func frameCard(t *testing.T, mtime time.Time, names ...string) string {
	t.Helper()
	card := filepath.Join(t.TempDir(), "card")
	for _, name := range names {
		writeUploadCardFile(t, card, filepath.FromSlash(name), "bytes of "+name, mtime)
	}
	return card
}

// treeFiles lists the files under root, slash-separated and sorted.
func treeFiles(t *testing.T, root string) []string {
	t.Helper()
	var files []string
	err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(root, p)
		files = append(files, filepath.ToSlash(rel))
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(files)
	return files
}

var frameCardNames = []string{
	djiFile,
	"DCIM/Timelapse/001_0189/TIMELAPSE_0001.JPG",
	"DCIM/Timelapse/001_0189/TIMELAPSE_0002.JPG",
	"DCIM/Timelapse/001_0189/TIMELAPSE_0003.JPG",
	"DCIM/Timelapse/001_0190/TIMELAPSE_0001.JPG",
	"DCIM/Timelapse/001_0190/TIMELAPSE_0002.JPG",
}

var frameCardPaths = []string{
	"2026/2026-08-29/DJI_20260829_0011_D.JPG",
	"2026/2026-08-29/timelapse_unknown_camera_001_0189/TIMELAPSE_0001.JPG",
	"2026/2026-08-29/timelapse_unknown_camera_001_0189/TIMELAPSE_0002.JPG",
	"2026/2026-08-29/timelapse_unknown_camera_001_0189/TIMELAPSE_0003.JPG",
	"2026/2026-08-29/timelapse_unknown_camera_001_0190/TIMELAPSE_0001.JPG",
	"2026/2026-08-29/timelapse_unknown_camera_001_0190/TIMELAPSE_0002.JPG",
}

func dualWriteEngine(t *testing.T, client nodeCreator) (e *Engine, archive, local string) {
	t.Helper()
	dir := t.TempDir()
	archive, local = filepath.Join(dir, "archive"), filepath.Join(dir, "local")
	e = newTestEngine(t, client, archive, local)
	e.Ingest.PathTemplate = frameTemplate
	return e, archive, local
}

func TestIngestKeepsFrameSetFolders(t *testing.T) {
	client := &fakeClient{}
	e, archive, local := dualWriteEngine(t, client)
	for _, f := range ingestOne(t, e, frameCard(t, frameTime, frameCardNames...)) {
		if f.Err != nil || f.Skipped {
			t.Fatalf("%s: err=%v skip=%q", f.SourcePath, f.Err, f.SkipReason)
		}
	}
	for _, root := range []string{archive, local} {
		if got := treeFiles(t, root); !slices.Equal(got, frameCardPaths) {
			t.Errorf("%s = %v, want %v", root, got, frameCardPaths)
		}
	}
	var registered []string
	for _, c := range client.calls {
		registered = append(registered, c.FilePath)
	}
	slices.Sort(registered)
	var want []string
	for _, p := range frameCardPaths {
		want = append(want, "/storage/archive/"+p)
	}
	if !slices.Equal(registered, want) {
		t.Errorf("EVENT_NODE_CREATED paths = %v, want %v", registered, want)
	}
}

// serverRender answers an upload the way the server names it.
func serverRender(at time.Time) func(branchdam.UploadOptions) string {
	return func(o branchdam.UploadOptions) string {
		return RenderPath(frameTemplate, TemplateVars{CapturedAt: at, OriginalName: o.Filename, SourceFolder: o.SourceFolder})
	}
}

func TestUploadSendsSourceFolderAndKeepsFrameSetFolders(t *testing.T) {
	local := filepath.Join(t.TempDir(), "local")
	u := &recordingUploader{relPath: serverRender(frameTime)}
	e := newUploadEngine(u, local)
	e.Ingest.PathTemplate = frameTemplate
	for _, f := range ingestOne(t, e, frameCard(t, frameTime, frameCardNames...)) {
		if f.Err != nil {
			t.Fatalf("%s: %v", f.SourcePath, f.Err)
		}
	}
	var folders []string
	for _, c := range u.calls {
		folders = append(folders, c.SourceFolder)
	}
	slices.Sort(folders)
	if want := []string{"001_0189", "001_0189", "001_0189", "001_0190", "001_0190", "DJI_001"}; !slices.Equal(folders, want) {
		t.Errorf("sourceFolder sent = %v, want %v", folders, want)
	}
	if got := treeFiles(t, local); !slices.Equal(got, frameCardPaths) {
		t.Errorf("local = %v, want %v", got, frameCardPaths)
	}
}

func TestImportFromSetFolderMatchesFullCard(t *testing.T) {
	card := frameCard(t, frameTime, panoFile, "DCIM/PANORAMA/001_0023/PANO_0002.JPG")
	full, _, fullLocal := dualWriteEngine(t, &fakeClient{})
	ingestOne(t, full, card)
	one, _, oneLocal := dualWriteEngine(t, &fakeClient{})
	ingestOne(t, one, filepath.Join(card, "DCIM", "PANORAMA", "001_0023"))

	want := []string{
		"2026/2026-08-29/panorama_unknown_camera_001_0023/PANO_0001.JPG",
		"2026/2026-08-29/panorama_unknown_camera_001_0023/PANO_0002.JPG",
	}
	for _, root := range []string{fullLocal, oneLocal} {
		if got := treeFiles(t, root); !slices.Equal(got, want) {
			t.Errorf("%s = %v, want %v", root, got, want)
		}
	}
}

// midnightCard holds one set whose second frame is from the next month.
func midnightCard(t *testing.T) string {
	t.Helper()
	card := frameCard(t, time.Date(2026, 8, 31, 23, 59, 0, 0, time.UTC), "DCIM/Timelapse/001_0189/TIMELAPSE_0001.JPG")
	writeUploadCardFile(t, card, filepath.FromSlash("DCIM/Timelapse/001_0189/TIMELAPSE_0002.JPG"), "second",
		time.Date(2026, 9, 1, 0, 1, 0, 0, time.UTC))
	return card
}

var midnightPaths = []string{
	"2026/2026-08-31/timelapse_unknown_camera_001_0189/TIMELAPSE_0001.JPG",
	"2026/2026-08-31/timelapse_unknown_camera_001_0189/TIMELAPSE_0002.JPG",
}

func TestFrameSetStaysTogetherAcrossMidnight(t *testing.T) {
	t.Run("dual write", func(t *testing.T) {
		e, _, local := dualWriteEngine(t, &fakeClient{})
		ingestOne(t, e, midnightCard(t))
		if got := treeFiles(t, local); !slices.Equal(got, midnightPaths) {
			t.Errorf("local = %v, want %v", got, midnightPaths)
		}
	})

	t.Run("deferred upload", func(t *testing.T) {
		store, _ := openUploadQueue(t)
		local := filepath.Join(t.TempDir(), "local")
		e := meteredQueueEngine(t, local, store)
		e.Ingest.PathTemplate = frameTemplate
		ingestOne(t, e, midnightCard(t))
		if got := treeFiles(t, local); !slices.Equal(got, midnightPaths) {
			t.Fatalf("local = %v, want %v", got, midnightPaths)
		}
		client := &drainUploadClient{relPath: serverRender(time.Date(2026, 8, 31, 12, 0, 0, 0, time.UTC))}
		if _, err := Drain(context.Background(), client, store, "agent-1", nil); err != nil {
			t.Fatal(err)
		}
		if len(client.uploads) != 2 {
			t.Fatalf("uploads = %d, want 2", len(client.uploads))
		}
		for _, o := range client.uploads {
			if o.SourceFolder != "001_0189" {
				t.Errorf("drained sourceFolder = %q", o.SourceFolder)
			}
		}
	})

	// The server already had the set under an earlier date, then went away:
	// the held frame joins the first one there.
	t.Run("server placed the set elsewhere", func(t *testing.T) {
		local := filepath.Join(t.TempDir(), "local")
		u := &recordingUploader{relPath: serverRender(time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC))}
		u.beforeRead = func(branchdam.UploadOptions) {
			if len(u.calls) == 1 {
				u.err = &net.OpError{Op: "dial", Err: errors.New("refused")}
			}
		}
		e := newUploadEngine(u, local)
		e.Ingest.PathTemplate = frameTemplate
		ingestOne(t, e, midnightCard(t))
		want := []string{
			"2026/2026-07-01/timelapse_unknown_camera_001_0189/TIMELAPSE_0001.JPG",
			"2026/2026-07-01/timelapse_unknown_camera_001_0189/TIMELAPSE_0002.JPG",
		}
		if got := treeFiles(t, local); !slices.Equal(got, want) {
			t.Errorf("local = %v, want %v", got, want)
		}
	})

	t.Run("offline, resumed", func(t *testing.T) {
		store, _ := openUploadQueue(t)
		e, _, local := dualWriteEngine(t, &fakeClient{})
		n := 0
		e.NewNodeUUID = func() (string, error) { n++; return fmt.Sprintf("uuid-%d", n), nil }
		e.Queue = store
		e.Tier0ContainerRoot = "/storage/field"
		e.ArchiveReachable = func(context.Context, string) bool { return false }

		card := midnightCard(t)
		second := filepath.Join(card, "DCIM", "Timelapse", "001_0189", "TIMELAPSE_0002.JPG")
		held := filepath.Join(t.TempDir(), "held")
		if err := os.Rename(second, held); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if _, err := e.IngestCardOffline(context.Background(), filepath.Join(card, "DCIM", "Timelapse")); err != nil {
				t.Fatal(err)
			}
			// The second pass resumes frame 1 from its row and finds frame 2.
			if err := os.Rename(held, second); err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Fatal(err)
			}
		}
		if got := treeFiles(t, local); !slices.Equal(got, midnightPaths) {
			t.Errorf("local = %v, want %v", got, midnightPaths)
		}
	})
}

// A camera that reuses a folder number: the clashing names are suffixed inside
// the set folder, not moved out of it.
func TestFrameCollisionStaysInSetFolder(t *testing.T) {
	const name = "DCIM/Timelapse/001_0189/TIMELAPSE_0001.JPG"
	for _, mode := range []string{"dual write", "deferred upload"} {
		t.Run(mode, func(t *testing.T) {
			var e *Engine
			var local string
			if mode == "dual write" {
				e, _, local = dualWriteEngine(t, &fakeClient{})
			} else {
				store, _ := openUploadQueue(t)
				local = filepath.Join(t.TempDir(), "local")
				e = meteredQueueEngine(t, local, store)
				e.Ingest.PathTemplate = frameTemplate
			}
			ingestOne(t, e, frameCard(t, frameTime, name))
			card := frameCard(t, frameTime)
			writeUploadCardFile(t, card, filepath.FromSlash(name), "another set entirely", frameTime)
			ingestOne(t, e, card)

			want := []string{
				"2026/2026-08-29/timelapse_unknown_camera_001_0189/TIMELAPSE_0001.JPG",
				"2026/2026-08-29/timelapse_unknown_camera_001_0189/TIMELAPSE_0001_2.JPG",
			}
			if got := treeFiles(t, local); !slices.Equal(got, want) {
				t.Errorf("local = %v, want %v", got, want)
			}
		})
	}
}

func TestSourceFolderName(t *testing.T) {
	root := string(filepath.Separator)
	for path, want := range map[string]string{
		filepath.Join(root, "card", "001_0023", "PANO_0001.JPG"): "001_0023",
		filepath.Join(root, "PANO_0001.JPG"):                     "",
		filepath.Join(root, "bad\nname", "PANO_0001.JPG"):        "",
	} {
		if got := sourceFolderName(path); got != want {
			t.Errorf("sourceFolderName(%q) = %q, want %q", path, got, want)
		}
	}
	t.Chdir(t.TempDir())
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if got := sourceFolderName("PANO_0001.JPG"); got != filepath.Base(cwd) {
		t.Errorf("relative path: %q, want %q", got, filepath.Base(cwd))
	}
}

func TestFrameSetMediaTypeFolder(t *testing.T) {
	exif := &ExifResult{CameraModel: "DJI-Pocket-3"}
	tlVars := (&Engine{}).buildTemplateVars(exif, filepath.FromSlash("/card/DCIM/001_0189/TIMELAPSE_0001.JPG"), frameTime)
	panoVars := (&Engine{}).buildTemplateVars(exif, filepath.FromSlash("/card/DCIM/001_0023/PANO_0001.JPG"), frameTime)

	for _, tc := range []struct {
		name string
		tpl  string
		vars TemplateVars
		want string
	}{
		{
			name: "timelapse under media_type folder",
			tpl:  "{yyyy}/{mm}/{media_type}/{original_name}",
			vars: tlVars,
			want: "2026/08/timelapse/DJI-Pocket-3_001_0189/TIMELAPSE_0001.JPG",
		},
		{
			name: "panorama under media_type folder",
			tpl:  "{media_type}/{original_name}",
			vars: panoVars,
			want: "panorama/DJI-Pocket-3_001_0023/PANO_0001.JPG",
		},
		{
			name: "timelapse with mixed media_type segment",
			tpl:  "{yyyy}-{media_type}/{original_name}",
			vars: tlVars,
			want: "2026-timelapse/timelapse_DJI-Pocket-3_001_0189/TIMELAPSE_0001.JPG",
		},
		{
			name: "panorama without media_type",
			tpl:  "{yyyy}/{mm}/{original_name}",
			vars: panoVars,
			want: "2026/08/panorama_DJI-Pocket-3_001_0023/PANO_0001.JPG",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := RenderPath(tc.tpl, tc.vars); got != tc.want {
				t.Errorf("RenderPath(%q) = %q, want %q", tc.tpl, got, tc.want)
			}
		})
	}

	// Second frame of the same set (even across midnight) lands in the same unprefixed folder.
	e, _, local := dualWriteEngine(t, &fakeClient{})
	e.Ingest.PathTemplate = "{yyyy}/{yyyy}-{mm}-{dd}/{media_type}/{original_name}"
	ingestOne(t, e, midnightCard(t))
	want := []string{
		"2026/2026-08-31/timelapse/unknown_camera_001_0189/TIMELAPSE_0001.JPG",
		"2026/2026-08-31/timelapse/unknown_camera_001_0189/TIMELAPSE_0002.JPG",
	}
	if got := treeFiles(t, local); !slices.Equal(got, want) {
		t.Errorf("local = %v, want %v", got, want)
	}
}

func TestFrameSetRecallUnprefixed(t *testing.T) {
	const tpl = "{yyyy}/{mm}/{media_type}/{original_name}"
	frames := make(frameSets)
	frames.recall(
		filepath.FromSlash("/card/DCIM/Timelapse/001_0189/TIMELAPSE_0001.JPG"),
		filepath.FromSlash("2026/08/timelapse/DJI-Pocket-3_001_0189"),
	)
	// Reject wrong-kind prefix even under this kind's ancestor.
	frames.recall(
		filepath.FromSlash("/card/DCIM/Timelapse/001_0190/TIMELAPSE_0001.JPG"),
		filepath.FromSlash("2026/08/timelapse/panorama_DJI-Pocket-3_001_0190"), // pragma: allowlist secret
	)
	if len(frames) != 1 {
		t.Fatalf("frames len = %d, want 1 (wrong-kind prefix should be rejected)", len(frames))
	}

	vars := TemplateVars{
		CapturedAt:   time.Date(2026, 9, 1, 0, 1, 0, 0, time.UTC),
		CameraModel:  "DJI-Pocket-3",
		MediaType:    "timelapse",
		OriginalName: "TIMELAPSE_0002.JPG",
		SourceFolder: "001_0189",
	}
	frames.pin(tpl, &vars)
	if got, want := RenderPath(tpl, vars), "2026/08/timelapse/DJI-Pocket-3_001_0189/TIMELAPSE_0002.JPG"; got != want {
		t.Errorf("RenderPath after recall = %q, want %q", got, want)
	}

	// A panorama sharing the same 001_0189 folder number does not collide with the recalled timelapse set.
	panoVars := TemplateVars{
		CapturedAt:   time.Date(2026, 9, 1, 0, 1, 0, 0, time.UTC),
		CameraModel:  "DJI-Pocket-3",
		MediaType:    "panorama",
		OriginalName: "PANO_0001.JPG",
		SourceFolder: "001_0189",
	}
	frames.pin(tpl, &panoVars)
	if got, want := RenderPath(tpl, panoVars), "2026/09/panorama/DJI-Pocket-3_001_0189/PANO_0001.JPG"; got != want {
		t.Errorf("RenderPath for panorama sharing folder = %q, want %q", got, want)
	}
}

func TestFrameSetSameFolderNumberDifferentKinds(t *testing.T) {
	e, _, local := dualWriteEngine(t, &fakeClient{})
	e.Ingest.PathTemplate = "{yyyy}/{mm}/{media_type}/{original_name}"
	card := frameCard(t, frameTime,
		"DCIM/Timelapse/001_0189/TIMELAPSE_0001.JPG",
		"DCIM/PANORAMA/001_0189/PANO_0001.JPG",
	)
	for _, f := range ingestOne(t, e, card) {
		if f.Err != nil || f.Skipped {
			t.Fatalf("%s: err=%v skip=%q", f.SourcePath, f.Err, f.SkipReason)
		}
	}
	want := []string{
		"2026/08/panorama/unknown_camera_001_0189/PANO_0001.JPG",
		"2026/08/timelapse/unknown_camera_001_0189/TIMELAPSE_0001.JPG",
	}
	if got := treeFiles(t, local); !slices.Equal(got, want) {
		t.Errorf("local = %v, want %v", got, want)
	}
}

func TestFrameSetMediaTypeNonStillExtensions(t *testing.T) {
	const tpl = "{yyyy}/{mm}/{media_type}/{original_name}"
	exif := &ExifResult{CameraModel: "DJI-Pocket-3"}

	for _, tc := range []struct {
		name     string
		file     string
		wantVars string
		wantNil  string
	}{
		{
			name:     "mp4 timelapse",
			file:     "TIMELAPSE_0001.MP4",
			wantVars: "2026/08/video/DJI-Pocket-3_001_0189/TIMELAPSE_0001.MP4",
			wantNil:  "2026/08/other/DJI-Pocket-3_001_0189/TIMELAPSE_0001.MP4",
		},
		{
			name:     "cr3 timelapse",
			file:     "TIMELAPSE_0001.CR3",
			wantVars: "2026/08/photo/DJI-Pocket-3_001_0189/TIMELAPSE_0001.CR3",
			wantNil:  "2026/08/other/DJI-Pocket-3_001_0189/TIMELAPSE_0001.CR3",
		},
		{
			name:     "xmp orphan timelapse",
			file:     "TIMELAPSE_0001.XMP",
			wantVars: "2026/08/other/DJI-Pocket-3_001_0189/TIMELAPSE_0001.XMP",
			wantNil:  "2026/08/other/DJI-Pocket-3_001_0189/TIMELAPSE_0001.XMP",
		},
		{
			name:     "dng timelapse",
			file:     "TIMELAPSE_0001.dng",
			wantVars: "2026/08/timelapse/DJI-Pocket-3_001_0189/TIMELAPSE_0001.dng",
			wantNil:  "2026/08/timelapse/DJI-Pocket-3_001_0189/TIMELAPSE_0001.dng",
		},
		{
			name:     "jpeg panorama",
			file:     "PANO_0001.jpeg",
			wantVars: "2026/08/panorama/DJI-Pocket-3_001_0189/PANO_0001.jpeg",
			wantNil:  "2026/08/panorama/DJI-Pocket-3_001_0189/PANO_0001.jpeg",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vars := (&Engine{}).buildTemplateVars(exif, filepath.FromSlash("/card/DCIM/001_0189/"+tc.file), frameTime)
			if got := RenderPath(tpl, vars); got != tc.wantVars {
				t.Errorf("buildTemplateVars+RenderPath = %q, want %q", got, tc.wantVars)
			}
			emptyType := TemplateVars{
				CapturedAt:   frameTime,
				CameraModel:  "DJI-Pocket-3",
				OriginalName: tc.file,
				SourceFolder: "001_0189",
			}
			if got := RenderPath(tpl, emptyType); got != tc.wantNil {
				t.Errorf("RenderPath(empty MediaType) = %q, want %q", got, tc.wantNil)
			}
		})
	}
}
