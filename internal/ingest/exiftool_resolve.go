package ingest

import (
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/s3ntin3l8/branchdam-agent/internal/bundledexiftool"
)

// Where ResolveExiftool found the binary.
const (
	ExiftoolSourceConfigured = "configured" // ingest.exiftoolPath
	ExiftoolSourceBundled    = "bundled"    // shipped with the macOS app / Windows installer
	ExiftoolSourcePath       = "path"       // PATH, then the Homebrew locations
)

// Finder-launched macOS apps have a minimal PATH that omits Homebrew.
var exiftoolFallbackPaths = []string{"/opt/homebrew/bin/exiftool", "/usr/local/bin/exiftool"}

// Test seams: the bundled lookup depends on the platform, the running
// executable and (on macOS) the system perl the bundled script is run with.
var (
	exiftoolGOOS       = runtime.GOOS
	exiftoolExecutable = os.Executable
	// darwinPerlPath is the perl the bundled ExifTool script runs under; the
	// bundle ships the Perl distribution, not a Perl runtime.
	darwinPerlPath = "/usr/bin/perl"
)

// ResolveExiftool picks the exiftool executable and reports where it came
// from. Order:
//
//  1. configuredPath (ingest.exiftoolPath), when set -- source "configured".
//     A configured path that cannot be found is not silently replaced.
//  2. The copy shipped with the app, relative to the running executable --
//     source "bundled" (see bundledExiftool).
//  3. PATH, then the Homebrew locations -- source "path".
//
// It returns an empty path when nothing is found. NewExiftoolAt and the
// preflight exiftool check both call it, so they cannot disagree.
func ResolveExiftool(configuredPath string) (path, source string) {
	if configuredPath != "" {
		p, err := exec.LookPath(configuredPath)
		if err != nil {
			return "", ""
		}
		return p, ExiftoolSourceConfigured
	}
	if p := bundledExiftool(); p != "" {
		return p, ExiftoolSourceBundled
	}
	if p, err := exec.LookPath("exiftool"); err == nil {
		return p, ExiftoolSourcePath
	}
	for _, candidate := range exiftoolFallbackPaths {
		p, err := exec.LookPath(candidate)
		if err != nil {
			continue
		}
		if info, err := os.Stat(p); err == nil && info.Mode().IsRegular() {
			return p, ExiftoolSourcePath
		}
	}
	return "", ""
}

// windowsExiftoolRel returns the path of exiftool.exe below a Windows
// install's exiftool folder: <CURRENT>\exiftool.exe, or the flat layout of
// an older installer when there is no CURRENT file. ok is false when the
// bundled copy must be skipped.
func windowsExiftoolRel(root string) (rel string, ok bool) {
	ver, err := bundledexiftool.ReadVersion(root, bundledexiftool.CurrentFile)
	switch {
	case err == nil:
		rel = filepath.Join(ver, "exiftool.exe")
	case errors.Is(err, os.ErrNotExist):
		rel = "exiftool.exe"
	default:
		slog.Info("ingest: bundled exiftool skipped: CURRENT is not usable", "err", err)
		return "", false
	}
	if _, err := os.Stat(filepath.Join(root, rel)); err != nil {
		// Only worth a line when there is an exiftool folder at all.
		if _, rootErr := os.Stat(root); rootErr == nil {
			slog.Info("ingest: bundled exiftool skipped", "err", err)
		}
		return "", false
	}
	return rel, true
}

// bundledExiftool returns the absolute path of the ExifTool shipped next to
// the running executable, or "". The executable's symlinks are resolved
// first, and the candidate (also symlink-resolved) must be a regular,
// executable file inside the app's or install's own exiftool directory, so
// it never runs anything from the current directory, a relative path or a
// link pointing elsewhere.
func bundledExiftool() string {
	var root, rel string
	switch exiftoolGOOS {
	case "darwin":
		rel = "exiftool"
	case "windows":
		rel = "exiftool.exe"
	default:
		return ""
	}
	exe, err := exiftoolExecutable()
	if err != nil || !filepath.IsAbs(exe) {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	} else {
		return ""
	}
	exeDir := filepath.Dir(exe)
	if exiftoolGOOS == "darwin" {
		root = filepath.Join(exeDir, "..", "Resources", "exiftool")
	} else {
		root = filepath.Join(exeDir, "exiftool")
	}
	if exiftoolGOOS == "windows" {
		var ok bool
		if rel, ok = windowsExiftoolRel(root); !ok {
			return ""
		}
	}
	candidate := filepath.Join(root, rel)
	if _, err := os.Stat(candidate); err != nil {
		return ""
	}
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return ""
	}
	// The exiftool directory itself must not be a link out of the app or
	// install dir: its resolved location has to equal the expected one under
	// the resolved executable directory.
	realExeDir, err := filepath.EvalSymlinks(exeDir)
	if err != nil {
		return ""
	}
	wantRoot := filepath.Join(realExeDir, "exiftool")
	if exiftoolGOOS == "darwin" {
		wantRoot = filepath.Join(filepath.Dir(realExeDir), "Resources", "exiftool")
	}
	if realRoot != wantRoot {
		return ""
	}
	realCandidate, err := filepath.EvalSymlinks(candidate)
	if err != nil || !strings.HasPrefix(realCandidate, realRoot+string(filepath.Separator)) {
		return ""
	}
	info, err := os.Stat(realCandidate)
	if err != nil || !info.Mode().IsRegular() {
		return ""
	}
	if exiftoolGOOS != "windows" && info.Mode()&0o111 == 0 {
		return ""
	}
	if exiftoolGOOS == "darwin" {
		pi, err := os.Stat(darwinPerlPath)
		if err != nil || !pi.Mode().IsRegular() || pi.Mode()&0o111 == 0 {
			slog.Info("ingest: bundled exiftool skipped: system perl is not available", "perl", darwinPerlPath)
			return ""
		}
	}
	return realCandidate
}
