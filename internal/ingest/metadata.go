package ingest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/agentlog"
	"github.com/s3ntin3l8/branchdam-agent/internal/exiftool"
)

// ErrExiftoolUnavailable mirrors branchDAM's probe.ErrToolUnavailable --
// same name pattern, separate sentinel since this package cannot import
// branchDAM's internal/probe (different module).
var ErrExiftoolUnavailable = errors.New("ingest: exiftool is not installed")

// ExifResult holds the promoted-column fields the conformance contract
// requires (see the plan doc's "conformance contract" table), GPS, and the
// camera make for local naming. It omits the exifMetadata/flattenToStrings overflow a
// server-side scan additionally writes to node_metadata, since
// NodeCreatedPayload has no generic metadata map to carry that in (a stated,
// not-closable-client-side limitation -- see issue #2's linked plan section
// "Promoted-column parity... not full parity").
type ExifResult struct {
	CameraMake         string // used for path templates
	CameraModel        string // model only, never Make+Model -- see cameraMakeModel
	CameraSerial       string // see cameraSerial
	LensModel          string // EXIF:LensModel
	OriginalDocumentID string // XMP:OriginalDocumentID
	DocumentID         string // XMP:DocumentID
	DerivedFromID      string // XMP:DerivedFrom
	CapturedAt         *time.Time
	// GPSLatitude/GPSLongitude are signed decimal degrees (Composite group),
	// never the unsigned EXIF:GPSLatitude/GPSLongitude magnitude.
	GPSLatitude  *float64
	GPSLongitude *float64
}

// exiftoolArgs uses read-only flags for JSON, grouped tag names, numeric
// values, and large QuickTime atoms. The path separator is only for one-shot
// forks (see exiftool.NeedsSeparator), since it wedges a stay-open process.
func exiftoolArgs(path string) []string {
	args := []string{"-j", "-n", "-G", "-api", "LargeFileSupport=1"}
	if exiftool.NeedsSeparator(path) {
		args = append(args, "--")
	}
	return append(args, path)
}

// sidecarPath looks for an XMP sidecar with the same logical stem.
func sidecarPath(path string) (string, bool) {
	return findCardSidecar(path, ".xmp")
}

var sidecarBookkeepingPrefixes = []string{"File:", "ExifTool:"}

// mergeSidecarRow overlays sidecar's tags onto row, sidecar-wins, skipping
// per-file bookkeeping groups and "SourceFile" -- byte-for-byte port of
// branchDAM's probe.mergeSidecarRow.
func mergeSidecarRow(row, sidecar map[string]any) {
	for k, v := range sidecar {
		if k == "SourceFile" {
			continue
		}
		bookkeeping := false
		for _, prefix := range sidecarBookkeepingPrefixes {
			if strings.HasPrefix(k, prefix) {
				bookkeeping = true
				break
			}
		}
		if bookkeeping {
			continue
		}
		row[k] = v
	}
}

// Capture date parsing follows branchDAM's internal/probe, including
// Go's UTC interpretation of dates without a zone.
const exifTimeLayout = "2006:01:02 15:04:05Z07:00"

// exifTimeLayoutNoOffset is used when a tag carries no UTC offset.
const exifTimeLayoutNoOffset = "2006:01:02 15:04:05"

const isoTimeLayoutNoOffset = "2006-01-02T15:04:05"

func parseExifOffsetTime(s string) (time.Time, bool) {
	if t, err := time.Parse(exifTimeLayout, s); err == nil {
		return t, true
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t, true
	}
	return time.Time{}, false
}

func parseExifLocalTime(s string) (time.Time, bool) {
	if t, err := time.Parse(exifTimeLayoutNoOffset, s); err == nil {
		return t, true
	}
	if t, err := time.Parse(isoTimeLayoutNoOffset, s); err == nil {
		return t, true
	}
	return time.Time{}, false
}

func parseQuickTimeUTCTime(s string) (time.Time, bool) {
	if t, ok := parseExifLocalTime(s); ok {
		return t, true
	}
	if t, ok := parseExifOffsetTime(s); ok {
		return t.UTC(), true
	}
	return time.Time{}, false
}

func isAndroidVideo(row map[string]any) bool {
	return valString(row, "QuickTime:AndroidVersion") != "" || valString(row, "QuickTime:AndroidModel") != ""
}

func valDurationSeconds(row map[string]any, key string) (float64, bool) {
	v, ok := row[key]
	if !ok || v == nil {
		return 0, false
	}
	var dur float64
	switch t := v.(type) {
	case float64:
		dur = t
	case int:
		dur = float64(t)
	case int64:
		dur = float64(t)
	case string:
		s := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(t), "s"))
		f, err := strconv.ParseFloat(s, 64)
		if err != nil {
			return 0, false
		}
		dur = f
	default:
		return 0, false
	}
	if math.IsNaN(dur) || math.IsInf(dur, 0) {
		return 0, false
	}
	return dur, true
}

// maxPlausibleVideoDurationSeconds bounds QuickTime:Duration before
// subtracting it from an Android video's end-of-recording CreateDate.
// Corrupt mvhd headers can report huge durations that would overflow
// time.Duration or shift the timestamp by decades.
const maxPlausibleVideoDurationSeconds = 7 * 24 * 60 * 60

// capturedAt uses the server's tag precedence and Android duration correction.
func capturedAt(row map[string]any) *time.Time {
	// 1. Composite:SubSecDateTimeOriginal already combines DateTimeOriginal and
	// OffsetTimeOriginal (and sub-seconds, when present) into one string.
	if s := valString(row, "Composite:SubSecDateTimeOriginal"); s != "" {
		if t, ok := parseExifOffsetTime(s); ok {
			return &t
		}
	}

	// 2. EXIF:DateTimeOriginal + EXIF:OffsetTimeOriginal.
	dto := valString(row, "EXIF:DateTimeOriginal")
	if dto != "" {
		if offset := valString(row, "EXIF:OffsetTimeOriginal"); offset != "" {
			if t, ok := parseExifOffsetTime(dto + offset); ok {
				return &t
			}
		}
	}

	// 3. Sony XAVC NRT XML (XML:CreationDateValue) and Apple QuickTime/Keys
	// CreationDate (both carry an explicit offset).
	for _, key := range []string{"XML:CreationDateValue", "QuickTime:CreationDate", "Keys:CreationDate"} {
		if s := valString(row, key); s != "" {
			if t, ok := parseExifOffsetTime(s); ok {
				return &t
			}
		}
	}

	// 4. XMP:DateTimeOriginal / XMP-exif:DateTimeOriginal (offset if present).
	for _, key := range []string{"XMP:DateTimeOriginal", "XMP-exif:DateTimeOriginal"} {
		if s := valString(row, key); s != "" {
			if t, ok := parseExifOffsetTime(s); ok {
				return &t
			}
			if t, ok := parseExifLocalTime(s); ok {
				return &t
			}
		}
	}

	// 5. EXIF:DateTimeOriginal without an offset (UTC fallback until zone resolution).
	if dto != "" {
		if t, ok := parseExifLocalTime(dto); ok {
			return &t
		}
	}

	// 6. QuickTime:CreateDate, falling back to QuickTime:MediaCreateDate, as UTC.
	for _, key := range []string{"QuickTime:CreateDate", "QuickTime:MediaCreateDate"} {
		s := valString(row, key)
		if s == "" || s == "0000:00:00 00:00:00" {
			continue
		}
		t, ok := parseQuickTimeUTCTime(s)
		if !ok || t.Year() < earliestFileTimeYear {
			continue
		}
		if isAndroidVideo(row) {
			if dur, ok := valDurationSeconds(row, "QuickTime:Duration"); ok && dur > 0 && dur <= maxPlausibleVideoDurationSeconds {
				t = t.Add(-time.Duration(math.Round(dur)) * time.Second)
			}
		}
		return &t
	}

	return nil
}

// cameraMakeModelSources are the make/model tag pairs, in priority order --
// a port of branchDAM's probe.cameraMakeModelSources.
var cameraMakeModelSources = [][2]string{
	{"EXIF:Make", "EXIF:Model"},
	{"XML:DeviceManufacturer", "XML:DeviceModelName"},
	{"QuickTime:AndroidManufacturer", "QuickTime:AndroidModel"},
	{"QuickTime:Make", "QuickTime:Model"},
	{"Keys:Make", "Keys:Model"},
}

// cameraMakeModel is a port of branchDAM's probe.cameraMakeModel: the first
// pair carrying either value wins. DJI videos have none of them and name the
// camera only in QuickTime:Encoder, which is used when no pair is set, or
// to complete a pair that has just the same make.
func cameraMakeModel(row map[string]any) (cameraMake, cameraModel string) {
	encMake, encModel := djiEncoderMakeModel(row)
	for _, src := range cameraMakeModelSources {
		mk := strings.TrimSpace(valString(row, src[0]))
		md := strings.TrimSpace(valString(row, src[1]))
		if mk != "" || md != "" {
			if md == "" && encModel != "" && strings.EqualFold(mk, encMake) {
				md = encModel
			}
			return mk, md
		}
	}
	return encMake, encModel
}

// djiEncoderMakeModel splits a QuickTime:Encoder such as "DJI NEO2" into
// make and model. Any other encoder yields two empty strings.
func djiEncoderMakeModel(row map[string]any) (cameraMake, cameraModel string) {
	model, ok := strings.CutPrefix(strings.TrimSpace(valString(row, "QuickTime:Encoder")), "DJI ")
	model = strings.TrimSpace(model)
	if !ok || model == "" {
		return "", ""
	}
	return "DJI", model
}

// cameraSerialSources are the serial-number tags, in priority order -- a
// port of branchDAM's probe.cameraSerialSources. Canon video has only
// InternalSerialNumber, Sony XAVC only the XML tag. GoPro's
// QuickTime:CameraSerialNumber is left out on purpose, as the server does.
var cameraSerialSources = []string{
	"EXIF:SerialNumber",
	"MakerNotes:SerialNumber",
	"MakerNotes:InternalSerialNumber",
	"XML:DeviceSerialNo",
}

// cameraSerial is a port of branchDAM's probe.cameraSerial: the first real
// serial number in row, skipping placeholders.
func cameraSerial(row map[string]any) string {
	for _, key := range cameraSerialSources {
		if s := strings.TrimSpace(valString(row, key)); !isPlaceholderSerial(s) {
			return s
		}
	}
	return ""
}

// isPlaceholderSerial reports a value that names no body: empty, all zeros,
// or 4294967295 (0xFFFFFFFF, written by Sony XAVC).
func isPlaceholderSerial(s string) bool {
	return s == "4294967295" || strings.Trim(s, "0") == ""
}

func valString(row map[string]any, key string) string {
	v, ok := row[key]
	if !ok || v == nil {
		return ""
	}
	switch t := v.(type) {
	case string:
		return t
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64)
	default:
		return fmt.Sprint(t)
	}
}

func valFloatPtr(row map[string]any, key string) *float64 {
	v, ok := row[key]
	if !ok {
		return nil
	}
	f, ok := v.(float64)
	if !ok {
		return nil
	}
	return &f
}

// Exiftool wraps a resolved exiftool binary path plus a pooled exiftool
// subprocess, mirroring branchDAM's probe.Prober but scoped to only what
// this agent needs (read + sidecar merge; no WriteTags, no ffprobe/ffmpeg
// -- those stay server-side).
type Exiftool struct {
	path   string
	source string // ExiftoolSource* the path was resolved from
	pool   *exiftool.Pool
}

// NewExiftool resolves exiftool through ResolveExiftool with no configured path.
func NewExiftool() *Exiftool {
	return NewExiftoolAt("")
}

// NewExiftoolAt creates a pool for the executable ResolveExiftool picks.
func NewExiftoolAt(configuredPath string) *Exiftool {
	path, source := ResolveExiftool(configuredPath)
	if path == "" {
		return &Exiftool{}
	}
	return &Exiftool{path: path, source: source, pool: exiftool.NewPool(path)}
}

// HasExiftool reports whether exiftool was found at construction time.
func (e *Exiftool) HasExiftool() bool { return e.path != "" }

// Path returns the resolved exiftool binary path, or "" if unavailable.
func (e *Exiftool) Path() string { return e.path }

// Source returns where Path was resolved from (ExiftoolSourceConfigured,
// ExiftoolSourceBundled or ExiftoolSourcePath), or "" if unavailable.
func (e *Exiftool) Source() string { return e.source }

// Pool returns the pooled exiftool subprocess manager backing this
// Exiftool, or nil if none was constructed (e.g. exiftool unavailable, or
// this Exiftool was built as a bare struct literal rather than through
// NewExiftool/NewExiftoolAt -- a pattern this package's own tests use).
// Used by internal/phash.Extract, which takes the pool directly rather
// than depending on this type.
func (e *Exiftool) Pool() *exiftool.Pool { return e.pool }

// Close terminates every pooled exiftool subprocess. Safe to call on an
// Exiftool with no pool (e.g. exiftool unavailable).
func (e *Exiftool) Close() {
	if e.pool != nil {
		e.pool.Close()
	}
}

// Close releases the Engine's pooled exiftool processes. The tray calls
// it (through Runner.Reconfigure) on an Engine a settings reload has
// replaced; without it every reload leaked a pool. Safe on an Engine
// without exiftool, and safe to call more than once.
func (e *Engine) Close() {
	if e != nil && e.Exiftool != nil {
		e.Exiftool.Close()
	}
}

// execute runs exiftool with args through the pool when one is set,
// falling back to a plain one-shot fork otherwise -- the latter keeps a
// bare &Exiftool{path: ...} literal (as this package's own tests build)
// working without requiring every call site to go through a constructor.
func (e *Exiftool) execute(ctx context.Context, args []string) ([]byte, error) {
	if e.pool != nil {
		return e.pool.Execute(ctx, args)
	}
	cmd := exec.CommandContext(ctx, e.path, args...) //nolint:gosec // path is a resolved exiftool binary, args are caller-built
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("exiftool fork %v: %w (stderr: %s)", args, err, stderr.String())
	}
	return stdout.Bytes(), nil
}

// Exif runs exiftool against path, merges a sibling .xmp sidecar's tags
// (sidecar-wins) when one exists, and extracts exactly the promoted-column
// fields. Returns ErrExiftoolUnavailable if exiftool wasn't found.
func (e *Exiftool) Exif(ctx context.Context, path string) (*ExifResult, error) {
	if !e.HasExiftool() {
		return nil, ErrExiftoolUnavailable
	}

	stdout, err := e.execute(ctx, exiftoolArgs(path))
	if err != nil {
		return nil, fmt.Errorf("ingest: exiftool %s: %w", path, err)
	}

	var rows []map[string]any
	if err := json.Unmarshal(stdout, &rows); err != nil {
		return nil, fmt.Errorf("ingest: parse exiftool output for %s: %w", path, err)
	}
	if len(rows) == 0 {
		return nil, fmt.Errorf("ingest: exiftool returned no result for %s", path)
	}
	row := rows[0]

	if sidecar, ok := e.readSidecarRow(ctx, path); ok {
		mergeSidecarRow(row, sidecar)
	}

	cameraMake, cameraModel := cameraMakeModel(row)

	result := &ExifResult{
		CameraMake:         cameraMake,
		CameraModel:        cameraModel,
		CameraSerial:       cameraSerial(row),
		LensModel:          valString(row, "EXIF:LensModel"),
		OriginalDocumentID: valString(row, "XMP:OriginalDocumentID"),
		DocumentID:         valString(row, "XMP:DocumentID"),
		DerivedFromID:      valString(row, "XMP:DerivedFrom"),
		GPSLatitude:        valFloatPtr(row, "Composite:GPSLatitude"),
		GPSLongitude:       valFloatPtr(row, "Composite:GPSLongitude"),
	}
	result.CapturedAt = capturedAt(row)
	return result, nil
}

// readExif is the per-file metadata read every ingest mode shares: nil when
// exiftool is unavailable or fails, which never fails the file. A failure is
// logged unless the caller's own ctx ended.
func (e *Engine) readExif(ctx context.Context, path string) *ExifResult {
	if e.Exiftool == nil || !e.Exiftool.HasExiftool() {
		return nil
	}
	res, err := e.Exiftool.Exif(ctx, path)
	if err != nil {
		if ctx.Err() == nil {
			slog.Warn("ingest: exiftool read failed; importing without EXIF",
				"file", agentlog.Sanitize(path), "err", agentlog.Sanitize(err.Error()))
		}
		return nil
	}
	return res
}

// readSidecarRow mirrors branchDAM's probe.readSidecarRow: a fixed-point
// guard against path itself already being .xmp, os.Lstat (never follows a
// symlink) + Mode().IsRegular() (rejects a FIFO that would otherwise hang
// exiftool), and a second exiftool invocation through the exact same
// never-writes argv.
func (e *Exiftool) readSidecarRow(ctx context.Context, path string) (map[string]any, bool) {
	if cardFileExt(path) == "xmp" {
		return nil, false
	}

	sidecar, ok := sidecarPath(path)
	if !ok {
		return nil, false
	}

	stdout, err := e.execute(ctx, exiftoolArgs(sidecar))
	if err != nil {
		return nil, false
	}

	var rows []map[string]any
	if err := json.Unmarshal(stdout, &rows); err != nil || len(rows) == 0 {
		return nil, false
	}
	return rows[0], true
}
