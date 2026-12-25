//go:build darwin

package autostart

import (
	"os"
	"strconv"
	"strings"
	"testing"
)

func TestDarwinTogglesOnlyIssueLaunchctlEnable(t *testing.T) {
	launchAgentTestHome(t)
	var calls []string
	orig := runCommand
	t.Cleanup(func() { runCommand = orig })
	runCommand = func(name string, args ...string) error {
		calls = append(calls, name+" "+strings.Join(args, " "))
		return nil
	}

	if err := Enable("/opt/agent", []string{"tray"}); err != nil {
		t.Fatalf("Enable: %v", err)
	}
	if err := Disable(); err != nil {
		t.Fatalf("Disable: %v", err)
	}

	want := "launchctl enable gui/" + strconv.Itoa(os.Getuid()) + "/" + Label
	if len(calls) != 2 || calls[0] != want || calls[1] != want {
		t.Errorf("commands = %q, want %q twice", calls, want)
	}
}
