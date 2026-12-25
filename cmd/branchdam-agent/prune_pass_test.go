package main

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
	"github.com/s3ntin3l8/branchdam-agent/internal/config"
)

func TestRunPrunePassCmd(t *testing.T) {
	store, err := openQueueDB(filepath.Join(t.TempDir(), "queue.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	client := branchdam.New("http://127.0.0.1:1", "test-key")

	for _, tc := range []struct {
		name, root string
		wantCode   int
		wantOutput string
	}{
		{"report", t.TempDir(), 0, "prune"},
		{"pass error", filepath.Join(t.TempDir(), "missing"), 1, "[FAIL] prune pass:"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.Config{Ingest: config.IngestConfig{LocalEditRoot: tc.root}}
			var out bytes.Buffer
			code := runPrunePassCmd(&out, client, store, cfg, true, time.Minute)
			if code != tc.wantCode || !strings.Contains(out.String(), tc.wantOutput) {
				t.Errorf("code = %d output = %q, want %d containing %q", code, out.String(), tc.wantCode, tc.wantOutput)
			}
		})
	}
}
