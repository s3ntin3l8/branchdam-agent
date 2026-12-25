package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/config"
	"github.com/s3ntin3l8/branchdam-agent/internal/ingest"
	"github.com/s3ntin3l8/branchdam-agent/internal/tray"
)

// noopIngester satisfies tray.Ingester without touching a real card or
// server -- these tests are about configSettings' own logic (persistence,
// reload, restart-required diffing), not ingest behavior.
type noopIngester struct{}

func (noopIngester) IngestCard(_ context.Context, _ string) (ingest.CardResult, error) {
	return ingest.CardResult{}, nil
}

func (noopIngester) IngestCardOffline(_ context.Context, _ string) (ingest.OfflineCardResult, error) {
	return ingest.OfflineCardResult{}, nil
}

func settingsTestFixture(t *testing.T) (path string, cfg config.Config, runner *tray.Runner) {
	t.Helper()
	dir := t.TempDir()
	path = filepath.Join(dir, "config.yaml")
	content := "" +
		"server:\n" +
		"  baseUrl: \"http://localhost:8080\"\n" +
		"  apiKey: \"0123456789abcdef0123456789abcdef\"\n" +
		"agentId: \"test-agent\"\n" +
		"ingest:\n" +
		"  archiveRoot: " + yamlQuote(filepath.Join(dir, "archive")) + "\n" +
		"  localEditRoot: " + yamlQuote(filepath.Join(dir, "local")) + "\n" +
		"  cardRoots:\n" +
		"    - " + yamlQuote(filepath.Join(dir, "cards")) + "\n" +
		"tray:\n" +
		"  statusAddr: \"127.0.0.1:38080\"\n"
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	runner = tray.NewRunner(noopIngester{}, cfg.Ingest.CardRoots, cfg.Ingest.LocalEditRoot)
	return path, cfg, runner
}

// editConfigFile does a literal string substitution directly on
// config.yaml, bypassing configSettings entirely -- simulating an
// operator's hand-edit, which Reload (and its RestartRequired diffing)
// must handle exactly as well as a menu-driven change.
func editConfigFile(t *testing.T, path, old, new string) {
	t.Helper()
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	edited := strings.Replace(string(content), old, new, 1)
	if edited == string(content) {
		t.Fatalf("editConfigFile: %q not found in %s", old, path)
	}
	if err := os.WriteFile(path, []byte(edited), 0o644); err != nil {
		t.Fatal(err)
	}
}

// A removable drive root (E:\ on Windows) with a card in it holds DCIM/ and
// is still a supported cardRoots entry: the detector treats it as the card.
func TestRejectCardAsCardRootAcceptsRemovableDriveRoot(t *testing.T) {
	drive := t.TempDir()
	if err := os.MkdirAll(filepath.Join(drive, "DCIM"), 0o755); err != nil {
		t.Fatal(err)
	}
	orig := isRemovableDriveRoot
	t.Cleanup(func() { isRemovableDriveRoot = orig })
	isRemovableDriveRoot = func(path string) bool { return path == drive }

	if err := rejectCardAsCardRoot([]string{drive}); err != nil {
		t.Errorf("removable drive root rejected: %v", err)
	}
}

func TestSplitCommaPaths(t *testing.T) {
	cases := []struct {
		input string
		want  []string
	}{
		{"", nil},
		{"   ", nil},
		{",,", nil},
		{"/a, /b, /c", []string{"/a", "/b", "/c"}},
		{"  /a  ,  /b  ", []string{"/a", "/b"}},
		{"/single", []string{"/single"}},
	}
	for _, tc := range cases {
		got := splitCommaPaths(tc.input)
		if !slices.Equal(got, tc.want) {
			t.Errorf("splitCommaPaths(%q) = %v, want %v", tc.input, got, tc.want)
		}
	}
}

func TestMissingRequiredFieldsByIngestMode(t *testing.T) {
	base := config.Config{
		Server:  config.ServerConfig{BaseURL: "https://branchdam.example", APIKey: "0123456789abcdef0123456789abcdef"},
		AgentID: "workstation-01",
		Ingest:  config.IngestConfig{LocalEditRoot: "/edit"},
	}

	t.Run("dual write requires archive and mapping", func(t *testing.T) {
		cfg := base
		cfg.Ingest.UploadStream = new(false)
		got := missingRequiredFields(cfg)
		want := []string{"ingest.archiveRoot", "pathMappings"}
		if !slices.Equal(got, want) {
			t.Fatalf("missingRequiredFields() = %v, want %v", got, want)
		}
		if !archiveRootRequired(cfg) {
			t.Error("archiveRootRequired() = false, want true (must agree with missingRequiredFields above)")
		}
	})

	t.Run("absent uploadStream without archiveRoot defaults to upload", func(t *testing.T) {
		if got := missingRequiredFields(base); len(got) != 0 {
			t.Fatalf("missingRequiredFields() = %v, want none", got)
		}
		if archiveRootRequired(base) {
			t.Error("archiveRootRequired() = true, want false (upload mode is the default)")
		}
	})

	t.Run("absent uploadStream with archiveRoot keeps NAS mode", func(t *testing.T) {
		cfg := base
		cfg.Ingest.ArchiveRoot = "/nas/archive"
		got := missingRequiredFields(cfg)
		if want := []string{"pathMappings"}; !slices.Equal(got, want) {
			t.Fatalf("missingRequiredFields() = %v, want %v", got, want)
		}
		if !archiveRootRequired(cfg) {
			t.Error("archiveRootRequired() = false, want true (an existing NAS install keeps NAS mode)")
		}
	})

	t.Run("direct upload does not require archive or mapping", func(t *testing.T) {
		cfg := base
		cfg.Ingest.UploadStream = new(true)
		if got := missingRequiredFields(cfg); len(got) != 0 {
			t.Fatalf("missingRequiredFields() = %v, want none", got)
		}
		if archiveRootRequired(cfg) {
			t.Error("archiveRootRequired() = true, want false (must agree with missingRequiredFields above)")
		}
	})

	t.Run("direct upload with offline queue does not require archive or mapping", func(t *testing.T) {
		cfg := base
		cfg.Ingest.UploadStream = new(true)
		cfg.Offline.QueueDBPath = "/state/queue.db"
		if got := missingRequiredFields(cfg); len(got) != 0 {
			t.Fatalf("missingRequiredFields() = %v, want none", got)
		}
		if archiveRootRequired(cfg) {
			t.Error("archiveRootRequired() = true, want false (must agree with missingRequiredFields above)")
		}
	})

	t.Run("agent id is required and whitespace is empty", func(t *testing.T) {
		cfg := base
		cfg.Ingest.UploadStream = new(true)
		cfg.AgentID = "  "
		if got := missingRequiredFields(cfg); !slices.Contains(got, "agentId") {
			t.Fatalf("missingRequiredFields() = %v, want agentId", got)
		}
		if serverConfigured(cfg) {
			t.Fatal("serverConfigured() = true with an empty agentId")
		}
	})
}

// holdRecordingIngester records which ingest path ran and the upload hold
// its context carried.
type holdRecordingIngester struct {
	online, offline int
	hold            ingest.HoldReason
}

func (h *holdRecordingIngester) IngestCard(ctx context.Context, _ string) (ingest.CardResult, error) {
	h.online++
	h.hold = ingest.UploadHoldOf(ctx)
	return ingest.CardResult{}, nil
}

func (h *holdRecordingIngester) IngestCardOffline(context.Context, string) (ingest.OfflineCardResult, error) {
	h.offline++
	return ingest.OfflineCardResult{}, nil
}

// TestDirectUploadQueueOutageIngestsWithUploadHold: upload mode with a
// queue and no archive config is complete, and a server outage at card
// insert runs IngestCard with an unreachable hold -- never the NAS-only
// IngestCardOffline, which would need ingest.archiveRoot and Tier-0.
func TestDirectUploadQueueOutageIngestsWithUploadHold(t *testing.T) {
	cfg := config.Config{
		Server:  config.ServerConfig{BaseURL: "https://branchdam.example", APIKey: "0123456789abcdef0123456789abcdef"},
		AgentID: "workstation-01",
		Ingest:  config.IngestConfig{LocalEditRoot: "/edit", UploadStream: new(true)},
		Offline: config.OfflineConfig{QueueDBPath: "/state/queue.db"},
	}
	missing := missingRequiredFields(cfg)
	if len(missing) != 0 {
		t.Fatalf("missingRequiredFields() = %v, want none", missing)
	}
	if err := tier0Problem(cfg); err != nil {
		t.Fatalf("tier0Problem() = %v, want nil in upload mode", err)
	}
	if offlineFallback(cfg) {
		t.Fatal("offlineFallback() = true in upload mode")
	}
	ing := &holdRecordingIngester{}
	runner := tray.NewRunner(ing, nil, cfg.Ingest.LocalEditRoot)
	runner.SetConfigIncomplete(false, nil)
	runner.SetArchiveProber(func(context.Context, string) (bool, ingest.HoldReason) { return false, "" })
	runner.SetUploadMode(cfg.Ingest.EffectiveUploadStream())
	runner.SetOfflineFallback(offlineFallback(cfg))

	summary := runner.TriggerIngest(context.Background(), "/media/card")
	if summary.Err != nil {
		t.Fatalf("TriggerIngest error = %v", summary.Err)
	}
	if ing.online != 1 || ing.offline != 0 || ing.hold != ingest.HoldUnreachable {
		t.Fatalf("online=%d offline=%d hold=%q, want one IngestCard with an unreachable hold", ing.online, ing.offline, ing.hold)
	}
}

// TestTier0RequiredOnlyForExplicitNASQueue: NAS mode keeps its old
// requirement for an explicit queueDbPath; the default queue and upload
// mode do not need Tier-0.
func TestTier0RequiredOnlyForExplicitNASQueue(t *testing.T) {
	f := false
	for _, tc := range []struct {
		name    string
		upload  bool
		path    string
		enabled *bool
		wantErr bool
	}{
		{"NAS explicit queue", false, "/state/queue.db", nil, true},
		{"NAS default queue", false, "", nil, false},
		{"NAS queue disabled", false, "/state/queue.db", &f, false},
		{"upload explicit queue", true, "/state/queue.db", nil, false},
		{"upload default queue", true, "", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.Config{
				Ingest:  config.IngestConfig{UploadStream: new(tc.upload)},
				Offline: config.OfflineConfig{QueueDBPath: tc.path, QueueEnabled: tc.enabled},
			}
			if err := tier0Problem(cfg); (err != nil) != tc.wantErr {
				t.Fatalf("tier0Problem() = %v, wantErr %v", err, tc.wantErr)
			}
			if offlineFallback(cfg) {
				t.Error("offlineFallback() = true with no tier0ContainerRoot")
			}
		})
	}
}

func TestResolveServerConfigDoesNotHandshakeWithoutAgentID(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	cfg := config.Config{
		Server: config.ServerConfig{
			BaseURL: srv.URL,
			APIKey:  "0123456789abcdef0123456789abcdef",
		},
		Ingest: config.IngestConfig{LocalEditRoot: "/edit", UploadStream: new(true)},
	}
	_, missing, _ := resolveServerConfig(context.Background(), &cfg, filepath.Join(t.TempDir(), "config.yaml"), time.Second, "")
	if calls.Load() != 0 {
		t.Fatalf("handshake calls = %d, want 0", calls.Load())
	}
	if !slices.Contains(missing, "agentId") {
		t.Fatalf("missing fields = %v, want agentId", missing)
	}
}

func TestParseResolvePathRewrites(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		want    []config.ResolvePathRewrite
		wantErr bool
	}{
		{
			name:  "single rule",
			input: `D:\Videos\:/storage/archive/videos/`,
			want:  []config.ResolvePathRewrite{{From: `D:\Videos\`, To: "/storage/archive/videos/"}},
		},
		{
			name:  "multiple rules",
			input: `D:\Videos\:/storage/archive/videos/, F:\:/storage/archive/`,
			want: []config.ResolvePathRewrite{
				{From: `D:\Videos\`, To: "/storage/archive/videos/"},
				{From: `F:\`, To: "/storage/archive/"},
			},
		},
		{
			name:  "empty",
			input: "",
			want:  nil,
		},
		{
			name:    "missing to path",
			input:   `D:\Videos\:`,
			wantErr: true,
		},
		{
			name:    "missing from path",
			input:   `:/storage`,
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseResolvePathRewrites(tt.input)
			if (err != nil) != tt.wantErr {
				t.Fatalf("parseResolvePathRewrites(%q) error = %v, wantErr %v", tt.input, err, tt.wantErr)
			}
			if len(got) != len(tt.want) {
				t.Fatalf("parseResolvePathRewrites(%q) = %v, want %v", tt.input, got, tt.want)
			}
			for i := range got {
				if got[i] != tt.want[i] {
					t.Errorf("parseResolvePathRewrites(%q)[%d] = %v, want %v", tt.input, i, got[i], tt.want[i])
				}
			}
		})
	}
}

func TestFormatResolvePathRewrites(t *testing.T) {
	tests := []struct {
		name string
		in   []config.ResolvePathRewrite
		want string
	}{
		{name: "nil", in: nil, want: ""},
		{name: "single", in: []config.ResolvePathRewrite{{From: `D:\Videos`, To: "/archive"}}, want: `D:\Videos:/archive`},
		{name: "multiple", in: []config.ResolvePathRewrite{{From: `D:\`, To: "/a"}, {From: `F:\`, To: "/b"}}, want: `D:\:/a, F:\:/b`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := formatResolvePathRewrites(tt.in); got != tt.want {
				t.Errorf("formatResolvePathRewrites = %q, want %q", got, tt.want)
			}
		})
	}
}
