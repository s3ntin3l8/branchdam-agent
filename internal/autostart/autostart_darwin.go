//go:build darwin

package autostart

import (
	"fmt"
	"os"
	"os/exec"
)

// runCommand is a variable so tests can see what Enable and Disable issue.
var runCommand commandRunner = func(name string, args ...string) error {
	return exec.Command(name, args...).Run()
}

// Enable writes the LaunchAgent plist to
// ~/Library/LaunchAgents/<Label>.plist, which launchd reads at the next
// login. It starts nothing now.
// The plist uses -read-args with a JSON sidecar to avoid embedding
// potentially dangerous characters (e.g. ;, &, >) in the command.
func Enable(execPath string, args []string) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return fmt.Errorf("autostart: resolve home directory: %w", err)
	}
	return enableLaunchAgent(home, execPath, args, runCommand)
}

// Disable removes the plist file and the args sidecar. It leaves a running
// tray alone.
func Disable() error {
	home, err := os.UserHomeDir()
	if err != nil {
		return fmt.Errorf("autostart: resolve home directory: %w", err)
	}
	return disableLaunchAgent(home, runCommand)
}
