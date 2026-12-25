package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func loadYAML(t *testing.T, body string) Config {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	return cfg
}

func TestValidateWarnsAboutUnknownKeys(t *testing.T) {
	cfg := loadYAML(t, `agentId: ws
ingest:
  pauseUploadsOnMetered: true
  localEditRoot: /edit
pauseUploadOnMetered: true
`)
	if cfg.AgentID != "ws" || cfg.Ingest.LocalEditRoot != "/edit" {
		t.Errorf("known keys not loaded: %+v", cfg)
	}

	got := map[string]string{}
	for _, p := range cfg.Validate() {
		if !p.Advisory() {
			t.Errorf("unexpected blocking problem: %s", p)
		}
		got[p.Field] = p.Message
	}
	for key, line := range map[string]string{"pauseUploadsOnMetered": "line 3 ", "pauseUploadOnMetered": "line 5 "} {
		if !strings.Contains(got[key], line) {
			t.Errorf("problem for %q = %q, want one naming %s", key, got[key], line)
		}
	}
}

func TestShippedAndEmptyConfigsHaveNoUnknownKeys(t *testing.T) {
	example, err := os.ReadFile("../../config.example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	starter, err := os.ReadFile("../../cmd/branchdam-agent/assets/config.starter.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string][]byte{"example": example, "starter": starter, "empty": nil, "comment only": []byte("# nothing\n")} {
		if p := unknownKeyProblems(body); len(p) != 0 {
			t.Errorf("%s: %v", name, p)
		}
	}
}
