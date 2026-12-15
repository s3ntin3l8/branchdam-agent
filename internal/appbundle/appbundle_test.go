package appbundle

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/s3ntin3l8/branchdam-agent/internal/autostart"
)

func TestBundleVersion(t *testing.T) {
	cases := map[string]string{
		"v1.0.1":       "1.0.1",
		"1.0.1":        "1.0.1",
		"v1.0.1-rc1":   "1.0.1",
		"v2.0.0+build": "2.0.0",
		"v1.2.3.4":     "1.2.3",
		"dev":          "0.0.0",
		"manual-test":  "0.0.0",
		"":             "0.0.0",
	}
	for in, want := range cases {
		if got := BundleVersion(in); got != want {
			t.Errorf("BundleVersion(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestRenderInfoPlist(t *testing.T) {
	plist := RenderInfoPlist("v1.2.3")

	for _, want := range []string{
		"<key>CFBundleExecutable</key>\n    <string>branchdam-agent</string>",
		"<key>CFBundleIdentifier</key>\n    <string>" + autostart.Label + "</string>",
		"<key>CFBundleShortVersionString</key>\n    <string>1.2.3</string>",
		"<key>CFBundleVersion</key>\n    <string>1.2.3</string>",
		"<key>CFBundleIconFile</key>\n    <string>icon</string>",
		"<key>CFBundleURLTypes</key>",
		"<string>branchdam</string>",
		"<key>LSUIElement</key>\n    <true/>",
	} {
		if !strings.Contains(plist, want) {
			t.Errorf("RenderInfoPlist output missing %q\ngot:\n%s", want, plist)
		}
	}
}

func TestWrite(t *testing.T) {
	dir := t.TempDir()
	binPath := filepath.Join(dir, "src-binary")
	if err := os.WriteFile(binPath, []byte("#!/bin/sh\necho hi\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	appDir := filepath.Join(dir, "branchdam-agent.app")
	if err := Write(appDir, binPath, "", "", "v1.0.0"); err != nil {
		t.Fatal(err)
	}

	plistPath := filepath.Join(appDir, "Contents", "Info.plist")
	if _, err := os.Stat(plistPath); err != nil {
		t.Errorf("Info.plist not written: %v", err)
	}

	innerBin := filepath.Join(appDir, "Contents", "MacOS", BinaryName)
	info, err := os.Stat(innerBin)
	if err != nil {
		t.Fatalf("inner binary not written: %v", err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0o111 == 0 {
		t.Errorf("inner binary not executable: mode %v", info.Mode())
	}

	iconPath := filepath.Join(appDir, "Contents", "Resources", IconFileName)
	iconData, err := os.ReadFile(iconPath)
	if err != nil {
		t.Fatalf("icon not written: %v", err)
	}
	if len(iconData) < 8 || string(iconData[:4]) != "icns" {
		t.Errorf("icon at %s is not a valid .icns file", iconPath)
	}

	if err := Write(appDir, binPath, "", "", "v1.0.0"); err == nil {
		t.Error("Write over an existing bundle should fail, got nil error")
	}
}

// TestWriteWithUIBinary confirms an optional uiBinPath lands at
// Contents/MacOS/<UIBinaryName>, alongside (not replacing) the tray's own
// binary -- the packaging PR's whole point is both binaries ship in the
// same bundle so they self-update together (see
// internal/selfupdate.macOSUISibling).
func TestWriteWithUIBinary(t *testing.T) {
	dir := t.TempDir()
	binPath := filepath.Join(dir, "src-binary")
	if err := os.WriteFile(binPath, []byte("#!/bin/sh\necho hi\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	uiBinPath := filepath.Join(dir, "src-ui-binary")
	if err := os.WriteFile(uiBinPath, []byte("#!/bin/sh\necho ui\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	appDir := filepath.Join(dir, "branchdam-agent.app")
	if err := Write(appDir, binPath, uiBinPath, "", "v1.0.0"); err != nil {
		t.Fatal(err)
	}

	innerBin := filepath.Join(appDir, "Contents", "MacOS", BinaryName)
	if _, err := os.Stat(innerBin); err != nil {
		t.Errorf("tray binary not written: %v", err)
	}
	innerUIBin := filepath.Join(appDir, "Contents", "MacOS", UIBinaryName)
	info, err := os.Stat(innerUIBin)
	if err != nil {
		t.Fatalf("UI binary not written: %v", err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0o111 == 0 {
		t.Errorf("UI binary not executable: mode %v", info.Mode())
	}
}

func TestWriteWithExiftoolDir(t *testing.T) {
	tmp := t.TempDir()
	binPath := filepath.Join(tmp, "branchdam-agent")
	if err := os.WriteFile(binPath, []byte("bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	et := filepath.Join(tmp, "et")
	if err := os.MkdirAll(filepath.Join(et, "lib", "Image"), 0o755); err != nil {
		t.Fatal(err)
	}
	files := map[string]os.FileMode{
		"exiftool":               0o755,
		"lib/Image/ExifTool.pm":  0o644,
		"LICENSE":                0o644,
		"THIRD_PARTY_NOTICES.md": 0o644,
		"README":                 0o644,
	}
	for name, mode := range files {
		if err := os.WriteFile(filepath.Join(et, name), []byte(name), mode); err != nil {
			t.Fatal(err)
		}
	}

	appDir := filepath.Join(tmp, "out.app")
	if err := Write(appDir, binPath, "", et, "v1.0.0"); err != nil {
		t.Fatalf("Write: %v", err)
	}
	dst := filepath.Join(appDir, "Contents", "Resources", "exiftool")
	for name, mode := range files {
		info, err := os.Stat(filepath.Join(dst, name))
		if err != nil {
			t.Fatalf("missing %s: %v", name, err)
		}
		if runtime.GOOS != "windows" && (info.Mode()&0o111 != 0) != (mode&0o111 != 0) {
			t.Errorf("%s mode = %v, want executable=%v", name, info.Mode(), mode&0o111 != 0)
		}
	}
	if st, err := os.Stat(filepath.Join(dst, "lib")); err != nil || !st.IsDir() {
		t.Errorf("lib/ not copied: %v", err)
	}
}

func TestWriteWithoutExiftoolDirOmitsIt(t *testing.T) {
	tmp := t.TempDir()
	binPath := filepath.Join(tmp, "branchdam-agent")
	if err := os.WriteFile(binPath, []byte("bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	appDir := filepath.Join(tmp, "out.app")
	if err := Write(appDir, binPath, "", "", "v1.0.0"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(appDir, "Contents", "Resources", "exiftool")); !os.IsNotExist(err) {
		t.Errorf("exiftool dir present without -exiftool-dir: %v", err)
	}
}

func TestWriteRejectsSymlinkInExiftoolDir(t *testing.T) {
	tmp := t.TempDir()
	binPath := filepath.Join(tmp, "branchdam-agent")
	if err := os.WriteFile(binPath, []byte("bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	et := filepath.Join(tmp, "et")
	if err := os.MkdirAll(et, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/etc/passwd", filepath.Join(et, "link")); err != nil {
		t.Skip("symlinks unsupported")
	}
	if err := Write(filepath.Join(tmp, "out.app"), binPath, "", et, "v1.0.0"); err == nil {
		t.Fatal("expected an error for a symlink in the exiftool dir")
	}
}
