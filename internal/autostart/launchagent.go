package autostart

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
)

// commandRunner runs one external command. It is the seam that lets tests
// check which launchctl subcommands the toggles issue.
type commandRunner func(name string, args ...string) error

// enableLaunchAgent writes the args sidecar and the LaunchAgent plist under
// home. It does not load the job: the plist has RunAtLoad, so loading it
// would start a second tray next to the running one. launchd reads it at the
// next login.
//
// `launchctl enable` only clears the label's disabled flag, which earlier
// versions set with `launchctl unload -w` and which would keep launchd from
// loading the plist at login.
func enableLaunchAgent(home, execPath string, args []string, run commandRunner) error {
	plistPath := filepath.Join(home, LaunchAgentRelPath())

	sidecar, err := WriteSidecar(args)
	if err != nil {
		return err
	}

	if err := os.MkdirAll(filepath.Dir(plistPath), 0o755); err != nil {
		return fmt.Errorf("autostart: create LaunchAgents directory: %w", err)
	}
	if err := os.WriteFile(plistPath, []byte(RenderLaunchAgentPlistReadArgs(execPath, sidecar)), 0o644); err != nil {
		return fmt.Errorf("autostart: write plist: %w", err)
	}

	if err := enableLabel(run); err != nil {
		return fmt.Errorf("autostart: plist written to %s but launchctl enable failed: %w", plistPath, err)
	}
	return nil
}

// disableLaunchAgent removes the plist and the args sidecar. It does not
// unload the job: after a login start that job is the running tray, which
// unloading would stop.
func disableLaunchAgent(home string, run commandRunner) error {
	plistPath := filepath.Join(home, LaunchAgentRelPath())

	RemoveSidecar()

	if err := os.Remove(plistPath); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("autostart: remove plist: %w", err)
	}

	// Only clears a flag left by an earlier version. With the plist gone the
	// toggle has taken effect, and Enable clears the flag again, so a failure
	// here is not reported as a failed disable.
	if err := enableLabel(run); err != nil {
		slog.Warn("autostart: could not clear the login item's disabled flag", "err", err)
	}
	return nil
}

// enableLabel clears the disabled flag for Label in the user's GUI domain. It
// starts and stops nothing.
func enableLabel(run commandRunner) error {
	return run("launchctl", "enable", "gui/"+strconv.Itoa(os.Getuid())+"/"+Label)
}
