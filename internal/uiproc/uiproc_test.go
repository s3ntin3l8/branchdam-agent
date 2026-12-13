package uiproc

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
)

func TestMatchExecPath(t *testing.T) {
	dir := t.TempDir()
	resolvedDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(resolvedDir, "branchdam-agent-ui")
	if err := os.WriteFile(target, []byte("current"), 0o755); err != nil {
		t.Fatal(err)
	}
	backup := target + rollbackSuffix
	if err := os.WriteFile(backup, []byte("previous"), 0o755); err != nil {
		t.Fatal(err)
	}

	// Symlinked directory pointing to the same install dir (e.g. /var -> /private/var on macOS).
	symlinkDir := filepath.Join(t.TempDir(), "link-app")
	if err := os.Symlink(resolvedDir, symlinkDir); err != nil {
		t.Fatal(err)
	}

	otherDir := t.TempDir()
	otherUI := filepath.Join(otherDir, "branchdam-agent-ui")
	if err := os.WriteFile(otherUI, []byte("other"), 0o755); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name            string
		procPath        string
		targetPath      string
		caseInsensitive bool
		want            bool
	}{
		{
			name:       "exact current binary",
			procPath:   target,
			targetPath: target,
			want:       true,
		},
		{
			name:       "renamed rollback backup (.previous)",
			procPath:   backup,
			targetPath: target,
			want:       true,
		},
		{
			name:       "two-releases-old unlinked binary (leaf missing, parent dir exists)",
			procPath:   filepath.Join(symlinkDir, "branchdam-agent-ui"),
			targetPath: target,
			want:       true,
		},
		{
			name:       "two-releases-old unlinked .previous binary (leaf missing, parent dir exists)",
			procPath:   filepath.Join(symlinkDir, "branchdam-agent-ui"+rollbackSuffix),
			targetPath: target,
			want:       true,
		},
		{
			name:            "case-insensitive match (Windows)",
			procPath:        filepath.Join(resolvedDir, "BRANCHDAM-AGENT-UI"),
			targetPath:      target,
			caseInsensitive: true,
			want:            true,
		},
		{
			name:            "case-insensitive .previous match (Windows)",
			procPath:        filepath.Join(resolvedDir, "BRANCHDAM-AGENT-UI.PREVIOUS"),
			targetPath:      target,
			caseInsensitive: true,
			want:            true,
		},
		{
			name:       "different install directory is not matched",
			procPath:   otherUI,
			targetPath: target,
			want:       false,
		},
		{
			name:       "tray binary in same directory is not matched",
			procPath:   filepath.Join(resolvedDir, "branchdam-agent"),
			targetPath: target,
			want:       false,
		},
		{
			name:       "unrelated suffix in same directory is not matched",
			procPath:   target + ".previous.bak",
			targetPath: target,
			want:       false,
		},
		{
			name:       "bare process name without directory is never matched",
			procPath:   "branchdam-agent-ui",
			targetPath: target,
			want:       false,
		},
		{
			name:       "empty process path is not matched",
			procPath:   "",
			targetPath: target,
			want:       false,
		},
		{
			name:       "empty target path is not matched",
			procPath:   target,
			targetPath: "",
			want:       false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := matchExecPath(tc.procPath, tc.targetPath, tc.caseInsensitive)
			if got != tc.want {
				t.Errorf("matchExecPath(%q, %q, %v) = %v, want %v", tc.procPath, tc.targetPath, tc.caseInsensitive, got, tc.want)
			}
		})
	}

	// Verify MatchExecPath itself on the host platform.
	if !MatchExecPath(target, target) {
		t.Errorf("MatchExecPath(%q, %q) = false, want true", target, target)
	}
	if !MatchExecPath(backup, target) {
		t.Errorf("MatchExecPath(%q, %q) = false, want true", backup, target)
	}
	if MatchExecPath(otherUI, target) {
		t.Errorf("MatchExecPath(%q, %q) = true, want false", otherUI, target)
	}
}

func TestResolveUIBinaryPath(t *testing.T) {
	dir := t.TempDir()
	trayPath := filepath.Join(dir, "branchdam-agent")
	uiPath := filepath.Join(dir, UIBinaryName())
	if err := os.WriteFile(trayPath, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := ResolveUIBinaryPath(trayPath); err == nil {
		t.Fatal("expected error when UI sibling does not exist")
	}
	if err := os.WriteFile(uiPath, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	got, err := ResolveUIBinaryPath(trayPath)
	if err != nil {
		t.Fatalf("ResolveUIBinaryPath: %v", err)
	}
	want, err := filepath.EvalSymlinks(uiPath)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Errorf("ResolveUIBinaryPath() = %q, want %q", got, want)
	}
}

func TestParseProcArgs2ExecPath(t *testing.T) {
	buildBuf := func(argc uint32, execPath string) []byte {
		buf := make([]byte, 4+len(execPath)+2)
		binary.LittleEndian.PutUint32(buf[:4], argc)
		copy(buf[4:], execPath)
		return buf
	}

	if got, ok := parseProcArgs2ExecPath(buildBuf(1, "/Applications/branchdam-agent.app/Contents/MacOS/branchdam-agent-ui")); !ok || got != "/Applications/branchdam-agent.app/Contents/MacOS/branchdam-agent-ui" {
		t.Errorf("parseProcArgs2ExecPath valid = (%q, %v)", got, ok)
	}
	if _, ok := parseProcArgs2ExecPath([]byte{1, 0, 0}); ok {
		t.Error("expected false for short buffer")
	}
	if _, ok := parseProcArgs2ExecPath([]byte{1, 0, 0, 0, 0}); ok {
		t.Error("expected false for empty exec_path")
	}
	if _, ok := parseProcArgs2ExecPath([]byte{1, 0, 0, 0, 'a', 'b'}); ok {
		t.Error("expected false for unterminated exec_path")
	}
}
