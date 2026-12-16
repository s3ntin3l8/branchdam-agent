package selfupdate

import (
	"archive/zip"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/s3ntin3l8/branchdam-agent/internal/bundledexiftool"
)

// The testdata zips mimic the Windows self-update archive: the .exe files at
// the root plus exiftool/13.70/ (none in exiftool-none.zip; an entry
// escaping it in exiftool-zipslip.zip).
const (
	zipNew  = "testdata/exiftool-13.70.zip"
	zipSlip = "testdata/exiftool-zipslip.zip"
	zipNone = "testdata/exiftool-none.zip"
)

func stubExiftoolVersion(t *testing.T, out string, err error) {
	t.Helper()
	old := runExiftoolVersion
	runExiftoolVersion = func(string) (string, error) { return out, err }
	t.Cleanup(func() { runExiftoolVersion = old })
}

// exiftoolInstall is an install dir holding ExifTool current, or no
// exiftool folder when current is "".
func exiftoolInstall(t *testing.T, current string) (InstallLayout, string) {
	t.Helper()
	dir := t.TempDir()
	layout := InstallLayout{Primary: filepath.Join(dir, "branchdam-agent.exe")}
	root := filepath.Join(dir, "exiftool")
	if current != "" {
		if err := os.MkdirAll(filepath.Join(root, current), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := bundledexiftool.WriteVersion(root, bundledexiftool.CurrentFile, current); err != nil {
			t.Fatal(err)
		}
	}
	return layout, root
}

func assertVersion(t *testing.T, root, name, want string) {
	t.Helper()
	got, err := bundledexiftool.ReadVersion(root, name)
	if want == "" {
		if !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s = %q (%v), want no file", name, got, err)
		}
		return
	}
	if got != want {
		t.Errorf("%s = %q (%v), want %q", name, got, err, want)
	}
}

func assertEntries(t *testing.T, root string, want ...string) {
	t.Helper()
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range entries {
		// The folder's lock file stays behind by design.
		if e.Name() != ".lock" {
			got = append(got, e.Name())
		}
	}
	if len(got) != len(want) {
		t.Fatalf("%s holds %v, want %v", root, got, want)
	}
	for i := range got {
		if got[i] != want[i] {
			t.Fatalf("%s holds %v, want %v", root, got, want)
		}
	}
}

func TestApplyBundledExiftoolNewVersion(t *testing.T) {
	stubExiftoolVersion(t, "13.70", nil)
	layout, root := exiftoolInstall(t, "13.68")
	if err := applyBundledExiftool(layout, zipNew); err != nil {
		t.Fatal(err)
	}
	assertVersion(t, root, bundledexiftool.CurrentFile, "13.70")
	assertVersion(t, root, bundledexiftool.PreviousFile, "13.68")
	assertEntries(t, root, "13.68", "13.70", "CURRENT", "CURRENT.previous")
	assertEntries(t, filepath.Join(root, "13.70"), "LICENSE", "THIRD_PARTY_NOTICES.md", "exiftool.exe", "exiftool_files")
	assertEntries(t, filepath.Dir(root), "exiftool")
}

func TestApplyBundledExiftoolWithoutExistingCopy(t *testing.T) {
	stubExiftoolVersion(t, "13.70", nil)
	layout, root := exiftoolInstall(t, "")
	if err := applyBundledExiftool(layout, zipNew); err != nil {
		t.Fatal(err)
	}
	assertVersion(t, root, bundledexiftool.CurrentFile, "13.70")
	assertVersion(t, root, bundledexiftool.PreviousFile, "")
}

func TestApplyBundledExiftoolNoOp(t *testing.T) {
	for name, tc := range map[string]struct{ current, zip string }{
		"same version":       {"13.70", zipNew},
		"no exiftool in zip": {"13.68", zipNone},
	} {
		t.Run(name, func(t *testing.T) {
			stubExiftoolVersion(t, "", errors.New("must not run"))
			layout, root := exiftoolInstall(t, tc.current)
			if err := applyBundledExiftool(layout, tc.zip); err != nil {
				t.Fatal(err)
			}
			assertEntries(t, root, tc.current, "CURRENT")
			assertEntries(t, filepath.Join(root, tc.current))
		})
	}
}

func TestApplyBundledExiftoolFailureLeavesCurrent(t *testing.T) {
	for name, tc := range map[string]struct {
		zip, ver string
		runErr   error
	}{
		"zip slip":     {zip: zipSlip, ver: "13.70"},
		"ver mismatch": {zip: zipNew, ver: "13.69"},
		"ver fails":    {zip: zipNew, runErr: errors.New("boom")},
	} {
		t.Run(name, func(t *testing.T) {
			stubExiftoolVersion(t, tc.ver, tc.runErr)
			layout, root := exiftoolInstall(t, "13.68")
			if err := applyBundledExiftool(layout, tc.zip); err == nil {
				t.Fatal("want an error")
			}
			assertEntries(t, root, "13.68", "CURRENT")
			assertVersion(t, root, bundledexiftool.CurrentFile, "13.68")
			assertEntries(t, filepath.Dir(root), "exiftool")
		})
	}
}

// Files vanishing from the new folder (another process's cleanup) must not
// let CURRENT switch to it, even when -ver still passes.
func TestApplyBundledExiftoolIncompleteFolder(t *testing.T) {
	old := runExiftoolVersion
	t.Cleanup(func() { runExiftoolVersion = old })
	runExiftoolVersion = func(exe string) (string, error) {
		return "13.70", os.Remove(filepath.Join(filepath.Dir(exe), "exiftool_files", "perl.dll"))
	}
	layout, root := exiftoolInstall(t, "13.68")
	if err := applyBundledExiftool(layout, zipNew); err == nil {
		t.Fatal("want an error")
	}
	assertEntries(t, root, "13.68", "CURRENT")
	assertVersion(t, root, bundledexiftool.CurrentFile, "13.68")
}

// A folder of the new version already there (left by a rollback) survives a
// failed retry and is replaced by a successful one.
func TestApplyBundledExiftoolExistingVersionFolder(t *testing.T) {
	layout, root := exiftoolInstall(t, "13.68")
	marker := filepath.Join(root, "13.70", "marker")
	if err := os.MkdirAll(filepath.Dir(marker), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(marker, nil, 0o644); err != nil {
		t.Fatal(err)
	}

	stubExiftoolVersion(t, "13.69", nil)
	if err := applyBundledExiftool(layout, zipNew); err == nil {
		t.Fatal("want an error")
	}
	assertEntries(t, root, "13.68", "13.70", "CURRENT")
	assertEntries(t, filepath.Join(root, "13.70"), "marker")

	stubExiftoolVersion(t, "13.70", nil)
	if err := applyBundledExiftool(layout, zipNew); err != nil {
		t.Fatal(err)
	}
	assertEntries(t, root, "13.68", "13.70", "CURRENT", "CURRENT.previous")
	assertEntries(t, filepath.Join(root, "13.70"), "LICENSE", "THIRD_PARTY_NOTICES.md", "exiftool.exe", "exiftool_files")
}

func TestExiftoolEntriesRefusesEscapes(t *testing.T) {
	for _, name := range []string{
		"exiftool/../x", "exiftool/13.70/../../x", "exiftool/13.70/..", "exiftool/13.70//x",
		`exiftool\13.70\x`, `exiftool/13.70/..\..\x`, "exiftool/notaversion/x", "exiftool/13.70",
	} {
		f := &zip.File{FileHeader: zip.FileHeader{Name: name}}
		if _, _, err := exiftoolEntries([]*zip.File{f}); err == nil {
			t.Errorf("accepted %q", name)
		}
	}
}

func TestApplyExiftoolFromArchiveWarns(t *testing.T) {
	stubExiftoolVersion(t, "13.69", nil)
	layout, _ := exiftoolInstall(t, "13.68")
	archive, err := os.ReadFile(zipNew)
	if err != nil {
		t.Fatal(err)
	}
	if w := applyExiftoolFromArchive(layout, archive); w == "" {
		t.Error("no warning for a failed ExifTool step")
	}
	if w := applyExiftoolFromArchive(layout, nil); w == "" {
		t.Error("no warning without a verified archive")
	}
	stubExiftoolVersion(t, "13.70", nil)
	if w := applyExiftoolFromArchive(layout, archive); w != "" {
		t.Errorf("warning = %q", w)
	}
}

func TestRollbackRestoresPreviousExiftool(t *testing.T) {
	stubExiftoolVersion(t, "13.70", nil)
	layout, root := exiftoolInstall(t, "13.68")
	if err := os.WriteFile(layout.Primary, []byte("v1"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := applyAllTargets(layout, "1.0.0", func(target string) error { return fakeSwap(target, "v2") }); err != nil {
		t.Fatal(err)
	}
	if err := applyBundledExiftool(layout, zipNew); err != nil {
		t.Fatal(err)
	}
	if _, err := Rollback(layout); err != nil {
		t.Fatal(err)
	}
	assertVersion(t, root, bundledexiftool.CurrentFile, "13.68")
}

func TestForgetPreviousExiftool(t *testing.T) {
	layout, root := exiftoolInstall(t, "13.70")
	if err := bundledexiftool.WriteVersion(root, bundledexiftool.PreviousFile, "13.68"); err != nil {
		t.Fatal(err)
	}
	forgetPreviousExiftool(layout)
	assertVersion(t, root, bundledexiftool.PreviousFile, "")
	assertVersion(t, root, bundledexiftool.CurrentFile, "13.70")
}

// A tray starting while the CLI updates runs Cleanup at the point where the
// new folder exists and CURRENT doesn't name it yet.
func TestApplyBundledExiftoolConcurrentCleanup(t *testing.T) {
	layout, root := exiftoolInstall(t, "13.68")
	var cleanupErr error
	stubExiftoolVersion(t, "13.70", nil)
	runExiftoolVersion = func(string) (string, error) {
		cleanupErr = bundledexiftool.Cleanup(root)
		return "13.70", nil
	}
	if err := applyBundledExiftool(layout, zipNew); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(cleanupErr, bundledexiftool.ErrLocked) {
		t.Errorf("Cleanup during apply = %v, want ErrLocked", cleanupErr)
	}
	assertVersion(t, root, bundledexiftool.CurrentFile, "13.70")
	assertEntries(t, filepath.Join(root, "13.70"), "LICENSE", "THIRD_PARTY_NOTICES.md", "exiftool.exe", "exiftool_files")
}
