package ingest

import (
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/config"
)

func TestCapturedAt(t *testing.T) {
	utc := time.UTC
	cases := []struct {
		name string
		row  map[string]any
		want *time.Time
	}{
		{
			name: "prefers SubSecDateTimeOriginal",
			row: map[string]any{
				"Composite:SubSecDateTimeOriginal": "2024:03:20 12:59:17-04:00",
				"EXIF:DateTimeOriginal":            "2020:01:01 00:00:00",
				"EXIF:OffsetTimeOriginal":          "+01:00",
			},
			want: timePtr(time.Date(2024, 3, 20, 12, 59, 17, 0, time.FixedZone("", -4*3600))),
		},
		{
			name: "falls back to DateTimeOriginal+OffsetTimeOriginal",
			row: map[string]any{
				"EXIF:DateTimeOriginal":   "2024:03:20 12:59:17",
				"EXIF:OffsetTimeOriginal": "-04:00",
				"XML:CreationDateValue":   "2020-01-01T00:00:00Z",
			},
			want: timePtr(time.Date(2024, 3, 20, 12, 59, 17, 0, time.FixedZone("", -4*3600))),
		},
		{
			name: "Sony XML wins over QuickTime CreationDate",
			row: map[string]any{
				"XML:CreationDateValue":  "2024-03-20T12:59:17.125Z",
				"QuickTime:CreationDate": "2020:01:01 00:00:00+00:00",
			},
			want: timePtr(time.Date(2024, 3, 20, 12, 59, 17, 125000000, utc)),
		},
		{
			name: "QuickTime CreationDate wins over Keys",
			row: map[string]any{
				"QuickTime:CreationDate": "2024:03:20 12:59:17Z",
				"Keys:CreationDate":      "2020:01:01 00:00:00+00:00",
			},
			want: timePtr(time.Date(2024, 3, 20, 12, 59, 17, 0, utc)),
		},
		{
			name: "Keys CreationDate requires an offset and wins over XMP",
			row: map[string]any{
				"QuickTime:CreationDate": "2020:01:01 00:00:00",
				"Keys:CreationDate":      "2024:03:20 12:59:17-04:00",
				"XMP:DateTimeOriginal":   "2020:01:01 00:00:00",
			},
			want: timePtr(time.Date(2024, 3, 20, 16, 59, 17, 0, utc)),
		},
		{
			name: "XMP with an offset wins over XMP-exif",
			row: map[string]any{
				"XMP:DateTimeOriginal":      "2024-03-20T12:59:17+04:00",
				"XMP-exif:DateTimeOriginal": "2020:01:01 00:00:00",
			},
			want: timePtr(time.Date(2024, 3, 20, 8, 59, 17, 0, utc)),
		},
		{
			name: "XMP-exif without offset wins over bare EXIF",
			row: map[string]any{
				"XMP-exif:DateTimeOriginal": "2024-03-20T12:59:17",
				"EXIF:DateTimeOriginal":     "2020:01:01 00:00:00",
			},
			want: timePtr(time.Date(2024, 3, 20, 12, 59, 17, 0, utc)),
		},
		{
			name: "falls back to bare DateTimeOriginal parsed as UTC",
			row: map[string]any{
				"EXIF:DateTimeOriginal": "2024:03:20 12:59:17",
				"QuickTime:CreateDate":  "2020:01:01 00:00:00",
			},
			want: timePtr(time.Date(2024, 3, 20, 12, 59, 17, 0, utc)),
		},
		{
			name: "DJI video with only CreateDate",
			row:  map[string]any{"QuickTime:CreateDate": "2024:03:20 12:59:17"},
			want: timePtr(time.Date(2024, 3, 20, 12, 59, 17, 0, utc)),
		},
		{
			name: "zero QuickTime date is ignored",
			row:  map[string]any{"QuickTime:CreateDate": "0000:00:00 00:00:00"},
		},
		{
			name: "pre-1990 CreateDate falls through to MediaCreateDate in UTC",
			row: map[string]any{
				"QuickTime:CreateDate":      "1989:12:31 23:59:59",
				"QuickTime:MediaCreateDate": "2024:03:20 12:59:17-04:00",
			},
			want: timePtr(time.Date(2024, 3, 20, 16, 59, 17, 0, utc)),
		},
		{
			name: "Android version applies rounded duration to CreateDate",
			row: map[string]any{
				"QuickTime:CreateDate":      "2024:03:20 12:59:17",
				"QuickTime:MediaCreateDate": "2020:01:01 00:00:00",
				"QuickTime:AndroidVersion":  "14",
				"QuickTime:Duration":        10.6,
			},
			want: timePtr(time.Date(2024, 3, 20, 12, 59, 6, 0, utc)),
		},
		{
			name: "Android model applies a duration of exactly seven days",
			row: map[string]any{
				"QuickTime:MediaCreateDate": "2024:03:20 12:59:17",
				"QuickTime:AndroidModel":    "Pixel",
				"QuickTime:Duration":        "604800 s",
			},
			want: timePtr(time.Date(2024, 3, 13, 12, 59, 17, 0, utc)),
		},
		{
			name: "Android duration over seven days is ignored",
			row: map[string]any{
				"QuickTime:CreateDate":   "2024:03:20 12:59:17",
				"QuickTime:AndroidModel": "Pixel",
				"QuickTime:Duration":     604801.0,
			},
			want: timePtr(time.Date(2024, 3, 20, 12, 59, 17, 0, utc)),
		},
		{
			name: "no time fields at all",
			row:  map[string]any{},
			want: nil,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := capturedAt(c.row)
			if (got == nil) != (c.want == nil) {
				t.Fatalf("capturedAt() = %v, want %v", got, c.want)
			}
			if got != nil && !got.Equal(*c.want) {
				t.Errorf("capturedAt() = %v, want %v", got, c.want)
			}
		})
	}
}

func TestExiftoolArgsReadOnly(t *testing.T) {
	for _, path := range []string{"clip.mp4", "-EXIF:Model=changed"} {
		want := []string{"-j", "-n", "-G", "-api", "LargeFileSupport=1"}
		if strings.HasPrefix(path, "-") {
			want = append(want, "--")
		}
		want = append(want, path)
		if got := exiftoolArgs(path); !slices.Equal(got, want) {
			t.Errorf("exiftoolArgs(%q) = %q, want %q", path, got, want)
		}
	}
}

func TestEngineExiftoolDiscovery(t *testing.T) {
	t.Setenv("PATH", "")
	original := exiftoolFallbackPaths
	t.Cleanup(func() { exiftoolFallbackPaths = original })

	dir := t.TempDir()
	bin := filepath.Join(dir, "exiftool")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	if err := os.WriteFile(bin, []byte("fake executable"), 0o700); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(dir, "missing")
	directory := filepath.Join(dir, "directory.exe")
	if err := os.Mkdir(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	exiftoolFallbackPaths = []string{missing, directory, bin}
	if path, source := ResolveExiftool(missing); path != "" || source != "" {
		t.Fatalf("explicitly configured missing path resolved to %q (%s)", path, source)
	}

	logs := captureSlog(t)
	e := NewEngine(nil, "", config.IngestConfig{}, nil)
	t.Cleanup(e.Close)
	if !e.Exiftool.HasExiftool() || e.Exiftool.Path() != bin {
		t.Fatalf("exiftool path = %q, want %q", e.Exiftool.Path(), bin)
	}
	var entry map[string]any
	if err := json.Unmarshal(logs.Bytes(), &entry); err != nil {
		t.Fatal(err)
	}
	if entry["level"] != "INFO" || entry["path"] != bin || entry["source"] != ExiftoolSourcePath {
		t.Errorf("exiftool selection log = %v", entry)
	}

	logs.Reset()
	exiftoolFallbackPaths = []string{missing}
	unavailable := NewEngine(nil, "", config.IngestConfig{}, nil)
	t.Cleanup(unavailable.Close)
	if unavailable.Exiftool.HasExiftool() {
		t.Fatal("found exiftool with an empty PATH and no executable fallback")
	}
	for range 2 {
		if got := unavailable.readExif(context.Background(), "clip.mp4"); got != nil {
			t.Fatalf("metadata without exiftool = %+v", got)
		}
	}
	entry = nil
	if err := json.Unmarshal(logs.Bytes(), &entry); err != nil {
		t.Fatalf("expected one warning log entry: %v\n%s", err, logs)
	}
	if msg, _ := entry["msg"].(string); entry["level"] != "WARN" || !strings.Contains(msg, "file modification times") {
		t.Errorf("exiftool unavailable log = %v", entry)
	}
}

func TestMergeSidecarRowSidecarWinsExceptBookkeeping(t *testing.T) {
	row := map[string]any{
		"EXIF:Model":     "RAW-Camera",
		"File:FileSize":  "1234",
		"ExifTool:Error": "",
	}
	sidecar := map[string]any{
		"SourceFile":     "/path/to/sidecar.xmp",
		"EXIF:Model":     "Sidecar-Wins",
		"XMP:Rating":     float64(5),
		"File:FileSize":  "9999", // bookkeeping -- must NOT overwrite row's
		"ExifTool:Error": "boom", // bookkeeping -- must NOT overwrite row's
	}
	mergeSidecarRow(row, sidecar)

	if row["EXIF:Model"] != "Sidecar-Wins" {
		t.Errorf("EXIF:Model = %v, want sidecar value to win", row["EXIF:Model"])
	}
	if row["XMP:Rating"] != float64(5) {
		t.Errorf("XMP:Rating = %v, want 5 merged in from sidecar", row["XMP:Rating"])
	}
	if row["File:FileSize"] != "1234" {
		t.Errorf("File:FileSize = %v, want RAW's own bookkeeping preserved", row["File:FileSize"])
	}
	if row["ExifTool:Error"] != "" {
		t.Errorf("ExifTool:Error = %v, want RAW's own bookkeeping preserved", row["ExifTool:Error"])
	}
	if _, ok := row["SourceFile"]; ok {
		t.Error("SourceFile should never be merged in")
	}
}

func timePtr(t time.Time) *time.Time { return &t }

func requireExiftool(t *testing.T) string {
	t.Helper()
	path, err := exec.LookPath("exiftool")
	if err != nil {
		t.Skip("exiftool not found on PATH -- skipping real-binary metadata test")
	}
	return path
}

// TestExifExtractsPromotedColumnsAndSidecarWins writes real EXIF/XMP tags
// (via exiftool itself, the only practical way to produce a valid JPEG with
// real tags) into a fixture JPEG and a sibling .xmp sidecar, then asserts
// Exiftool.Exif extracts every promoted-column field from the conformance
// contract table and that the sidecar's XMP:OriginalDocumentID overrides
// the base file's -- this is the test the parity harness's own
// fixture-generation depends on being correct.
//
// The sidecar-wins probe deliberately uses OriginalDocumentID, not
// CameraModel: exiftool has no way to write a family-1 "EXIF:" grouped tag
// into a standalone .xmp file at all (there is no EXIF segment in an XMP
// sidecar -- confirmed empirically, "0 image files updated" against
// -EXIF:Model), so mergeSidecarRow's row[k]=v overlay never actually
// collides on EXIF:* keys for a real sidecar in practice, on either side of
// this port. XMP:OriginalDocumentID is a key that genuinely can appear
// identically-grouped on both the embedded-XMP-in-JPEG side and the
// standalone-.xmp side, which is what makes it the right field to prove the
// overlay/precedence logic itself, as opposed to any specific tag name.
func TestExifExtractsPromotedColumnsAndSidecarWins(t *testing.T) {
	exiftoolPath := requireExiftool(t)
	dir := t.TempDir()
	jpegPath := filepath.Join(dir, "IMG_0001.jpg")
	if err := makeMinimalJPEG(jpegPath); err != nil {
		t.Fatalf("create fixture jpeg: %v", err)
	}

	writeTags(t, exiftoolPath, jpegPath, map[string]string{
		"EXIF:Model":                   "ILCE-7RM4",
		"EXIF:SerialNumber":            "1234567",
		"EXIF:LensModel":               "FE 24-70mm F2.8 GM",
		"EXIF:DateTimeOriginal":        "2024:03:20 12:59:17",
		"EXIF:OffsetTimeOriginal":      "-04:00",
		"EXIF:GPSLatitude":             "30.335120",
		"EXIF:GPSLatitudeRef":          "N",
		"EXIF:GPSLongitude":            "81.655480",
		"EXIF:GPSLongitudeRef":         "W",
		"XMP-xmpMM:OriginalDocumentID": "base-doc-id",
		"XMP-xmpMM:DocumentID":         "base-doc-id-2",
	})

	// NewExiftoolAt (not a bare &Exiftool{path: ...} literal) so this
	// exercises the actual pooled -stay_open path AC bullet 1 is about --
	// jpegPath/sidecar live under t.TempDir() and never start with "-",
	// so both the base read and the sidecar read below go through the
	// pool, not the nil-pool fork fallback.
	e := NewExiftoolAt(exiftoolPath)
	defer e.Close()
	res, err := e.Exif(context.Background(), jpegPath)
	if err != nil {
		t.Fatalf("Exif: %v", err)
	}

	if res.CameraModel != "ILCE-7RM4" {
		t.Errorf("CameraModel = %q, want ILCE-7RM4", res.CameraModel)
	}
	if res.CameraSerial != "1234567" {
		t.Errorf("CameraSerial = %q, want 1234567", res.CameraSerial)
	}
	if res.LensModel != "FE 24-70mm F2.8 GM" {
		t.Errorf("LensModel = %q, want FE 24-70mm F2.8 GM", res.LensModel)
	}
	if res.CapturedAt == nil {
		t.Fatal("CapturedAt is nil, want a parsed time")
	}
	if res.GPSLatitude == nil || *res.GPSLatitude <= 0 {
		t.Errorf("GPSLatitude = %v, want positive (N hemisphere, signed decimal)", res.GPSLatitude)
	}
	if res.GPSLongitude == nil || *res.GPSLongitude >= 0 {
		t.Errorf("GPSLongitude = %v, want negative (W hemisphere, signed decimal)", res.GPSLongitude)
	}
	if res.OriginalDocumentID != "base-doc-id" {
		t.Errorf("OriginalDocumentID = %q, want base-doc-id", res.OriginalDocumentID)
	}

	// Now add a sidecar with a different XMP:OriginalDocumentID and confirm
	// the sidecar's value wins.
	sidecar := strings.TrimSuffix(jpegPath, filepath.Ext(jpegPath)) + ".xmp"
	if err := os.WriteFile(sidecar, []byte(minimalXMP), 0o644); err != nil {
		t.Fatal(err)
	}
	writeTags(t, exiftoolPath, sidecar, map[string]string{
		"XMP-xmpMM:OriginalDocumentID": "sidecar-doc-id",
	})

	res2, err := e.Exif(context.Background(), jpegPath)
	if err != nil {
		t.Fatalf("Exif with sidecar: %v", err)
	}
	if res2.OriginalDocumentID != "sidecar-doc-id" {
		t.Errorf("OriginalDocumentID with sidecar present = %q, want sidecar-doc-id (sidecar-wins)", res2.OriginalDocumentID)
	}
	// Fields the sidecar never touches must survive untouched from the RAW's
	// own read.
	if res2.CameraModel != "ILCE-7RM4" {
		t.Errorf("CameraModel after sidecar merge = %q, want unchanged ILCE-7RM4", res2.CameraModel)
	}
}

func writeTags(t *testing.T, exiftoolPath, path string, tags map[string]string) {
	t.Helper()
	args := []string{"-overwrite_original"}
	for k, v := range tags {
		args = append(args, "-"+k+"="+v)
	}
	args = append(args, "--", path)
	cmd := exec.Command(exiftoolPath, args...) //nolint:gosec // test helper, fixed exiftoolPath + controlled args
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("exiftool write tags on %s: %v\n%s", path, err, out)
	}
}

const minimalXMP = `<?xpacket begin="" id="W5M0MpCehiHzreSzNTczkc9d"?>
<x:xmpmeta xmlns:x="adobe:ns:meta/">
 <rdf:RDF xmlns:rdf="http://www.w3.org/1999/02/22-rdf-syntax-ns#">
  <rdf:Description rdf:about=""/>
 </rdf:RDF>
</x:xmpmeta>
<?xpacket end="w"?>
`

// makeMinimalJPEG writes a tiny valid JPEG (a 2x2 solid-color image) so
// exiftool has a real file to tag -- Go's stdlib image/jpeg encoder is used
// rather than a hand-rolled byte literal so the file is guaranteed valid.
func makeMinimalJPEG(path string) error {
	f, err := os.Create(path) //nolint:gosec // test fixture path under t.TempDir()
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	return encodeTinyJPEG(f)
}

func encodeTinyJPEG(w io.Writer) error {
	img := image.NewRGBA(image.Rect(0, 0, 4, 4))
	for y := 0; y < 4; y++ {
		for x := 0; x < 4; x++ {
			img.Set(x, y, color.RGBA{R: uint8(x * 60), G: uint8(y * 60), B: 128, A: 255})
		}
	}
	return jpeg.Encode(w, img, &jpeg.Options{Quality: 90})
}

func TestSidecarPathFinderDuplicate(t *testing.T) {
	dir := t.TempDir()
	mangled := writeUploadCardFile(t, dir, "X.XMP 2", "<xmp/>", time.Time{})
	original := writeUploadCardFile(t, dir, "X.xmp", "<xmp/>", time.Time{})
	for master, want := range map[string]string{"X 2.JPG": mangled, "X.JPG 2": mangled, "X.JPG": original} {
		if got, ok := sidecarPath(filepath.Join(dir, master)); !ok || got != want {
			t.Errorf("sidecarPath(%s) = %q, %t; want %q", master, got, ok, want)
		}
	}
}

func TestCameraSerial(t *testing.T) {
	tests := []struct {
		name string
		row  map[string]any
		want string
	}{
		{"none", map[string]any{}, ""},
		{"exif wins", map[string]any{"EXIF:SerialNumber": "A1", "MakerNotes:SerialNumber": "B2"}, "A1"},
		{"maker notes serial", map[string]any{"MakerNotes:SerialNumber": "B2", "MakerNotes:InternalSerialNumber": "C3"}, "B2"},
		{"canon video", map[string]any{"MakerNotes:InternalSerialNumber": "C3"}, "C3"},
		{"sony xavc", map[string]any{"XML:DeviceSerialNo": float64(5012345)}, "5012345"},
		{"trimmed", map[string]any{"EXIF:SerialNumber": " A1 "}, "A1"},
		{"large number", map[string]any{"EXIF:SerialNumber": float64(123456789012)}, "123456789012"},
		{"zeros skipped", map[string]any{"EXIF:SerialNumber": "0000", "XML:DeviceSerialNo": "D4"}, "D4"},
		{"numeric zero", map[string]any{"EXIF:SerialNumber": float64(0)}, ""},
		{"numeric 0xFFFFFFFF", map[string]any{"XML:DeviceSerialNo": float64(4294967295)}, ""},
		{"blank", map[string]any{"EXIF:SerialNumber": "  "}, ""},
		{"gopro not read", map[string]any{"QuickTime:CameraSerialNumber": "C3441"}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := cameraSerial(tt.row); got != tt.want {
				t.Errorf("cameraSerial() = %q, want %q", got, tt.want)
			}
		})
	}
}
