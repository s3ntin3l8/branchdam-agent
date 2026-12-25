package autostart

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// launchAgentTestHome points the home and config directories at a temp dir
// and returns it.
func launchAgentTestHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	for _, k := range []string{"HOME", "XDG_CONFIG_HOME", "APPDATA", "USERPROFILE"} {
		t.Setenv(k, home)
	}
	return home
}

func TestLaunchAgentTogglesNeverStartOrStopTheJob(t *testing.T) {
	home := launchAgentTestHome(t)
	plistPath := filepath.Join(home, LaunchAgentRelPath())
	var calls []string
	run := func(name string, args ...string) error {
		calls = append(calls, name+" "+strings.Join(args, " "))
		return nil
	}

	if err := enableLaunchAgent(home, "/opt/agent", []string{"tray"}, run); err != nil {
		t.Fatalf("enable: %v", err)
	}
	sidecar, err := SidecarPath()
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{plistPath, sidecar} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("after enable: %v", err)
		}
	}

	if err := disableLaunchAgent(home, run); err != nil {
		t.Fatalf("disable: %v", err)
	}
	for _, p := range []string{plistPath, sidecar} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("after disable: %s still there (stat err = %v)", p, err)
		}
	}

	// Exactly the flag-only subcommand: no load, unload, bootstrap, bootout.
	want := "launchctl enable gui/" + strconv.Itoa(os.Getuid()) + "/" + Label
	if len(calls) != 2 || calls[0] != want || calls[1] != want {
		t.Errorf("commands = %q, want %q twice", calls, want)
	}
}

func TestLaunchAgentEnableReportsCommandFailure(t *testing.T) {
	home := launchAgentTestHome(t)
	failure := errors.New("no gui domain")
	run := func(string, ...string) error { return failure }

	if err := enableLaunchAgent(home, "/opt/agent", nil, run); !errors.Is(err, failure) {
		t.Errorf("enable = %v, want %v", err, failure)
	}
	// The plist is gone, so disable has taken effect despite the failure.
	if err := disableLaunchAgent(home, run); err != nil {
		t.Errorf("disable = %v, want nil", err)
	}
}

func TestLaunchAgentReportsFileFailure(t *testing.T) {
	home := launchAgentTestHome(t)
	run := func(string, ...string) error { return nil }
	plistPath := filepath.Join(home, LaunchAgentRelPath())
	// A non-empty directory where the plist belongs can be neither written
	// nor removed.
	if err := os.MkdirAll(filepath.Join(plistPath, "x"), 0o755); err != nil {
		t.Fatal(err)
	}

	if err := enableLaunchAgent(home, "/opt/agent", nil, run); err == nil {
		t.Error("enable: want an error")
	}
	if err := disableLaunchAgent(home, run); err == nil {
		t.Error("disable: want an error")
	}
}
