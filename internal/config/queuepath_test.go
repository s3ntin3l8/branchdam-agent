package config

import (
	"os"
	"path/filepath"
	"testing"
)

// isolateConfigDir points os.UserConfigDir at dir on every platform and
// returns the directory config.yaml (and the default queue.db) resolve to.
func isolateConfigDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, k := range []string{"XDG_CONFIG_HOME", "HOME", "AppData"} {
		t.Setenv(k, dir)
	}
	p, err := DefaultPath()
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Dir(p)
}

func TestQueueDBPath(t *testing.T) {
	cfgDir := isolateConfigDir(t)
	f, tr := false, true

	if got, want := (Config{}).QueueDBPath(), filepath.Join(cfgDir, "queue.db"); got != want {
		t.Errorf("default QueueDBPath() = %q, want %q", got, want)
	}
	if (Config{}).QueueDBPathExplicit() {
		t.Error("QueueDBPathExplicit() = true for the default")
	}
	explicit := Config{Offline: OfflineConfig{QueueDBPath: "/state/queue.db"}}
	if got := explicit.QueueDBPath(); got != "/state/queue.db" || !explicit.QueueDBPathExplicit() {
		t.Errorf("explicit QueueDBPath() = %q (explicit=%v)", got, explicit.QueueDBPathExplicit())
	}
	padded := Config{Offline: OfflineConfig{QueueDBPath: "  /state/queue.db "}}
	if got := padded.QueueDBPath(); got != "/state/queue.db" {
		t.Errorf("padded QueueDBPath() = %q, want the trimmed path", got)
	}
	on := Config{Offline: OfflineConfig{QueueEnabled: &tr}}
	if got := on.QueueDBPath(); got != filepath.Join(cfgDir, "queue.db") {
		t.Errorf("queueEnabled: true QueueDBPath() = %q", got)
	}
	for _, c := range []Config{
		{Offline: OfflineConfig{QueueEnabled: &f}},
		{Offline: OfflineConfig{QueueEnabled: &f, QueueDBPath: "/state/queue.db"}},
	} {
		if got := c.QueueDBPath(); got != "" {
			t.Errorf("queueEnabled: false QueueDBPath() = %q, want none", got)
		}
		if c.QueueDBPathExplicit() {
			t.Error("QueueDBPathExplicit() = true with the queue off")
		}
	}
}

func TestQueueEnabledLoadsFromYAML(t *testing.T) {
	isolateConfigDir(t)
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("offline:\n  queueEnabled: false\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Offline.QueueOn() || cfg.QueueDBPath() != "" {
		t.Errorf("QueueOn() = %v, QueueDBPath() = %q, want the queue off", cfg.Offline.QueueOn(), cfg.QueueDBPath())
	}
}
