// Package exiftoolpin holds the checks that keep the pinned ExifTool
// (VERSION, SHA256SUMS), the notices that name it and the fetch script
// consistent. It has no non-test code.
package exiftoolpin

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func readTrim(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(b))
}

func TestNoticesVersionMatchesPin(t *testing.T) {
	ver := readTrim(t, "VERSION")
	notices := readTrim(t, filepath.Join("..", "..", "THIRD_PARTY_NOTICES.md"))

	m := regexp.MustCompile(`(?m)^\| Version \| (\S+) \|`).FindStringSubmatch(notices)
	if m == nil {
		t.Fatal("THIRD_PARTY_NOTICES.md has no ExifTool version row")
	}
	if m[1] != ver {
		t.Errorf("THIRD_PARTY_NOTICES.md names ExifTool %s, VERSION pins %s", m[1], ver)
	}
	for _, f := range []string{"Image-ExifTool-" + ver + ".tar.gz", "exiftool-" + ver + "_64.zip"} {
		if !strings.Contains(notices, "/files/"+f+"/download") {
			t.Errorf("THIRD_PARTY_NOTICES.md lacks the SourceForge URL of %s", f)
		}
		if !strings.Contains(readTrim(t, "SHA256SUMS"), "  "+f) {
			t.Errorf("SHA256SUMS lacks %s", f)
		}
	}
	if !strings.Contains(readTrim(t, "LICENSE"), "Copyright 2003-") {
		t.Error("LICENSE lacks ExifTool's copyright notice")
	}
}

// fakeUpstream writes the two archives (with VERSION ver) into dir and
// returns their sha256 sums.
func fakeUpstream(t *testing.T, dir, ver string) (tarSum, zipSum string) {
	t.Helper()
	tarName := filepath.Join(dir, "Image-ExifTool-"+ver+".tar.gz")
	f, err := os.Create(tarName)
	if err != nil {
		t.Fatal(err)
	}
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	for name, body := range map[string]string{
		"Image-ExifTool-" + ver + "/exiftool":   "#!/usr/bin/perl\n",
		"Image-ExifTool-" + ver + "/README":     "readme\n",
		"Image-ExifTool-" + ver + "/lib/Foo.pm": "1;\n",
	} {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(body))}); err != nil {
			t.Fatal(err)
		}
		_, _ = tw.Write([]byte(body))
	}
	_ = tw.Close()
	_ = gz.Close()
	_ = f.Close()

	zipName := filepath.Join(dir, "exiftool-"+ver+"_64.zip")
	zf, err := os.Create(zipName)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(zf)
	for _, name := range []string{"exiftool-" + ver + "_64/exiftool(-k).exe", "exiftool-" + ver + "_64/exiftool_files/LICENSE", "exiftool-" + ver + "_64/README.txt"} {
		w, _ := zw.Create(name)
		_, _ = w.Write([]byte("x"))
	}
	_ = zw.Close()
	_ = zf.Close()

	sum := func(p string) string {
		b, _ := os.ReadFile(p)
		h := sha256.Sum256(b)
		return hex.EncodeToString(h[:])
	}
	return sum(tarName), sum(zipName)
}

func runFetch(t *testing.T, pin, upstream, out string) ([]byte, error) {
	t.Helper()
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not available")
	}
	for _, tool := range []string{"tar", "unzip"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not available", tool)
		}
	}
	cmd := exec.Command("bash", filepath.Join("..", "..", "tools", "fetch-exiftool.sh"))
	cmd.Env = append(os.Environ(),
		"EXIFTOOL_PIN_DIR="+pin,
		"EXIFTOOL_BASE_URL=file://"+upstream,
		"EXIFTOOL_OUT="+out,
	)
	return cmd.CombinedOutput()
}

func setupFetch(t *testing.T, tarSumOverride string) (pin, upstream, out string) {
	t.Helper()
	const ver = "9.99"
	pin, upstream, out = t.TempDir(), t.TempDir(), filepath.Join(t.TempDir(), "third_party", "exiftool")
	tarSum, zipSum := fakeUpstream(t, upstream, ver)
	if tarSumOverride != "" {
		tarSum = tarSumOverride
	}
	must := func(err error) {
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.WriteFile(filepath.Join(pin, "VERSION"), []byte(ver+"\n"), 0o644))
	must(os.WriteFile(filepath.Join(pin, "LICENSE"), []byte("licence\n"), 0o644))
	must(os.WriteFile(filepath.Join(pin, "SHA256SUMS"), []byte(fmt.Sprintf("%s  Image-ExifTool-%s.tar.gz\n%s  exiftool-%s_64.zip\n", tarSum, ver, zipSum, ver)), 0o644))
	return pin, upstream, out
}

func TestFetchUnpacksVerifiedArchives(t *testing.T) {
	pin, upstream, out := setupFetch(t, "")
	if b, err := runFetch(t, pin, upstream, out); err != nil {
		t.Fatalf("fetch failed: %v\n%s", err, b)
	}
	for _, p := range []string{"darwin/exiftool", "darwin/lib/Foo.pm", "darwin/LICENSE", "darwin/THIRD_PARTY_NOTICES.md", "windows/exiftool.exe", "windows/exiftool_files/LICENSE", "windows/LICENSE", "windows/THIRD_PARTY_NOTICES.md"} {
		if _, err := os.Stat(filepath.Join(out, p)); err != nil {
			t.Errorf("missing %s: %v", p, err)
		}
	}
	if _, err := os.Stat(filepath.Join(out, "windows", "exiftool(-k).exe")); err == nil {
		t.Error("exiftool(-k).exe was not renamed")
	}
}

func TestFetchChecksumMismatchFailsAndLeavesNothing(t *testing.T) {
	pin, upstream, out := setupFetch(t, strings.Repeat("0", 64))
	b, err := runFetch(t, pin, upstream, out)
	if err == nil {
		t.Fatalf("fetch succeeded despite a checksum mismatch:\n%s", b)
	}
	if !strings.Contains(string(b), "mismatch") {
		t.Errorf("output does not mention the mismatch: %s", b)
	}
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Errorf("unpacked tree left behind after a mismatch: %v", err)
	}
}
