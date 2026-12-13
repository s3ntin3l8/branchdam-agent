package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSettleSecsDefaultsAndExplicitZero(t *testing.T) {
	dir := t.TempDir()

	// Absent settleSecs defaults to DefaultSettleSecs (10).
	absentPath := filepath.Join(dir, "absent.yaml")
	if err := os.WriteFile(absentPath, []byte("ingest: {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(absentPath)
	if err != nil {
		t.Fatalf("Load absent: %v", err)
	}
	if cfg.Ingest.SettleSecs != nil {
		t.Fatalf("SettleSecs = %v, want nil when absent", *cfg.Ingest.SettleSecs)
	}
	if got := cfg.Ingest.EffectiveSettleSecs(); got != DefaultSettleSecs {
		t.Errorf("EffectiveSettleSecs() = %d, want %d", got, DefaultSettleSecs)
	}

	// Explicit 0 disables the wait.
	zeroPath := filepath.Join(dir, "zero.yaml")
	if err := os.WriteFile(zeroPath, []byte("ingest:\n  settleSecs: 0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err = Load(zeroPath)
	if err != nil {
		t.Fatalf("Load zero: %v", err)
	}
	if cfg.Ingest.SettleSecs == nil || *cfg.Ingest.SettleSecs != 0 {
		t.Fatalf("SettleSecs = %v, want &0", cfg.Ingest.SettleSecs)
	}
	if got := cfg.Ingest.EffectiveSettleSecs(); got != 0 {
		t.Errorf("EffectiveSettleSecs() = %d, want 0", got)
	}

	// Negative fails validation.
	neg := -1
	bad := Config{
		AgentID: "ws-1",
		Server:  ServerConfig{BaseURL: "https://example.com", APIKey: "k"},
		Ingest:  IngestConfig{SettleSecs: &neg},
	}
	found := false
	for _, p := range bad.Validate() {
		if p.Field == "ingest.settleSecs" {
			found = true
		}
	}
	if !found {
		t.Errorf("Validate() did not report ingest.settleSecs for negative value")
	}
}
