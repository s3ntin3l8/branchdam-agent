// Package uiproc discovers, matches, and stops sibling branchdam-agent-ui
// processes across self-updates.
//
// It lives outside internal/tray and cmd/branchdam-agent so `make build-darwin`
// (which skips those two packages because darwin tray requires cgo) still
// compiles and type-checks the macOS implementation.
package uiproc

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/s3ntin3l8/branchdam-agent/internal/appbundle"
)

// rollbackSuffix mirrors internal/selfupdate's rollbackSuffix without
// importing internal/selfupdate (which would pull in openpgp/sigstore).
const rollbackSuffix = ".previous"

// Process represents a running OS process with its PID and executable path.
type Process struct {
	PID      int
	ExecPath string
}

// UIBinaryName returns the platform's sibling UI binary filename.
func UIBinaryName() string {
	if runtime.GOOS == "windows" {
		return appbundle.WinUIBinaryName
	}
	return appbundle.UIBinaryName
}

// ResolveUIBinaryPath resolves execPath (the running tray's own executable
// path, i.e. os.Executable()'s result) through symlinks and returns its
// sibling UI binary's path.
func ResolveUIBinaryPath(execPath string) (string, error) {
	resolved, err := filepath.EvalSymlinks(execPath)
	if err != nil {
		return "", fmt.Errorf("resolve own executable path: %w", err)
	}
	uiPath := filepath.Join(filepath.Dir(resolved), UIBinaryName())
	if _, err := os.Stat(uiPath); err != nil {
		return "", fmt.Errorf("not found at %s (install predates packaging, or a dev build?)", uiPath)
	}
	return uiPath, nil
}

// Launch starts cmd/branchdam-agent-ui as a detached, non-blocking process.
// Wails' SingleInstanceLock focuses the existing window if one is already running.
func Launch(uiPath string) error {
	return exec.Command(uiPath).Start()
}

// MatchExecPath reports whether procExecPath belongs to the UI binary at
// targetPath (or its self-update ".previous" backup in the same directory).
//
// On macOS, KERN_PROCARGS2 preserves the launch-time exec_path even after
// self-update renames the binary to .previous or a subsequent update unlinks
// it. On Windows, QueryFullProcessImageName reflects the renamed .previous
// path. Matching both targetPath and targetPath+".previous" covers current,
// one-release-old, and two-releases-old UI processes without ever matching a
// UI binary in another directory or any other process.
func MatchExecPath(procExecPath, targetPath string) bool {
	return matchExecPath(procExecPath, targetPath, runtime.GOOS == "windows" || runtime.GOOS == "darwin")
}

func matchExecPath(procExecPath, targetPath string, caseInsensitive bool) bool {
	if procExecPath == "" || targetPath == "" {
		return false
	}
	if caseInsensitive {
		procExecPath = strings.TrimPrefix(procExecPath, `\\?\`)
		targetPath = strings.TrimPrefix(targetPath, `\\?\`)
	}
	if !filepath.IsAbs(procExecPath) || !filepath.IsAbs(targetPath) {
		return false
	}

	procResolved := resolvePathPreservingMissingLeaf(procExecPath)
	targetResolved := resolvePathPreservingMissingLeaf(targetPath)
	targetBackup := targetResolved + rollbackSuffix

	if caseInsensitive {
		return strings.EqualFold(procResolved, targetResolved) ||
			strings.EqualFold(procResolved, targetBackup)
	}
	return procResolved == targetResolved || procResolved == targetBackup
}

// resolvePathPreservingMissingLeaf resolves symlinks on p when p exists, or
// on p's parent directory when p itself was renamed or unlinked after launch.
func resolvePathPreservingMissingLeaf(p string) string {
	if resolved, err := filepath.EvalSymlinks(p); err == nil {
		return resolved
	}
	if dir, err := filepath.EvalSymlinks(filepath.Dir(p)); err == nil {
		return filepath.Join(dir, filepath.Base(p))
	}
	return filepath.Clean(p)
}

// parseProcArgs2ExecPath extracts the launch-time executable path from a
// macOS kern.procargs2 sysctl buffer: 4-byte little-endian argc followed by
// the null-terminated exec_path string.
func parseProcArgs2ExecPath(raw []byte) (string, bool) {
	if len(raw) <= 4 {
		return "", false
	}
	execBytes := raw[4:]
	idx := bytes.IndexByte(execBytes, 0)
	if idx <= 0 {
		return "", false
	}
	return string(execBytes[:idx]), true
}
