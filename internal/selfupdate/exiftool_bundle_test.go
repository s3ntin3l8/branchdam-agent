package selfupdate

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

const tarExif = "branchdam-agent.app/Contents/Resources/exiftool/"

type tarEntry struct {
	name string
	body string
	typ  byte
	mode int64
}

func tarGz(t *testing.T, entries ...tarEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		if e.typ == 0 {
			e.typ = tar.TypeReg
		}
		if e.mode == 0 {
			e.mode = 0o644
		}
		hdr := &tar.Header{Name: e.name, Typeflag: e.typ, Mode: e.mode}
		if e.typ == tar.TypeReg {
			hdr.Size = int64(len(e.body))
		} else if e.typ != tar.TypeDir {
			hdr.Linkname = e.body
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if e.typ == tar.TypeReg {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// releaseTar mirrors the darwin self-update tarball. The stub exiftool
// "script" holds only its version, which the -ver seam prints.
func releaseTar(t *testing.T, ver string, extra ...tarEntry) []byte {
	t.Helper()
	return tarGz(t, append([]tarEntry{
		{name: "branchdam-agent.app/", typ: tar.TypeDir, mode: 0o755},
		{name: "branchdam-agent.app/Contents/MacOS/branchdam-agent", body: "bin", mode: 0o755},
		{name: tarExif, typ: tar.TypeDir, mode: 0o755},
		{name: tarExif + "exiftool", body: ver, mode: 0o755},
		{name: tarExif + "lib/Image/ExifTool.pm", body: "pm " + ver},
	}, extra...)...)
}

// bundleLayout builds an installed .app; ver "" leaves ExifTool out.
func bundleLayout(t *testing.T, ver string) InstallLayout {
	t.Helper()
	contents := filepath.Join(t.TempDir(), "branchdam-agent.app", "Contents")
	layout := InstallLayout{
		Primary:   filepath.Join(contents, "MacOS", "branchdam-agent"),
		InfoPlist: filepath.Join(contents, "Info.plist"),
	}
	writeTestFile(t, layout.Primary, "v1")
	writeTestFile(t, layout.InfoPlist, "stale")
	if ver != "" {
		writeTestFile(t, filepath.Join(bundleExiftoolDir(layout), "exiftool"), ver)
	}
	return layout
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}
}

// stubBundleSeams fakes -ver (the script's content; "broken" fails) and
// records the ExifTool version present at each re-sign.
func stubBundleSeams(t *testing.T, layout InstallLayout) *[]string {
	t.Helper()
	origVer, origRename, origRegister := runBundleExiftoolVersion, renameExiftool, registerAppBundle
	t.Cleanup(func() {
		runBundleExiftoolVersion, renameExiftool, registerAppBundle = origVer, origRename, origRegister
	})
	runBundleExiftoolVersion = func(script string) (string, error) {
		b, err := os.ReadFile(script)
		if err != nil || string(b) == "broken" {
			return "", errors.New("exiftool failed")
		}
		return string(b), nil
	}
	registerAppBundle = func(string) error { return nil }
	signed := &[]string{}
	// Captured here: a test may clear layout.InfoPlist afterwards.
	dir := bundleExiftoolDir(layout)
	withResignAppBundle(t, func(string) error {
		// Nothing under Resources may change after the seal.
		if _, err := os.Lstat(dir + ".partial"); err == nil {
			t.Error("exiftool.partial still present at re-sign")
		}
		if prev := previousExiftool(layout); prev != "" && prev >= installedExiftool(layout) {
			t.Errorf("stale exiftool.previous %q present at re-sign", prev)
		}
		*signed = append(*signed, installedExiftool(layout))
		return nil
	})
	return signed
}

func installedExiftool(layout InstallLayout) string {
	b, _ := os.ReadFile(filepath.Join(bundleExiftoolDir(layout), "exiftool"))
	return string(b)
}

func previousExiftool(layout InstallLayout) string {
	b, _ := os.ReadFile(filepath.Join(bundleExiftoolDir(layout)+".previous", "exiftool"))
	return string(b)
}

func applyBundle(t *testing.T, layout InstallLayout, archive []byte) ApplyResult {
	t.Helper()
	res, err := finishApply(layout, "1.0.0", "1.1.0",
		func(target string) error { return fakeSwap(target, "v2") },
		func() []byte { return archive })
	if err != nil {
		t.Fatalf("finishApply: %v", err)
	}
	return res
}

func assertNoPartial(t *testing.T, layout InstallLayout) {
	t.Helper()
	if _, err := os.Lstat(bundleExiftoolDir(layout) + ".partial"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("exiftool.partial left behind: %v", err)
	}
}

func TestApplyInstallsBundleExiftoolBeforeResign(t *testing.T) {
	layout := bundleLayout(t, "")
	signed := stubBundleSeams(t, layout)

	res := applyBundle(t, layout, releaseTar(t, "13.70"))

	if res.Warning != "" {
		t.Fatalf("warning: %s", res.Warning)
	}
	if len(*signed) != 1 || (*signed)[0] != "13.70" {
		t.Errorf("ExifTool at re-sign = %q, want one re-sign with 13.70 in place", *signed)
	}
	info, err := os.Stat(filepath.Join(bundleExiftoolDir(layout), "exiftool"))
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o755 {
		t.Errorf("exiftool mode = %v, want 0755", info.Mode().Perm())
	}
	if _, err := os.Stat(filepath.Join(bundleExiftoolDir(layout), "lib", "Image", "ExifTool.pm")); err != nil {
		t.Errorf("lib not extracted: %v", err)
	}
	assertNoPartial(t, layout)
}

func TestApplyReplacesOlderBundleExiftoolTwiceThenRollsBack(t *testing.T) {
	layout := bundleLayout(t, "13.68")
	signed := stubBundleSeams(t, layout)

	for i, ver := range []string{"13.70", "13.71"} {
		before := installedExiftool(layout)
		if res := applyBundle(t, layout, releaseTar(t, ver)); res.Warning != "" {
			t.Fatalf("bump %d warning: %s", i, res.Warning)
		}
		if got, prev := installedExiftool(layout), previousExiftool(layout); got != ver || prev != before {
			t.Fatalf("installed %q previous %q, want %q and %q", got, prev, ver, before)
		}
		assertNoPartial(t, layout)
	}

	if _, err := Rollback(layout); err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	if got := installedExiftool(layout); got != "13.70" {
		t.Errorf("after rollback ExifTool = %q, want 13.70", got)
	}
	if got := (*signed)[len(*signed)-1]; got != "13.70" {
		t.Errorf("ExifTool at rollback re-sign = %q, want 13.70", got)
	}
	if _, err := os.Lstat(bundleExiftoolDir(layout) + ".previous"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("exiftool.previous left behind: %v", err)
	}
	assertNoPartial(t, layout)
}

func TestApplySameBundleExiftoolVersionLeavesTreeAlone(t *testing.T) {
	layout := bundleLayout(t, "13.70")
	stubBundleSeams(t, layout)
	marker := filepath.Join(bundleExiftoolDir(layout), "marker")
	writeTestFile(t, marker, "x")
	// From two releases back: a rollback must not restore it.
	writeTestFile(t, filepath.Join(bundleExiftoolDir(layout)+".previous", "exiftool"), "13.60")

	if res := applyBundle(t, layout, releaseTar(t, "13.70")); res.Warning != "" {
		t.Fatalf("warning: %s", res.Warning)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Errorf("installed tree was touched: %v", err)
	}
	if got := previousExiftool(layout); got != "" {
		t.Errorf("stale previous kept: %q", got)
	}
	assertNoPartial(t, layout)
	if _, err := Rollback(layout); err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	if got := installedExiftool(layout); got != "13.70" {
		t.Errorf("after rollback ExifTool = %q, want 13.70", got)
	}
}

func TestApplyArchiveWithoutExiftoolChangesNothing(t *testing.T) {
	layout := bundleLayout(t, "13.68")
	stubBundleSeams(t, layout)
	archive := tarGz(t, tarEntry{name: "branchdam-agent.app/Contents/MacOS/branchdam-agent", body: "bin"})

	if res := applyBundle(t, layout, archive); res.Warning != "" {
		t.Fatalf("warning: %s", res.Warning)
	}
	if got := installedExiftool(layout); got != "13.68" {
		t.Errorf("ExifTool = %q, want 13.68", got)
	}
}

func TestApplyBundleExiftoolFailuresAreWarnings(t *testing.T) {
	failRename := func(suffix string) func(*testing.T) {
		return func(t *testing.T) {
			renameExiftool = func(from, to string) error {
				if strings.HasSuffix(from, suffix) {
					return errors.New("rename refused")
				}
				return os.Rename(from, to)
			}
		}
	}
	cases := []struct {
		name    string
		archive func(*testing.T) []byte
		setup   func(*testing.T)
	}{
		{name: "escaping entry", archive: func(t *testing.T) []byte {
			return releaseTar(t, "13.70", tarEntry{name: tarExif + "../../escaped", body: "x"})
		}},
		{name: "entry cleaning into the folder", archive: func(t *testing.T) []byte {
			return releaseTar(t, "13.70", tarEntry{name: "x/../" + tarExif + "sneaky", body: "x"})
		}},
		{name: "symlink", archive: func(t *testing.T) []byte {
			return releaseTar(t, "13.70", tarEntry{name: tarExif + "link", typ: tar.TypeSymlink, body: "/etc"})
		}},
		{name: "hard link", archive: func(t *testing.T) []byte {
			return releaseTar(t, "13.70", tarEntry{name: tarExif + "link", typ: tar.TypeLink, body: tarExif + "exiftool"})
		}},
		{name: "failing -ver", archive: func(t *testing.T) []byte { return releaseTar(t, "broken") }},
		{name: "corrupt archive", archive: func(*testing.T) []byte { return []byte("not gzip") }},
		{name: "no verified archive", archive: func(*testing.T) []byte { return nil }},
		{name: "old tree rename fails", setup: failRename("exiftool")},
		{name: "new tree rename fails", setup: failRename(".partial")},
	}
	for _, tc := range cases {
		for _, installed := range []string{"13.68", ""} {
			if installed == "" && tc.name == "old tree rename fails" {
				continue
			}
			t.Run(tc.name+"/installed="+installed, func(t *testing.T) {
				layout := bundleLayout(t, installed)
				signed := stubBundleSeams(t, layout)
				if tc.setup != nil {
					tc.setup(t)
				}
				archive := releaseTar(t, "13.70")
				if tc.archive != nil {
					archive = tc.archive(t)
				}

				res := applyBundle(t, layout, archive)

				if res.Version != "1.1.0" || !strings.HasPrefix(res.Warning, "WARN: bundled ExifTool") {
					t.Errorf("result = %+v, want success with a warning", res)
				}
				if got := installedExiftool(layout); got != installed {
					t.Errorf("ExifTool = %q, want %q", got, installed)
				}
				if installed == "" {
					if _, err := os.Lstat(bundleExiftoolDir(layout)); !errors.Is(err, fs.ErrNotExist) {
						t.Errorf("exiftool dir appeared: %v", err)
					}
				}
				assertNoPartial(t, layout)
				contents := filepath.Dir(layout.InfoPlist)
				for _, p := range []string{filepath.Join(contents, "escaped"), filepath.Join(contents, "Resources", "escaped")} {
					if _, err := os.Lstat(p); err == nil {
						t.Errorf("%s was written", p)
					}
				}
				if b, _ := os.ReadFile(layout.Primary); string(b) != "v2" {
					t.Errorf("binary = %q, want v2", b)
				}
				if v, ok := RollbackInfo(layout); !ok || v != "1.0.0" {
					t.Errorf("rollback label = %q %v", v, ok)
				}
				if len(*signed) != 1 {
					t.Errorf("re-signed %d times, want 1", len(*signed))
				}
			})
		}
	}
}

func TestRollbackKeepsBundleExiftoolWhenRestoreFails(t *testing.T) {
	layout := bundleLayout(t, "13.68")
	stubBundleSeams(t, layout)
	applyBundle(t, layout, releaseTar(t, "13.70"))
	renameExiftool = func(from, to string) error {
		if strings.HasSuffix(from, ".previous") {
			return errors.New("rename refused")
		}
		return os.Rename(from, to)
	}

	if _, err := Rollback(layout); err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	if got := installedExiftool(layout); got != "13.70" {
		t.Errorf("ExifTool = %q, want 13.70", got)
	}
	assertNoPartial(t, layout)
}

func TestRollbackWithoutBundleLeavesResourcesAlone(t *testing.T) {
	layout := bundleLayout(t, "13.70")
	stubBundleSeams(t, layout)
	resources := bundleExiftoolDir(layout)
	writeTestFile(t, filepath.Join(resources+".previous", "exiftool"), "13.68")
	writeTestFile(t, layout.Primary+rollbackSuffix, "v0")
	writeTestFile(t, layout.Primary+rollbackVersionSuffix, "1.0.0")
	layout.InfoPlist = ""

	if _, err := Rollback(layout); err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	for dir, want := range map[string]string{resources: "13.70", resources + ".previous": "13.68"} {
		if b, _ := os.ReadFile(filepath.Join(dir, "exiftool")); string(b) != want {
			t.Errorf("%s = %q, want %q", dir, b, want)
		}
	}
}

func TestApplyWithoutBundleLeavesResourcesAlone(t *testing.T) {
	layout := bundleLayout(t, "13.68")
	stubBundleSeams(t, layout)
	resources := bundleExiftoolDir(layout)
	layout.InfoPlist = ""

	res := applyBundle(t, layout, releaseTar(t, "13.70"))

	if runtime.GOOS != "windows" && res.Warning != "" {
		t.Errorf("warning: %s", res.Warning)
	}
	if b, _ := os.ReadFile(filepath.Join(resources, "exiftool")); string(b) != "13.68" {
		t.Errorf("ExifTool = %q, want untouched 13.68", b)
	}
}
