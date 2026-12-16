package ingest

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func writeExe(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}

// resolveEnv fakes a macOS app layout under a temp dir and returns the path
// the bundled script would have.
func resolveEnv(t *testing.T, goos string) (bundled string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fakes POSIX executables (mode bits, extensionless exec lookup)")
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var exe string
	switch goos {
	case "darwin":
		exe = filepath.Join(root, "app.app", "Contents", "MacOS", "branchdam-agent")
		bundled = filepath.Join(root, "app.app", "Contents", "Resources", "exiftool", "exiftool")
	case "windows":
		exe = filepath.Join(root, "inst", "branchdam-agent.exe")
		bundled = filepath.Join(root, "inst", "exiftool", "exiftool.exe")
	}
	writeExe(t, exe)
	writeExe(t, bundled)
	perl := filepath.Join(root, "perl")
	writeExe(t, perl)

	oldGOOS, oldExe, oldPerl := exiftoolGOOS, exiftoolExecutable, darwinPerlPath
	exiftoolGOOS = goos
	exiftoolExecutable = func() (string, error) { return exe, nil }
	darwinPerlPath = perl
	t.Cleanup(func() { exiftoolGOOS, exiftoolExecutable, darwinPerlPath = oldGOOS, oldExe, oldPerl })
	t.Setenv("PATH", "")
	return bundled
}

func TestResolveExiftoolConfiguredWinsOverBundled(t *testing.T) {
	resolveEnv(t, "darwin")
	configured := filepath.Join(t.TempDir(), "my-exiftool")
	writeExe(t, configured)
	path, source := ResolveExiftool(configured)
	if path != configured || source != ExiftoolSourceConfigured {
		t.Fatalf("got %q (%s), want %q (configured)", path, source, configured)
	}
}

func TestResolveExiftoolConfiguredMissingDoesNotFallBack(t *testing.T) {
	resolveEnv(t, "darwin")
	if path, source := ResolveExiftool(filepath.Join(t.TempDir(), "nope")); path != "" || source != "" {
		t.Fatalf("got %q (%s), want nothing", path, source)
	}
}

func TestResolveExiftoolBundledWinsOverPath(t *testing.T) {
	for _, goos := range []string{"darwin", "windows"} {
		t.Run(goos, func(t *testing.T) {
			bundled := resolveEnv(t, goos)
			pathDir := t.TempDir()
			writeExe(t, filepath.Join(pathDir, "exiftool"))
			t.Setenv("PATH", pathDir)
			path, source := ResolveExiftool("")
			if path != bundled || source != ExiftoolSourceBundled {
				t.Fatalf("got %q (%s), want %q (bundled)", path, source, bundled)
			}
		})
	}
}

func TestResolveExiftoolDarwinMissingPerlFallsThroughToPath(t *testing.T) {
	resolveEnv(t, "darwin")
	darwinPerlPath = filepath.Join(t.TempDir(), "no-perl")
	pathDir := t.TempDir()
	onPath := filepath.Join(pathDir, "exiftool")
	writeExe(t, onPath)
	t.Setenv("PATH", pathDir)
	path, source := ResolveExiftool("")
	if path != onPath || source != ExiftoolSourcePath {
		t.Fatalf("got %q (%s), want %q (path)", path, source, onPath)
	}
}

func TestResolveExiftoolBundledSymlinkEscapingTheBundleIsIgnored(t *testing.T) {
	bundled := resolveEnv(t, "darwin")
	outside := filepath.Join(t.TempDir(), "evil")
	writeExe(t, outside)
	if err := os.Remove(bundled); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, bundled); err != nil {
		t.Skip("symlinks unsupported")
	}
	if path, _ := ResolveExiftool(""); path != "" {
		t.Fatalf("resolved %q through a symlink leaving the bundle", path)
	}
}

func TestResolveExiftoolBundledDirectorySymlinkEscapingTheBundleIsIgnored(t *testing.T) {
	for _, goos := range []string{"darwin", "windows"} {
		t.Run(goos, func(t *testing.T) {
			bundled := resolveEnv(t, goos)
			dir := filepath.Dir(bundled)
			outside := t.TempDir()
			name := filepath.Base(bundled)
			writeExe(t, filepath.Join(outside, name))
			if err := os.RemoveAll(dir); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(outside, dir); err != nil {
				t.Skip("symlinks unsupported")
			}
			if path, _ := ResolveExiftool(""); path != "" {
				t.Fatalf("resolved %q through an exiftool directory symlinked out of the bundle", path)
			}
		})
	}
}

func TestResolveExiftoolFollowsSymlinkedExecutable(t *testing.T) {
	bundled := resolveEnv(t, "darwin")
	real := exiftoolExecutable
	exe, _ := real()
	link := filepath.Join(t.TempDir(), "link-to-agent")
	if err := os.Symlink(exe, link); err != nil {
		t.Skip("symlinks unsupported")
	}
	exiftoolExecutable = func() (string, error) { return link, nil }
	if path, source := ResolveExiftool(""); path != bundled || source != ExiftoolSourceBundled {
		t.Fatalf("got %q (%s), want %q (bundled)", path, source, bundled)
	}
}

func TestResolveExiftoolRelativeExecutableIsIgnored(t *testing.T) {
	resolveEnv(t, "darwin")
	exiftoolExecutable = func() (string, error) { return "branchdam-agent", nil }
	if path, _ := ResolveExiftool(""); path != "" {
		t.Fatalf("resolved %q from a relative executable path", path)
	}
}

func TestResolveExiftoolNothingFound(t *testing.T) {
	t.Setenv("PATH", "")
	old := exiftoolFallbackPaths
	exiftoolFallbackPaths = []string{filepath.Join(t.TempDir(), "missing")}
	t.Cleanup(func() { exiftoolFallbackPaths = old })
	oldGOOS := exiftoolGOOS
	exiftoolGOOS = "linux"
	t.Cleanup(func() { exiftoolGOOS = oldGOOS })
	if path, source := ResolveExiftool(""); path != "" || source != "" {
		t.Fatalf("got %q (%s), want nothing", path, source)
	}
}

// versionedEnv turns resolveEnv's flat Windows layout into the versioned one
// (keeping the flat exiftool.exe) and writes CURRENT.
func versionedEnv(t *testing.T, current string) (flat, versioned string) {
	t.Helper()
	flat = resolveEnv(t, "windows")
	root := filepath.Dir(flat)
	versioned = filepath.Join(root, "13.68", "exiftool.exe")
	writeExe(t, versioned)
	if err := os.WriteFile(filepath.Join(root, "CURRENT"), []byte(current), 0o644); err != nil {
		t.Fatal(err)
	}
	return flat, versioned
}

func TestResolveExiftoolWindowsUsesCurrentVersion(t *testing.T) {
	for _, current := range []string{"13.68", "13.68\r\n"} {
		_, versioned := versionedEnv(t, current)
		if path, source := ResolveExiftool(""); path != versioned || source != ExiftoolSourceBundled {
			t.Fatalf("CURRENT %q: got %q (%s), want %q (bundled)", current, path, source, versioned)
		}
	}
}

func TestResolveExiftoolWindowsInvalidCurrentSkipsBundled(t *testing.T) {
	for _, current := range []string{"", `..\x`, `1.0\..\..`, `13.68\exiftool.exe`, "13.68/exiftool.exe", "99.99"} {
		versionedEnv(t, current)
		if path, source := ResolveExiftool(""); path != "" {
			t.Errorf("CURRENT %q: resolved %q (%s), want nothing", current, path, source)
		}
	}
}
