package main

import (
	"fmt"
	"os"
	"testing"
)

// TestMain points the per-user config directory (os.UserConfigDir) at a
// throwaway directory for the whole package: with the offline queue on by
// default, a test that loads a config without offline.queueDbPath would
// otherwise create the operator's real <config dir>/queue.db.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "branchdam-agent-cmd-test-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	for _, k := range []string{"XDG_CONFIG_HOME", "XDG_STATE_HOME", "HOME", "AppData", "LOCALAPPDATA"} {
		_ = os.Setenv(k, dir)
	}
	// No test registers a real login item: launchd and the Run key are not
	// covered by the directory redirect above.
	enableStartOnLoginFunc = func(string) error { return nil }
	disableStartOnLoginFunc = func() error { return nil }
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}
