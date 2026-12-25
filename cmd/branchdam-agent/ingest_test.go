package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/config"
	"github.com/s3ntin3l8/branchdam-agent/internal/eject"
	"github.com/s3ntin3l8/branchdam-agent/internal/ingest"
	"github.com/s3ntin3l8/branchdam-agent/internal/queue"
)

func TestRunIngestOfflineRequiresArchiveContractInUploadMode(t *testing.T) {
	cfg := config.Config{
		Ingest:  config.IngestConfig{UploadStream: new(true), LocalEditRoot: "/edit"},
		Offline: config.OfflineConfig{QueueDBPath: "/state/queue.db", Tier0ContainerRoot: "/staging"},
	}
	if got := runIngestOffline(context.Background(), nil, cfg, "/media/card"); got != 1 {
		t.Fatalf("runIngestOffline() = %d, want 1 before copying without an archive contract", got)
	}
}

// TestRunIngestAllowedExtensionsFlag pins issue #159: the
// `-allowed-extensions` CLI flag on `branchdam-agent ingest` must
// override whatever's in config.yaml for the duration of that
// invocation. A non-empty comma-separated list narrows the walk to
// only matching extensions (case-insensitive, leading-dot optional),
// mirroring `internal/ingest/filter.go`'s normalization. Files with
// no extension are NOT filtered (Hermes review on #127: positive
// identification via isImageExt/isVideoExt is the safer default).
func TestRunIngestAllowedExtensionsFlag(t *testing.T) {
	var mu sync.Mutex
	var envelopes []map[string]any

	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/agent/events", func(w http.ResponseWriter, r *http.Request) {
		var env map[string]any
		_ = json.NewDecoder(r.Body).Decode(&env)
		mu.Lock()
		envelopes = append(envelopes, env)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"eventId":"evt-1"}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	dir := t.TempDir()
	cardRoot := filepath.Join(dir, "card")
	archiveRoot := filepath.Join(dir, "archive")
	if err := os.MkdirAll(archiveRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	localRoot := filepath.Join(dir, "local")
	if err := os.MkdirAll(cardRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	// Mixed extensions: only jpg and mp4 should reach /events.
	for _, name := range []string{
		"a.jpg", // allowed
		"b.MP4", // allowed (case)
		"c.txt", // filtered
		"d.png", // filtered
		"e",     // no ext -- NOT filtered (passes through to isImageExt/isVideoExt)
	} {
		if err := os.WriteFile(filepath.Join(cardRoot, name), []byte("bytes"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	cfgPath := filepath.Join(dir, "config.yaml")
	content := "" +
		"server:\n" +
		"  baseUrl: \"" + srv.URL + "\"\n" +
		"  apiKey: \"0123456789abcdef0123456789abcdef\"\n" +
		"agentId: \"test-agent\"\n" +
		"pathMappings:\n" +
		"  - workstationPath: " + yamlQuote(archiveRoot) + "\n" +
		"    containerPath: \"/storage/archive\"\n" +
		"ingest:\n" +
		"  archiveRoot: " + yamlQuote(archiveRoot) + "\n" +
		"  localEditRoot: " + yamlQuote(localRoot) + "\n" +
		"  pathTemplate: \"{original_name}\"\n"
	if err := os.WriteFile(cfgPath, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	// Mixed-case list with leading-dot variants to exercise normalization.
	got := run([]string{
		"ingest",
		"-config", cfgPath,
		"-card", cardRoot,
		"-timeout", "30s",
		"-allowed-extensions", ".JPG, mp4, .PNG-noop",
	})
	if got != 0 {
		t.Fatalf("run([ingest -allowed-extensions]) = %d, want 0", got)
	}

	mu.Lock()
	defer mu.Unlock()
	// 2 submitted (a.jpg + b.MP4) + 1 no-ext (e). txt and png filtered.
	// .PNG-noop isn't a real file extension on disk -- included to confirm
	// the parser doesn't choke on syntactically-valid-but-noisy values.
	if len(envelopes) != 3 {
		names := make([]string, 0, len(envelopes))
		for _, env := range envelopes {
			payloadStr, _ := env["payload"].(string)
			var p map[string]any
			_ = json.Unmarshal([]byte(payloadStr), &p)
			names = append(names, fmt.Sprintf("%v", p["fileName"]))
		}
		t.Fatalf("got %d envelopes, want 3 (a.jpg, b.MP4, e); saw: %v", len(envelopes), names)
	}
	for _, env := range envelopes {
		payloadStr, ok := env["payload"].(string)
		if !ok {
			t.Fatalf("payload is not a JSON string: %T", env["payload"])
		}
		var p map[string]any
		if err := json.Unmarshal([]byte(payloadStr), &p); err != nil {
			t.Fatalf("payload does not parse: %v", err)
		}
		name, _ := p["fileName"].(string)
		switch name {
		case "a.jpg", "b.MP4", "e":
			// allowed
		default:
			t.Errorf("unexpected file reached server: %q", name)
		}
	}
}

// TestRunIngestAllowedExtensionsFlagNotSet pins regression: when the
// flag is absent, config.yaml's allowedExtensions (here, empty) is
// used unchanged -- no override behavior. Mirrors the
// #100 default behavior pinned by TestIngestCardAllowedExtensionsAcceptsAllWhenEmpty.
func TestRunIngestAllowedExtensionsFlagNotSet(t *testing.T) {
	var mu sync.Mutex
	var envelopes []map[string]any

	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/agent/events", func(w http.ResponseWriter, r *http.Request) {
		var env map[string]any
		_ = json.NewDecoder(r.Body).Decode(&env)
		mu.Lock()
		envelopes = append(envelopes, env)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"eventId":"evt-1"}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	dir := t.TempDir()
	cardRoot := filepath.Join(dir, "card")
	archiveRoot := filepath.Join(dir, "archive")
	if err := os.MkdirAll(archiveRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	localRoot := filepath.Join(dir, "local")
	if err := os.MkdirAll(cardRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	// Both files are valid media; with no flag and empty config list,
	// the walk accepts both (Hermes: empty list = "accept all").
	for _, name := range []string{"a.jpg", "b.mp4"} {
		if err := os.WriteFile(filepath.Join(cardRoot, name), []byte("bytes"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	cfgPath := filepath.Join(dir, "config.yaml")
	content := "" +
		"server:\n" +
		"  baseUrl: \"" + srv.URL + "\"\n" +
		"  apiKey: \"0123456789abcdef0123456789abcdef\"\n" +
		"agentId: \"test-agent\"\n" +
		"pathMappings:\n" +
		"  - workstationPath: " + yamlQuote(archiveRoot) + "\n" +
		"    containerPath: \"/storage/archive\"\n" +
		"ingest:\n" +
		"  archiveRoot: " + yamlQuote(archiveRoot) + "\n" +
		"  localEditRoot: " + yamlQuote(localRoot) + "\n" +
		"  pathTemplate: \"{original_name}\"\n"
	if err := os.WriteFile(cfgPath, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	got := run([]string{"ingest", "-config", cfgPath, "-card", cardRoot, "-timeout", "30s"})
	if got != 0 {
		t.Fatalf("run([ingest]) = %d, want 0", got)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(envelopes) != 2 {
		t.Fatalf("got %d envelopes, want 2 (no flag, empty config list = accept all)", len(envelopes))
	}
}

// TestRunIngestAgainstRealHTTPServer exercises the full ingest stack --
// config.Load, branchdam.New, ingest.Engine, and a real POST
// /api/v1/agent/events -- against a fixture card containing one file, the
// same "wiring bug would fail here" rationale as
// TestRunPreflightAgainstRealHTTPServer above.
func TestRunIngestAgainstRealHTTPServer(t *testing.T) {
	var mu sync.Mutex
	var envelopes []map[string]any

	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/agent/events", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("expected POST, got %s", r.Method)
		}
		var env map[string]any
		if err := json.NewDecoder(r.Body).Decode(&env); err != nil {
			t.Errorf("decode envelope: %v", err)
		}
		mu.Lock()
		envelopes = append(envelopes, env)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"eventId":"evt-1"}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	dir := t.TempDir()
	cardRoot := filepath.Join(dir, "card")
	archiveRoot := filepath.Join(dir, "archive")
	if err := os.MkdirAll(archiveRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	localRoot := filepath.Join(dir, "local")
	if err := os.MkdirAll(cardRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cardRoot, "IMG_0001.jpg"), []byte("fixture-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfgPath := filepath.Join(dir, "config.yaml")
	content := "" +
		"server:\n" +
		"  baseUrl: \"" + srv.URL + "\"\n" +
		"  apiKey: \"0123456789abcdef0123456789abcdef\"\n" +
		"agentId: \"test-agent\"\n" +
		"pathMappings:\n" +
		"  - workstationPath: " + yamlQuote(archiveRoot) + "\n" +
		"    containerPath: \"/storage/archive\"\n" +
		"ingest:\n" +
		"  archiveRoot: " + yamlQuote(archiveRoot) + "\n" +
		"  localEditRoot: " + yamlQuote(localRoot) + "\n" +
		"  pathTemplate: \"{original_name}\"\n"
	if err := os.WriteFile(cfgPath, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	got := run([]string{"ingest", "-config", cfgPath, "-card", cardRoot, "-timeout", "30s"})
	if got != 0 {
		t.Fatalf("run([ingest]) = %d, want 0", got)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(envelopes) != 1 {
		t.Fatalf("got %d event envelopes, want 1", len(envelopes))
	}
	env := envelopes[0]
	if env["agentId"] != "test-agent" {
		t.Errorf("agentId = %v, want test-agent", env["agentId"])
	}
	if env["eventType"] != "EVENT_NODE_CREATED" {
		t.Errorf("eventType = %v, want EVENT_NODE_CREATED", env["eventType"])
	}
	payloadStr, ok := env["payload"].(string)
	if !ok {
		t.Fatalf("payload is not a JSON string (double-encoding violated): %T", env["payload"])
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(payloadStr), &payload); err != nil {
		t.Fatalf("payload does not parse as JSON: %v", err)
	}
	if payload["filePath"] != "/storage/archive/IMG_0001.jpg" {
		t.Errorf("filePath = %v, want /storage/archive/IMG_0001.jpg", payload["filePath"])
	}

	if _, err := os.Stat(filepath.Join(archiveRoot, "IMG_0001.jpg")); err != nil {
		t.Errorf("archive destination missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(localRoot, "IMG_0001.jpg")); err != nil {
		t.Errorf("local destination missing: %v", err)
	}
}

func TestRunIngestMissingCardFlag(t *testing.T) {
	if got := run([]string{"ingest", "-config", "config.yaml"}); got != 2 {
		t.Errorf("run([ingest] without -card) = %d, want 2", got)
	}
}

func TestRunIngestCollisionMultiSubdir(t *testing.T) {
	var mu sync.Mutex
	var envelopes []map[string]any

	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/agent/events", func(w http.ResponseWriter, r *http.Request) {
		var env map[string]any
		_ = json.NewDecoder(r.Body).Decode(&env)
		mu.Lock()
		envelopes = append(envelopes, env)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"eventId":"evt-1"}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	dir := t.TempDir()
	cardRoot := filepath.Join(dir, "card")
	sub1 := filepath.Join(cardRoot, "DCIM", "100")
	sub2 := filepath.Join(cardRoot, "DCIM", "101")
	archiveRoot := filepath.Join(dir, "archive")
	if err := os.MkdirAll(archiveRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	localRoot := filepath.Join(dir, "local")
	if err := os.MkdirAll(sub1, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(sub2, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub1, "DSC0001.JPG"), []byte("photo-1"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub2, "DSC0001.JPG"), []byte("photo-2"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfgPath := filepath.Join(dir, "config.yaml")
	content := "" +
		"server:\n" +
		"  baseUrl: \"" + srv.URL + "\"\n" +
		"  apiKey: \"0123456789abcdef0123456789abcdef\"\n" +
		"agentId: \"test-agent\"\n" +
		"pathMappings:\n" +
		"  - workstationPath: " + yamlQuote(archiveRoot) + "\n" +
		"    containerPath: \"/storage/archive\"\n" +
		"ingest:\n" +
		"  archiveRoot: " + yamlQuote(archiveRoot) + "\n" +
		"  localEditRoot: " + yamlQuote(localRoot) + "\n" +
		"  pathTemplate: \"{original_name}\"\n"
	if err := os.WriteFile(cfgPath, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	got := run([]string{"ingest", "-config", cfgPath, "-card", cardRoot, "-timeout", "30s"})
	if got != 0 {
		t.Fatalf("run([ingest]) = %d, want 0", got)
	}

	if _, err := os.Stat(filepath.Join(archiveRoot, "DSC0001.JPG")); err != nil {
		t.Errorf("expected DSC0001.JPG in archive: %v", err)
	}
	if _, err := os.Stat(filepath.Join(archiveRoot, "DSC0001_2.JPG")); err != nil {
		t.Errorf("expected DSC0001_2.JPG in archive: %v", err)
	}
}

func TestRunIngestUploadStreaming(t *testing.T) {
	var mu sync.Mutex
	var uploadCount int
	var handshakeCalled bool

	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/agent/handshake", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		handshakeCalled = true
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{
			"ok": true,
			"serverVersion": "0.12.0",
			"serverTimeUnix": 1756470000,
			"namingTemplate": "{yyyy}/{original_name}"
		}`))
	})
	mux.HandleFunc("/api/v1/agent/upload", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		uploadCount++
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{
			"nodeUuid": "018f-upload-uuid",
			"status": "UPLOADED",
			"bytesWritten": 12,
			"blake3Hash": "c69ee721fa225ae783156722ee0d67961d9f8c47b0715f3beda16fef9e82b3cf",
			"relativePath": "2026/PXL_0001.jpg"
		}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	dir := t.TempDir()
	cardRoot := filepath.Join(dir, "card")
	localRoot := filepath.Join(dir, "local")
	if err := os.MkdirAll(cardRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cardRoot, "PXL_0001.jpg"), []byte("sample-photo"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfgPath := filepath.Join(dir, "config.yaml")
	content := "" +
		"server:\n" +
		"  baseUrl: \"" + srv.URL + "\"\n" +
		"  apiKey: \"0123456789abcdef0123456789abcdef\"\n" +
		"agentId: \"test-agent\"\n" +
		"ingest:\n" +
		"  localEditRoot: " + yamlQuote(localRoot) + "\n"
	if err := os.WriteFile(cfgPath, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	got := run([]string{"ingest", "-config", cfgPath, "-card", cardRoot, "-upload", "-timeout", "30s"})
	if got != 0 {
		t.Fatalf("run([ingest -upload]) = %d, want 0", got)
	}

	mu.Lock()
	defer mu.Unlock()
	if !handshakeCalled {
		t.Error("expected handshake to be called")
	}
	if uploadCount != 1 {
		t.Errorf("uploadCount = %d, want 1", uploadCount)
	}

	// Local file should be created under localRoot / 2026 / PXL_0001.jpg
	localFile := filepath.Join(localRoot, "2026", "PXL_0001.jpg")
	data, err := os.ReadFile(localFile)
	if err != nil {
		t.Fatalf("read local file: %v", err)
	}
	if string(data) != "sample-photo" {
		t.Errorf("local file data = %q, want 'sample-photo'", string(data))
	}
}

// TestPrintOfflineIngestReportBucketsResumes pins the offline report's
// per-file buckets: a resume is printed and counted apart from fresh work,
// and a file that was neither copied nor resumed fails the run (exit 1,
// "NOT safe to eject") even without a per-file error.
func TestPrintOfflineIngestReportBucketsResumes(t *testing.T) {
	ok := ingest.OfflineCardResult{Files: []ingest.OfflineFileResult{
		{SourcePath: "/card/a.jpg", LocalPath: "/edit/a.jpg", NodeUUID: "n1", Queued: true},
		{SourcePath: "/card/b.jpg", LocalPath: "/edit/b.jpg", NodeUUID: "n2", Queued: true, AlreadyQueued: true, Duplicate: true},
	}}
	var buf bytes.Buffer
	if code := printOfflineIngestReport(&buf, "/card", ok, time.Second); code != 0 {
		t.Fatalf("exit code = %d, want 0\n%s", code, buf.String())
	}
	out := buf.String()
	for _, want := range []string{"[QUEUED] /card/a.jpg", "[RESUMED] /card/b.jpg [duplicate filename]", "1 queued, 1 resumed, 0 skipped, 0 failed", "safe to eject"} {
		if !strings.Contains(out, want) {
			t.Errorf("report missing %q:\n%s", want, out)
		}
	}

	bad := ingest.OfflineCardResult{Files: []ingest.OfflineFileResult{
		{SourcePath: "/card/a.jpg", Queued: true},
		{SourcePath: "/card/c.jpg"},
	}}
	buf.Reset()
	if code := printOfflineIngestReport(&buf, "/card", bad, time.Second); code != 1 {
		t.Fatalf("exit code = %d, want 1 when a file was neither copied nor resumed\n%s", code, buf.String())
	}
	if out := buf.String(); !strings.Contains(out, "[FAIL] /card/c.jpg") || !strings.Contains(out, "NOT safe to eject") {
		t.Errorf("report should fail /card/c.jpg and withhold eject:\n%s", out)
	}
}

func TestPrintOfflineIngestReportTrashedOnly(t *testing.T) {
	result := ingest.OfflineCardResult{Files: []ingest.OfflineFileResult{
		{SourcePath: "/card/a.jpg", Skipped: true, TrashedOnServer: true, SkipReason: "trashed on server"},
	}}
	var buf bytes.Buffer
	if code := printOfflineIngestReport(&buf, "/card", result, time.Second); code != 0 {
		t.Fatalf("exit code = %d, want 0\n%s", code, buf.String())
	}
	if out := buf.String(); !strings.Contains(out, "[SKIP] /card/a.jpg: trashed on server") ||
		!strings.Contains(out, "\nsafe to eject\n") || strings.Contains(out, "queue-drain") {
		t.Errorf("expected a trashed skip with no drain guidance:\n%s", out)
	}
}

// TestPrintIngestReportWithholdsEjectOnMeteredDeferral: a file whose
// upload was deferred on a metered connection still lives only on the card
// (and the edit SSD), so the report must not say "safe to eject" and must
// return false -- which is what gates `ingest`'s own auto-eject.
func TestPrintIngestReportWithholdsEjectOnMeteredDeferral(t *testing.T) {
	result := ingest.CardResult{Files: []ingest.FileResult{
		{SourcePath: "/card/a.jpg"},
		{SourcePath: "/card/b.jpg", Skipped: true, Deferred: true, Duplicate: true, SkipReason: "upload skipped on metered connection -- re-insert card to retry"},
	}}
	var buf bytes.Buffer
	if printIngestReport(&buf, "/card", result, time.Second) {
		t.Fatalf("printIngestReport returned ok=true with a deferred upload:\n%s", buf.String())
	}
	out := buf.String()
	for _, want := range []string{"[DEFERRED] /card/b.jpg [duplicate filename]", "1 submitted, 0 skipped, 1 deferred, 0 failed", "NOT safe to eject -- uploads deferred"} {
		if !strings.Contains(out, want) {
			t.Errorf("report missing %q:\n%s", want, out)
		}
	}
}

// TestMaybeAutoEjectOnlyEjectsCardVolumeRoots: the headless `ingest -card`
// auto-eject applies the tray's structural check, so a path that is the
// archive share, the edit SSD, a cardRoots parent or a folder inside a card
// is never ejected, whatever ingest.autoEject says.
func TestMaybeAutoEjectOnlyEjectsCardVolumeRoots(t *testing.T) {
	cfg := config.Config{}
	cfg.Ingest.AutoEject = true
	cfg.Ingest.CardRoots = []string{"/Volumes"}
	cfg.Ingest.ArchiveRoot = "/Volumes/NAS/archive"
	cfg.Ingest.LocalEditRoot = "/Volumes/EDIT/branchdam"

	cases := []struct {
		name      string
		autoEject bool
		cardRoots []string
		path      string
		want      bool
	}{
		{"card volume root", true, cfg.Ingest.CardRoots, "/Volumes/EOS_DIGITAL", true},
		{"autoEject off", false, cfg.Ingest.CardRoots, "/Volumes/EOS_DIGITAL", false},
		{"archive share", true, cfg.Ingest.CardRoots, "/Volumes/NAS", false},
		{"edit SSD", true, cfg.Ingest.CardRoots, "/Volumes/EDIT", false},
		{"cardRoots parent", true, cfg.Ingest.CardRoots, "/Volumes", false},
		{"folder inside a card", true, cfg.Ingest.CardRoots, "/Volumes/EOS_DIGITAL/DCIM", false},
		{"no cardRoots configured", true, nil, "/Volumes/EOS_DIGITAL", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := cfg
			c.Ingest.AutoEject = tc.autoEject
			c.Ingest.CardRoots = tc.cardRoots
			ejected := false
			var buf bytes.Buffer
			mounted := func(string) (bool, error) { return true, nil }
			maybeAutoEject(&buf, "ingest", c, tc.path, mounted, func(string) error { ejected = true; return nil })
			if ejected != tc.want {
				t.Errorf("ejected = %v, want %v (output %q)", ejected, tc.want, buf.String())
			}
			if tc.autoEject && !tc.want && !strings.Contains(buf.String(), "auto-eject skipped") {
				t.Errorf("a refused eject should say why, got %q", buf.String())
			}
		})
	}
}

// TestMaybeAutoEjectSkipsNonMountPoints: a folder under a cardRoots entry
// that is not itself a mount point is never ejected, and neither is a path
// whose check fails.
func TestMaybeAutoEjectSkipsNonMountPoints(t *testing.T) {
	root := t.TempDir()
	card := filepath.Join(root, "2026-12-12_A7IV")
	if err := os.Mkdir(card, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{}
	cfg.Ingest.AutoEject = true
	cfg.Ingest.CardRoots = []string{root}

	cases := []struct {
		name  string
		check func(string) (bool, error)
		want  string
	}{
		{"plain folder", eject.IsMountPoint, "is not a mount point"},
		{"check fails", func(string) (bool, error) { return true, errors.New("stat failed") }, "stat failed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			maybeAutoEject(&buf, "ingest", cfg, card, tc.check, func(string) error {
				t.Error("ejected a path that is not a mount point")
				return nil
			})
			if got := buf.String(); !strings.Contains(got, "auto-eject skipped") || !strings.Contains(got, tc.want) {
				t.Errorf("output %q, want a skip line naming %q", got, tc.want)
			}
		})
	}
}

// TestRunIngestQueuesRegistrationTheServerRejects: with offline.queueDbPath
// set, an online ingest whose EVENT_NODE_CREATED the server doesn't accept
// still succeeds -- both copies are verified -- and leaves the
// registration in queue.db for queue-drain.
func TestRunIngestQueuesRegistrationTheServerRejects(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/agent/events", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "drainer offline", http.StatusServiceUnavailable)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	dir := t.TempDir()
	cardRoot := filepath.Join(dir, "card")
	archiveRoot := filepath.Join(dir, "archive")
	if err := os.MkdirAll(archiveRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	localRoot := filepath.Join(dir, "local")
	queuePath := filepath.Join(dir, "queue.db")
	if err := os.MkdirAll(cardRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cardRoot, "IMG_0001.jpg"), []byte("fixture-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(dir, "config.yaml")
	content := "" +
		"server:\n" +
		"  baseUrl: \"" + srv.URL + "\"\n" +
		"  apiKey: \"0123456789abcdef0123456789abcdef\"\n" +
		"agentId: \"test-agent\"\n" +
		"pathMappings:\n" +
		"  - workstationPath: " + yamlQuote(archiveRoot) + "\n" +
		"    containerPath: \"/storage/archive\"\n" +
		"ingest:\n" +
		"  archiveRoot: " + yamlQuote(archiveRoot) + "\n" +
		"  localEditRoot: " + yamlQuote(localRoot) + "\n" +
		"  pathTemplate: \"{original_name}\"\n" +
		"offline:\n" +
		"  queueDbPath: " + yamlQuote(queuePath) + "\n" +
		"  tier0ContainerRoot: \"/storage/staging/test\"\n"
	if err := os.WriteFile(cfgPath, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	if got := run([]string{"ingest", "-config", cfgPath, "-card", cardRoot, "-timeout", "30s"}); got != 0 {
		t.Fatalf("run([ingest]) = %d, want 0: the file is archived and its registration queued", got)
	}

	store, err := queue.Open(queuePath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	rows, err := store.All(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Origin != queue.OriginOnline || rows[0].NodeCreatedStatus != queue.StatusPending ||
		rows[0].ArchiveContainerPath != "/storage/archive/IMG_0001.jpg" {
		t.Fatalf("queue rows = %+v, want one ONLINE row awaiting registration of /storage/archive/IMG_0001.jpg", rows)
	}
}

func inPlaceTestConfig(t *testing.T, baseURL string, extra string) (cfgPath, cardRoot, localRoot string) {
	t.Helper()
	dir := t.TempDir()
	cardRoot = filepath.Join(dir, "shoot")
	localRoot = filepath.Join(dir, "local")
	if err := os.MkdirAll(cardRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cardRoot, "PXL_0001.jpg"), []byte("sample-photo"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfgPath = filepath.Join(dir, "config.yaml")
	content := "server:\n" +
		"  baseUrl: \"" + baseURL + "\"\n" +
		"  apiKey: \"0123456789abcdef0123456789abcdef\"\n" +
		"agentId: \"test-agent\"\n" +
		"ingest:\n" +
		"  localEditRoot: " + yamlQuote(localRoot) + "\n" + extra
	if err := os.WriteFile(cfgPath, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return cfgPath, cardRoot, localRoot
}

// In place is upload mode only: NAS mode (uploadStream: false) and -offline
// are both refused with exit 2, before anything is read.
func TestRunIngestInPlaceRefusedInNASMode(t *testing.T) {
	cfgPath, cardRoot, _ := inPlaceTestConfig(t, "http://127.0.0.1:1", "  uploadStream: false\n  archiveRoot: /srv/archive\n")
	if got := run([]string{"ingest", "-config", cfgPath, "-card", cardRoot, "-in-place"}); got != 2 {
		t.Fatalf("run([ingest -in-place]) in NAS mode = %d, want 2", got)
	}
}

func TestRunIngestInPlaceRefusedWithOffline(t *testing.T) {
	cfgPath, cardRoot, _ := inPlaceTestConfig(t, "http://127.0.0.1:1", "")
	if got := run([]string{"ingest", "-config", cfgPath, "-card", cardRoot, "-in-place", "-offline"}); got != 2 {
		t.Fatalf("run([ingest -in-place -offline]) = %d, want 2", got)
	}
}

func TestRunIngestInPlaceUploadsWithoutLocalCopy(t *testing.T) {
	var mu sync.Mutex
	uploads := 0
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/agent/handshake", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok": true, "serverVersion": "0.12.0", "serverTimeUnix": 1756470000, "namingTemplate": "{yyyy}/{original_name}"}`))
	})
	mux.HandleFunc("/api/v1/agent/upload", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		uploads++
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = fmt.Fprintf(w, `{"nodeUuid": "n1", "status": "UPLOADED", "bytesWritten": 12, "blake3Hash": %q, "relativePath": "2026/PXL_0001.jpg"}`, r.Header.Get("X-Blake3-Hash"))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	cfgPath, cardRoot, localRoot := inPlaceTestConfig(t, srv.URL, "")

	if got := run([]string{"ingest", "-config", cfgPath, "-card", cardRoot, "-upload", "-in-place", "-timeout", "30s"}); got != 0 {
		t.Fatalf("run([ingest -in-place]) = %d, want 0", got)
	}
	mu.Lock()
	defer mu.Unlock()
	if uploads != 1 {
		t.Errorf("uploads = %d, want 1", uploads)
	}
	if entries, _ := os.ReadDir(localRoot); len(entries) != 0 {
		t.Errorf("localEditRoot has %d entries, want none", len(entries))
	}
}

func TestPrintInPlaceReport(t *testing.T) {
	res := ingest.CardResult{Files: []ingest.FileResult{
		{SourcePath: "/f/a.jpg", NodeUUID: "n1", ArchivePath: "2026/a.jpg"},
		{SourcePath: "/f/b.jpg", Skipped: true, SkipReason: "deduplicated: the server already holds this file"},
		{SourcePath: "/f/c.jpg", Skipped: true, Deferred: true, SkipReason: "not uploaded: server unreachable -- run the import again later"},
	}}
	var buf bytes.Buffer
	if printInPlaceReport(&buf, "/f", res, time.Second) {
		t.Error("a file that was not uploaded must make the run not OK")
	}
	out := buf.String()
	for _, want := range []string{"1 uploaded", "1 not uploaded", "[NOT UPLOADED] /f/c.jpg", "were not queued"} {
		if !strings.Contains(out, want) {
			t.Errorf("report missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "safe to eject") {
		t.Errorf("an in-place report never says safe to eject:\n%s", out)
	}
}

func TestIngestContextLimit(t *testing.T) {
	ctx, cancel := ingestContext(0)
	defer cancel()
	if _, ok := ctx.Deadline(); ok {
		t.Error("ingestContext(0) has a deadline, want no limit")
	}

	negative, cancelNegative := ingestContext(-time.Second)
	defer cancelNegative()
	if _, ok := negative.Deadline(); ok {
		t.Error("ingestContext(-1s) has a deadline, want no limit")
	}

	limited, cancelLimited := ingestContext(time.Nanosecond)
	defer cancelLimited()
	<-limited.Done()

	var buf bytes.Buffer
	reportIngestTimeout(&buf, limited, time.Nanosecond)
	if !strings.Contains(buf.String(), "-timeout limit of 1ns expired") {
		t.Errorf("expired limit message = %q, want it to name -timeout", buf.String())
	}

	buf.Reset()
	reportIngestTimeout(&buf, ctx, 0)
	cancel()
	reportIngestTimeout(&buf, ctx, 0)
	if buf.Len() != 0 {
		t.Errorf("message without an expired limit: %q", buf.String())
	}
}
