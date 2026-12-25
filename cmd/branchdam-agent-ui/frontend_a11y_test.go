package main

import (
	"os/exec"
	"path/filepath"
	"testing"
)

// TestFrontendAccessibility runs testdata/a11y_test.js: every control has an
// accessible name, status spans are live regions, and live-panel buttons keep
// focus and their last message across a status poll.
func TestFrontendAccessibility(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	cmd := exec.CommandContext(t.Context(), node, filepath.Join("testdata", "a11y_test.js"), filepath.Join("frontend", "dist")) //nolint:gosec // node is the local test runner
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("node: %v\n%s", err, out)
	}
}
