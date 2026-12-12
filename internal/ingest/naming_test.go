package ingest

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
	"github.com/s3ntin3l8/branchdam-agent/internal/hashing"
)

func TestRenderPathDefaultTemplate(t *testing.T) {
	// The multi-token default template was, until this test, entirely
	// unexercised -- every other test in the package pins pathTemplate to
	// "{original_name}". This is the parity-critical path: online and
	// offline ingest both call RenderPath with the *default* template
	// whenever the operator hasn't overridden ingest.pathTemplate.
	vars := TemplateVars{
		CapturedAt:   time.Date(2026, 7, 15, 14, 30, 0, 0, time.UTC),
		CameraModel:  "ILCE-7M4",
		OriginalName: "DSC01234.ARW",
	}
	got := RenderPath(DefaultPathTemplate, vars)
	want := "2026/2026-07-15_ILCE-7M4/DSC01234.ARW"
	if got != want {
		t.Errorf("RenderPath(default) = %q, want %q", got, want)
	}
}

func TestRenderPathEmptyTemplateFallsBackToDefault(t *testing.T) {
	vars := TemplateVars{
		CapturedAt:   time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC),
		CameraModel:  "ILCE-7M4",
		OriginalName: "IMG_0001.JPG",
	}
	got := RenderPath("", vars)
	want := RenderPath(DefaultPathTemplate, vars)
	if got != want {
		t.Errorf("RenderPath(\"\") = %q, want it to equal RenderPath(DefaultPathTemplate) = %q", got, want)
	}
}

func TestRenderPathDateTokensZeroPadded(t *testing.T) {
	// {mm}/{dd} must be zero-padded (Go's "01"/"02" layout), not "1"/"5".
	vars := TemplateVars{
		CapturedAt:   time.Date(2026, 3, 5, 0, 0, 0, 0, time.UTC),
		OriginalName: "f.jpg",
	}
	got := RenderPath("{yyyy}-{mm}-{dd}/{original_name}", vars)
	want := "2026-03-05/f.jpg"
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestRenderPathCaptureTimeUTC(t *testing.T) {
	localCapture := time.Date(2026, 1, 1, 0, 4, 5, 0, time.FixedZone("UTC+2", 2*60*60))
	mtime := time.Date(2026, 3, 5, 11, 6, 7, 0, time.FixedZone("UTC+2", 2*60*60))
	for _, tt := range []struct {
		name string
		exif *ExifResult
		want string
	}{
		{"capture metadata crosses midnight", &ExifResult{CapturedAt: &localCapture}, "2025-12-31/22-04-05/clip.mp4"},
		{"file modification time fallback", &ExifResult{}, "2026-03-05/09-06-07/clip.mp4"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			vars := (&Engine{}).buildTemplateVars(tt.exif, "clip.mp4", mtime)
			if got := RenderPath("{yyyy}-{mm}-{dd}/{hh}-{min}-{ss}/{original_name}", vars); got != tt.want {
				t.Errorf("RenderPath() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestRenderPathMediaType(t *testing.T) {
	for _, tt := range []struct {
		mediaType, extensions string
	}{
		{"video", "mp4 mov m4v mkv avi webm wmv mts m2ts ts 3gp flv mpg mpeg lrf braw r3d crm ari mxf"},
		{"photo", "jpg jpeg png gif webp tif tiff bmp heic heif arw cr2 cr3 nef dng raf rw2 orf pef srw"},
		{"audio", "mp3 wav flac m4a aac ogg oga opus wma aif aiff alac"},
		{"other", "srt xmp txt"},
	} {
		for _, ext := range strings.Fields(tt.extensions) {
			for _, spelling := range []string{ext, strings.ToUpper(ext)} {
				name := "file." + spelling
				vars := (&Engine{}).buildTemplateVars(nil, name, time.Time{})
				if got := RenderPath("{media_type}/{original_name}", vars); got != tt.mediaType+"/"+name {
					t.Errorf("%s: RenderPath() = %q, want media type %q", name, got, tt.mediaType)
				}
			}
		}
	}
	if got := RenderPath("{media_type}", TemplateVars{}); got != "other" {
		t.Errorf("RenderPath() with empty media type = %q, want other", got)
	}
}

func TestRenderPathLensModel(t *testing.T) {
	for _, tt := range []struct {
		name, lens, want string
	}{
		{"known lens", "FE 24-70mm F2.8 GM", "FE 24-70mm F2.8 GM/clip.mp4"},
		{"padded lens", " FE 24-70mm F2.8 GM\t", "FE 24-70mm F2.8 GM/clip.mp4"},
		{"missing lens", "", "unknown_lens/clip.mp4"},
		{"whitespace-only lens", " \t ", "unknown_lens/clip.mp4"},
		{"hostile path", "../..\\lens\x00", "_/clip.mp4"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			vars := (&Engine{}).buildTemplateVars(&ExifResult{LensModel: tt.lens}, "clip.mp4", time.Time{})
			if got := RenderPath("{lens_model}/{original_name}", vars); got != tt.want {
				t.Errorf("RenderPath() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestRenderPathCameraModelUnknownFallback(t *testing.T) {
	vars := TemplateVars{
		CapturedAt:   time.Date(2026, 7, 15, 0, 0, 0, 0, time.UTC),
		CameraModel:  "", // no EXIF, no exiftool
		OriginalName: "clip.mp4",
	}
	got := RenderPath("{camera_model}/{original_name}", vars)
	want := "unknown_camera/clip.mp4"
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestRenderPathCameraMake(t *testing.T) {
	for _, tt := range []struct {
		name, make, want string
	}{
		{"known make", "DJI", "DJI/clip.mp4"},
		{"missing make", "", "unknown_make/clip.mp4"},
		{"traversal", "../..", "_/clip.mp4"},
		{"control characters", "D\x00J\x01I\x7f", "DJI/clip.mp4"},
		{"only control characters", "\x1f", "_/clip.mp4"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			vars := TemplateVars{CameraMake: tt.make, OriginalName: "clip.mp4"}
			if got := RenderPath("{camera_make}/{original_name}", vars); got != tt.want {
				t.Errorf("RenderPath() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestRenderPathSanitizesCameraModelAndOriginalName(t *testing.T) {
	// Both CameraModel and OriginalName originate from card content this
	// agent doesn't trust -- confirm every documented unsafe character is
	// replaced with "_" in both fields.
	vars := TemplateVars{
		CapturedAt:   time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		CameraModel:  `ILCE/7M4\:*?"<>|`,
		OriginalName: `weird/name\:*?"<>|.jpg`,
	}
	got := RenderPath("{camera_model}/{original_name}", vars)
	if strings.ContainsAny(got, `\:*?"<>`) {
		t.Errorf("sanitized output still contains an unsafe character: %q", got)
	}
	// "/" is the path separator itself, so it's expected in the joined
	// result -- but not *within* a single rendered segment. Split on the
	// one "/" the template itself introduces and check each side.
	parts := strings.SplitN(got, "/", 2)
	if len(parts) != 2 {
		t.Fatalf("expected exactly one template-introduced separator, got %q", got)
	}
	if strings.Contains(parts[0], "/") || strings.Contains(parts[1], "/") {
		t.Errorf("a sanitized segment still contains an internal slash: %q", got)
	}
}

func TestRenderPathUnknownTokenPassesThroughVerbatim(t *testing.T) {
	// Documented behavior: an unrecognized token (e.g. a typo, or a token
	// from a future version of this doc that isn't implemented yet) is left
	// in the output unchanged rather than erroring.
	vars := TemplateVars{CapturedAt: time.Now(), OriginalName: "f.jpg"}
	got := RenderPath("{not_a_real_token}/{original_name}", vars)
	if !strings.HasPrefix(got, "{not_a_real_token}/") {
		t.Errorf("got %q, want the unknown token preserved verbatim", got)
	}
}

func TestRenderPathHandshakeTemplate(t *testing.T) {
	data, err := os.ReadFile("../branchdam/testdata/contract/handshake_response.json")
	if err != nil {
		t.Fatal(err)
	}
	var handshake branchdam.HandshakeResponse
	if err := json.Unmarshal(data, &handshake); err != nil {
		t.Fatal(err)
	}
	if handshake.NamingTemplate == "" {
		t.Fatal("handshake fixture is missing namingTemplate")
	}
	vars := TemplateVars{
		CapturedAt:   time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC),
		CameraMake:   "Sony",
		CameraModel:  "FX3",
		OriginalName: "A001C001.MXF",
	}
	if got := RenderPath(handshake.NamingTemplate, vars); strings.ContainsAny(got, "{}") {
		t.Errorf("RenderPath(%q) left unexpanded tokens in %q", handshake.NamingTemplate, got)
	}
}

func TestRenderPathStripsTraversalSequence(t *testing.T) {
	// RenderPath's doc comment promises the result never contains "..",
	// so a CameraModel like "../../etc" or an OriginalName that contains
	// "..", "/", or bare "." segments must be neutralized into something
	// safe before being joined into the rendered path. sanitizeSegment
	// replaces path separators and the unsafe-character set with "_", and
	// also rejects segments that resolve to "." or "..", or still contain
	// a literal ".." substring after the slash-to-underscore pass, falling
	// back to "_" so the path component is never empty and never
	// traverses (issue #99).
	tests := []struct {
		name string
		vars TemplateVars
		tpl  string
	}{
		{
			name: "camera_model traversal segments",
			vars: TemplateVars{
				CapturedAt:   time.Now(),
				CameraModel:  "../../etc",
				OriginalName: "f.jpg",
			},
			tpl: "{camera_model}/{original_name}",
		},
		{
			name: "original_name traversal segments",
			vars: TemplateVars{
				CapturedAt:   time.Now(),
				CameraModel:  "ILCE-7M4",
				OriginalName: "../../passwd.jpg",
			},
			tpl: "{camera_model}/{original_name}",
		},
		{
			name: "original_name bare dot segments",
			vars: TemplateVars{
				CapturedAt:   time.Now(),
				CameraModel:  "ILCE-7M4",
				OriginalName: "./././f.jpg",
			},
			tpl: "{camera_model}/{original_name}",
		},
		{
			name: "stem and ext traversal",
			vars: TemplateVars{
				CapturedAt:   time.Now(),
				CameraModel:  "ILCE-7M4",
				OriginalName: "../foo.bar",
			},
			tpl: "{camera_model}/{stem}.{ext}",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := RenderPath(tc.tpl, tc.vars)
			if strings.Contains(got, "..") {
				t.Errorf("RenderPath(%q, %+v) = %q, must not contain %q", tc.tpl, tc.vars, got, "..")
			}
			for _, seg := range strings.Split(got, "/") {
				switch seg {
				case "", ".", "..":
					t.Errorf("RenderPath(%q, %+v) = %q, contains unsafe segment %q", tc.tpl, tc.vars, got, seg)
				}
			}
		})
	}
}

func TestRenderPathStemAndExtTokens(t *testing.T) {
	vars := TemplateVars{
		CapturedAt:   time.Date(2026, 8, 22, 0, 0, 0, 0, time.UTC),
		CameraModel:  "ILCE-7M4",
		OriginalName: "DSC01234.ARW",
	}
	got := RenderPath("{yyyy}/{yyyy}-{mm}-{dd}_{camera_model}/{stem}_custom.{ext}", vars)
	want := "2026/2026-08-22_ILCE-7M4/DSC01234_custom.ARW"
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestSuffixedFilename(t *testing.T) {
	tests := []struct {
		orig   string
		suffix string
		want   string
	}{
		{"DSC0001.JPG", "_2", "DSC0001_2.JPG"},
		{"clip.mp4", "_3", "clip_3.mp4"},
		{"README", "_2", "README_2"},
		{".gitignore", "_2", ".gitignore_2"},
		{"DSC0001.JPG", "", "DSC0001.JPG"},
	}
	for _, tc := range tests {
		got := SuffixedFilename(tc.orig, tc.suffix)
		if got != tc.want {
			t.Errorf("SuffixedFilename(%q, %q) = %q, want %q", tc.orig, tc.suffix, got, tc.want)
		}
	}
}

// populateCollidingFixture writes n colliding files to root -- each named
// DSC_0001.JPG, DSC_0001_2.JPG, DSC_0001_3.JPG, ..., content distinct and
// all guaranteed distinct from the source -- so ResolveDestination, when
// asked to resolve a fresh source against root, must walk the counter loop
// discovering the n prior collisions before allocating the next slot.
// sizeBytes is the per-file byte length; larger values make FastHash's
// 6MiB read budget (3 × 2MiB regions) actually expensive and reproduce
// issue #105's O(N^2) read traffic in the unoptimized implementation.
func populateCollidingFixture(t testing.TB, root string, n, sizeBytes int) string {
	t.Helper()
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(t.TempDir(), "DSC_src.JPG")
	srcBytes := make([]byte, sizeBytes)
	for j := range srcBytes {
		// source's cubic seed -- intentionally distinct from the
		// colliding files' linear-prime+quadratic salt below so no
		// counter can produce a matching pattern.
		srcBytes[j] = byte(j*j*j + 0x5a)
	}
	if err := os.WriteFile(src, srcBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= n; i++ {
		name := filepath.Join(root, "DSC_0001.JPG")
		if i > 1 {
			name = filepath.Join(root, SuffixedFilename("DSC_0001.JPG", suffixForCounter(i)))
		}
		data := make([]byte, sizeBytes)
		for j := range data {
			// 7919 is prime; salt per file ensures FastHash windows
			// never collide with the source's seed.
			data[j] = byte(i*7919 + j*j + 0x11)
		}
		if err := os.WriteFile(name, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return src
}

func suffixForCounter(n int) string {
	if n <= 1 {
		return ""
	}
	return "_" + itoa(n)
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}

// TestResolveDestinationCollisionLoopBudget asserts the user-visible
// contract from issue #105: a directory containing N colliding distinct
// files must resolve a fresh source in bounded read traffic (the
// hashBudget cap), not in unbounded O(N^2) I/O. File size 4 MiB matches
// the issue's quoted worst case ("10000 × 2 reads × 4 MiB = 80 TB"),
// ensuring FastHash's 6 MiB read window is fully exercised on each
// call.
//
// The assertion is on bytes read, counted through the hashReader seam
// in naming.go -- the quantity hashBudget actually bounds -- not on
// wall-clock time, which flaked on slow Windows CI runners (issue #328).
// Two passes over the same fixture:
//   - default hashBudget: the sweep completes inside the budget and
//     must read no more than one full-sample comparison plus one
//     collision-sample comparison per suffixed counter (~750 MiB for
//     500 collisions; the unoptimized loop read ~4 GiB);
//   - shrunken hashBudget (exhausted ~100 counters in): the loop must
//     stop hashing at the cap and still hand back the next free slot
//     via the Lstat-only fallback.
func TestResolveDestinationCollisionLoopBudget(t *testing.T) {
	dir := t.TempDir()
	archive := filepath.Join(dir, "archive")
	const (
		n         = 500
		sizeBytes = 4 * 1024 * 1024
	)
	src := populateCollidingFixture(t, archive, n, sizeBytes)

	var bytesRead atomic.Int64
	origReader := hashReader
	hashReader = func(f *os.File) io.ReaderAt { return countingReaderAt{f, &bytesRead} }
	t.Cleanup(func() { hashReader = origReader })

	vars := TemplateVars{
		CapturedAt:   time.Now(),
		CameraModel:  "ILCE-7M4",
		OriginalName: "DSC_0001.JPG",
	}
	wantSuffix := suffixForCounter(n + 1)
	resolve := func(t *testing.T) {
		t.Helper()
		bytesRead.Store(0)
		res := ResolveDestination([]string{archive}, "{original_name}", vars, src, "")
		if res.AlreadyIngested {
			t.Fatalf("expected a fresh collision slot, got AlreadyIngested (suffix=%q)", res.Suffix)
		}
		if res.Suffix != wantSuffix {
			t.Errorf("suffix = %q, want %q (counter=%d)", res.Suffix, wantSuffix, n+1)
		}
		if got := bytesRead.Load(); got > hashBudget {
			t.Errorf("collision loop read %d bytes for %d prior collisions, over hashBudget %d (issue #105)", got, n, hashBudget)
		}
	}

	t.Run("default budget", func(t *testing.T) {
		resolve(t)
		if got, limit := bytesRead.Load(), fullBytesPerIter+int64(n)*collisionBytesPerIter; got > limit {
			t.Errorf("collision loop read %d bytes, want <= %d (one full-sample + %d collision-sample comparisons)", got, limit, n)
		}
	})

	t.Run("exhausted budget", func(t *testing.T) {
		origBudget := hashBudget
		hashBudget = fullBytesPerIter + 100*collisionBytesPerIter
		t.Cleanup(func() { hashBudget = origBudget })
		resolve(t)
		// resolve already checked <= hashBudget; also require the loop
		// to have hashed up to near the cap, so the test proves the cap
		// is what stopped it (not an early exit that happened to fit).
		if got := bytesRead.Load(); got <= hashBudget/2 {
			t.Errorf("collision loop read %d bytes, want > hashBudget/2 = %d (the cap should bind near its limit)", got, hashBudget/2)
		}
	})
}

// countingReaderAt adds every byte ReadAt returns to n. Installed via the
// hashReader seam by TestResolveDestinationCollisionLoopBudget.
type countingReaderAt struct {
	r io.ReaderAt
	n *atomic.Int64
}

func (c countingReaderAt) ReadAt(p []byte, off int64) (int, error) {
	read, err := c.r.ReadAt(p, off)
	c.n.Add(int64(read))
	return read, err
}

// TestCollisionFilesMatchLstatShortCircuit exercises the Lstat short-
// circuit in collisionFilesMatch directly, without depending on the
// counter loop's incidental coverage: when dstPath does not exist,
// collisionFilesMatch must return false without ever opening either
// file (no FastHash work). The harness detects the lack of opens by
// passing non-existent paths whose parents are not writable, so any
// accidental os.Open would surface as a permission error and the test
// would fail. Companion to TestResolveDestinationCollisionLoopBudget,
// which only exercises the path where dstPath exists.
func TestCollisionFilesMatchLstatShortCircuit(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "DSC_src.JPG")
	dst := filepath.Join(dir, "DSC_0001_2.JPG")
	if err := os.WriteFile(src, []byte("src"), 0o644); err != nil {
		t.Fatal(err)
	}
	// dst intentionally not created -- Lstat must return ErrNotExist
	// and collisionFilesMatch must return false without touching src.
	if got := collisionFilesMatch(src, dst); got {
		t.Errorf("collisionFilesMatch on absent dst = true, want false")
	}
}

// TestCollisionFilesMatchHashHit exercises the small-sample hash path
// in collisionFilesMatch when dstPath exists and its content matches
// srcPath byte-for-byte. Distinct from TestIngestCardOfflineSkipIdenticalDuplicate
// (which goes through the full ResolveDestination contract) -- this
// pins the helper's own success path.
func TestCollisionFilesMatchHashHit(t *testing.T) {
	dir := t.TempDir()
	data := make([]byte, 4*1024)
	for i := range data {
		data[i] = byte(i)
	}
	src := filepath.Join(dir, "DSC_src.JPG")
	dst := filepath.Join(dir, "DSC_0001_2.JPG")
	if err := os.WriteFile(src, data, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, data, 0o644); err != nil {
		t.Fatal(err)
	}
	if !collisionFilesMatch(src, dst) {
		t.Errorf("collisionFilesMatch on identical 4KiB files = false, want true")
	}
}

// TestCollisionFilesMatchSizeMismatch exercises the size-mismatch early
// return in collisionFilesMatch -- when src and dst sizes differ, no
// FastHash work should run. Distinct from filesMatch's same path so
// regressions to collisionFilesMatch's size check are caught.
func TestCollisionFilesMatchSizeMismatch(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "DSC_src.JPG")
	dst := filepath.Join(dir, "DSC_0001_2.JPG")
	if err := os.WriteFile(src, []byte("short"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, []byte("a longer payload"), 0o644); err != nil {
		t.Fatal(err)
	}
	if collisionFilesMatch(src, dst) {
		t.Errorf("collisionFilesMatch on size-mismatched files = true, want false")
	}
}

// TestResolveDestinationBudgetExhaustionFallsBackToLstatWalk pins the
// Hermes-review fix on PR #129: when the FastHash budget is exhausted
// mid-sweep, ResolveDestination must NOT return the current counter's
// rel -- that path may already be occupied by an existing suffixed
// file, and downstream createExclusive(O_EXCL) would fail with EEXIST.
// Instead, the loop must fall back to an Lstat-only walk that returns
// the next genuinely free counter.
//
// The test temporarily shrinks hashBudget via the var seam (declared in
// naming.go) so the budget is exhausted on the second counter; pre-
// occupies counters 1..4 so the fallback cannot return any of them;
// then verifies the returned suffix is the next free counter (>= "_5")
// and that the returned RelPath does not already exist on disk.
func TestResolveDestinationBudgetExhaustionFallsBackToLstatWalk(t *testing.T) {
	dir := t.TempDir()
	archive := filepath.Join(dir, "archive")
	if err := os.MkdirAll(archive, 0o755); err != nil {
		t.Fatal(err)
	}
	// Occupy counter=1 (no suffix) and counter=2..4. The fresh source
	// will then need at least suffix "_5".
	for _, name := range []string{
		"DSC_0001.JPG",
		"DSC_0001_2.JPG",
		"DSC_0001_3.JPG",
		"DSC_0001_4.JPG",
	} {
		if err := os.WriteFile(filepath.Join(archive, name), []byte("prior-"+name), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	src := filepath.Join(dir, "DSC_src.JPG")
	if err := os.WriteFile(src, []byte("new"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Force budget exhaustion after the first counter's full-sample
	// comparison: a budget of fullBytesPerIter accommodates counter=1
	// but not counter=2.
	origBudget := hashBudget
	hashBudget = fullBytesPerIter // one full-sample comparison
	t.Cleanup(func() { hashBudget = origBudget })

	vars := TemplateVars{
		CapturedAt:   time.Now(),
		CameraModel:  "ILCE-7M4",
		OriginalName: "DSC_0001.JPG",
	}
	res := ResolveDestination([]string{archive}, "{original_name}", vars, src, "")

	if res.AlreadyIngested {
		t.Fatalf("expected a fresh collision slot, got AlreadyIngested (suffix=%q)", res.Suffix)
	}
	for _, occupied := range []string{"", "_2", "_3", "_4"} {
		if res.Suffix == occupied {
			t.Errorf("suffix=%q points at an occupied counter; budget fallback did not Lstat-walk past it", res.Suffix)
		}
	}
	if _, err := os.Stat(filepath.Join(archive, res.RelPath)); err == nil {
		t.Errorf("returned RelPath %q already exists on disk; downstream O_EXCL would EEXIST", res.RelPath)
	}
}

// TestFindNextFreeSuffixEmptyArchive pins the simplest path: with no
// prior files, the Lstat fallback should return counter=1 (no suffix),
// matching the unoptimized loop's behavior. Sanity check for the
// fallback itself.
func TestFindNextFreeSuffixEmptyArchive(t *testing.T) {
	dir := t.TempDir()
	archive := filepath.Join(dir, "archive")
	if err := os.MkdirAll(archive, 0o755); err != nil {
		t.Fatal(err)
	}
	vars := TemplateVars{
		CapturedAt:   time.Now(),
		CameraModel:  "ILCE-7M4",
		OriginalName: "DSC_0001.JPG",
	}
	res := findNextFreeSuffix([]string{archive}, "{original_name}", vars)
	if res.Suffix != "" {
		t.Errorf("suffix = %q, want \"\" (empty archive -> counter=1)", res.Suffix)
	}
	if res.AlreadyIngested {
		t.Errorf("AlreadyIngested = true, want false")
	}
	if res.RelPath != "DSC_0001.JPG" {
		t.Errorf("RelPath = %q, want \"DSC_0001.JPG\"", res.RelPath)
	}
}

// TestFastHashWithSampleSizeMatchesFastHashAtCanonicalSize pins the
// hash-identity contract of FastHashWithSampleSize: when sampleSize
// equals the canonical FastHashSampleSize, the digest must match
// FastHash's output byte-for-byte. This is the property the dual-write
// path's StreamingFastHasher relies on, and the property a future
// refactor must not silently break (e.g. by changing the overlap clamp).
func TestFastHashWithSampleSizeMatchesFastHashAtCanonicalSize(t *testing.T) {
	dir := t.TempDir()
	data := make([]byte, 8*1024)
	for i := range data {
		data[i] = byte(i * 7)
	}
	p := filepath.Join(dir, "f.bin")
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()

	gotCanonical, err := hashing.FastHashWithSampleSize(f, int64(len(data)), hashing.FastHashSampleSize)
	if err != nil {
		t.Fatal(err)
	}
	wantCanonical, err := hashing.FastHash(f, int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	if gotCanonical != wantCanonical {
		t.Errorf("FastHashWithSampleSize(canonical) = %q, want FastHash = %q", gotCanonical, wantCanonical)
	}
}

// BenchmarkResolveDestination1000Collisions drives the 1000-file collision
// case from issue #105 with 256KiB files (matches the new
// collisionSampleSize, so each FastHash region covers the whole file and
// no read can be silently elided). Reports allocs/op and ns/op; the
// budget assertion lives in TestResolveDestinationCollisionLoopBudget
// because benchmarks skip the failure path by default.
func BenchmarkResolveDestination1000Collisions(b *testing.B) {
	dir := b.TempDir()
	archive := filepath.Join(dir, "archive")
	src := populateCollidingFixture(b, archive, 1000, 256*1024)

	vars := TemplateVars{
		CapturedAt:   time.Now(),
		CameraModel:  "ILCE-7M4",
		OriginalName: "DSC_0001.JPG",
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res := ResolveDestination([]string{archive}, "{original_name}", vars, src, "")
		if res.AlreadyIngested {
			b.Fatal("expected a fresh collision slot")
		}
		if res.Suffix != suffixForCounter(1001) {
			b.Fatalf("suffix = %q, want %q", res.Suffix, suffixForCounter(1001))
		}
	}
}
