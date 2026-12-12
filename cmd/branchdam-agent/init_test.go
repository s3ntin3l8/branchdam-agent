package main

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"

	"github.com/s3ntin3l8/branchdam-agent/internal/config"
)

func TestRunInitCmdWritesStarterConfig(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")

	t.Setenv("USER", "alice") // expanded by the linux starter's cardRoots

	got := runInitCmd([]string{"-config", path})
	if got != 0 {
		t.Fatalf("runInitCmd = %d, want 0", got)
	}

	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("Load written config: %v", err)
	}
	if cfg.Server.BaseURL != "" {
		t.Error("expected empty server.baseUrl in the starter config (configured via tray Settings)")
	}
	if problem := firstBlockingProblem(cfg); problem != nil {
		t.Errorf("starter config should have no blocking Validate() problems, got %s", problem)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); runtime.GOOS != "windows" && perm != 0o600 {
		t.Errorf("expected mode 0600 (an operator may hand-edit a real secret into this file), got %o", perm)
	}
}

func TestRunInitCmdRefusesToOverwriteWithoutForce(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte("agentId: pre-existing\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	got := runInitCmd([]string{"-config", path})
	if got != 1 {
		t.Fatalf("runInitCmd = %d, want 1 (refuse to overwrite)", got)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "agentId: pre-existing\n" {
		t.Error("existing config was overwritten despite missing -force")
	}
}

func TestRunInitCmdForceOverwrites(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte("agentId: pre-existing\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	got := runInitCmd([]string{"-config", path, "-force"})
	if got != 0 {
		t.Fatalf("runInitCmd = %d, want 0", got)
	}

	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.AgentID == "pre-existing" {
		t.Error("expected -force to overwrite the pre-existing config")
	}
}

func TestRunInitCmdCreatesParentDirectory(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "nested", "sub", "config.yaml")

	got := runInitCmd([]string{"-config", path})
	if got != 0 {
		t.Fatalf("runInitCmd = %d, want 0", got)
	}
	if _, err := os.Stat(path); err != nil {
		t.Errorf("expected config to exist at %s: %v", path, err)
	}
}

func TestWriteStarterConfigCardRootsPerPlatform(t *testing.T) {
	if n := bytes.Count(starterConfigYAML, []byte(starterCardRootsLine)); n != 1 {
		t.Fatalf("starter config has %d %q lines, want 1", n, starterCardRootsLine)
	}
	t.Setenv("USER", "alice")

	for _, tc := range []struct {
		goos     string
		line     string
		literal  []string
		expanded []string
	}{
		{"darwin", `  cardRoots: ["/Volumes"]`, []string{"/Volumes"}, []string{"/Volumes"}},
		{
			"linux", `  cardRoots: ["/media/${USER}", "/run/media/${USER}"]`,
			[]string{"/media/${USER}", "/run/media/${USER}"},
			[]string{"/media/alice", "/run/media/alice"},
		},
		{"windows", starterCardRootsLine, nil, nil},
	} {
		t.Run(tc.goos, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := writeStarterConfigFor(path, tc.goos); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			// Everything but the cardRoots line is the embedded file.
			want := bytes.Replace(starterConfigYAML, []byte(starterCardRootsLine), []byte(tc.line), 1)
			if !bytes.Equal(data, want) {
				t.Errorf("written config:\n%s\nwant:\n%s", data, want)
			}

			literal, err := config.LoadUnexpanded(path)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(literal.Ingest.CardRoots, tc.literal) {
				t.Errorf("cardRoots in file = %q, want %q", literal.Ingest.CardRoots, tc.literal)
			}
			cfg, err := config.Load(path)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(cfg.Ingest.CardRoots, tc.expanded) {
				t.Errorf("loaded cardRoots = %q, want %q", cfg.Ingest.CardRoots, tc.expanded)
			}
			if problem := firstBlockingProblem(cfg); problem != nil {
				t.Errorf("starter config has a blocking problem: %s", problem)
			}
		})
	}
}

func TestEnsureStarterConfigLeavesExistingFileAlone(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	const existing = "agentId: pre-existing\ningest:\n  cardRoots: []\n"
	if err := os.WriteFile(path, []byte(existing), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ensureStarterConfig(path); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != existing {
		t.Errorf("existing config was rewritten:\n%s", data)
	}
}

func TestEnsureStarterConfigWritesWhenMissing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "config.yaml")
	if err := ensureStarterConfig(path); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(data, starterConfigFor(runtime.GOOS)) {
		t.Errorf("unexpected starter config:\n%s", data)
	}
}

// A Docker container, cron job or system unit may have no USER; a starter
// config written there must not carry a placeholder that `pair` rejects.
func TestWriteStarterConfigLinuxWithoutUser(t *testing.T) {
	for _, unset := range []bool{true, false} {
		t.Setenv("USER", "") // registers the restore
		if unset {
			if err := os.Unsetenv("USER"); err != nil {
				t.Fatal(err)
			}
		}
		path := filepath.Join(t.TempDir(), "config.yaml")
		if err := writeStarterConfigFor(path, "linux"); err != nil {
			t.Fatal(err)
		}
		cfg, err := config.Load(path)
		if err != nil {
			t.Fatal(err)
		}
		if len(cfg.Ingest.CardRoots) != 0 {
			t.Errorf("unset=%v: cardRoots = %q, want none", unset, cfg.Ingest.CardRoots)
		}
		if problem := firstBlockingProblem(cfg); problem != nil {
			t.Errorf("unset=%v: blocking problem: %s", unset, problem)
		}
	}
}
