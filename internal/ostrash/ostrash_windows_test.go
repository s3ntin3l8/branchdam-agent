//go:build windows

package ostrash

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf16"
)

// This test uses the real Recycle Bin; it removes its own entry afterwards.
func TestMoveRecycleBin(t *testing.T) {
	name := fmt.Sprintf("branchdam-ostrash-test-%d-%d.txt", os.Getpid(), time.Now().UnixNano())
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Move(p); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(p); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("file still present: %v", err)
	}

	// A file that is gone may also have been deleted for good. The Recycle
	// Bin keeps an "$I..." record holding the original path (UTF-16LE) next
	// to the "$R..." file holding the content.
	info := findRecycleRecord(t, filepath.VolumeName(p), name)
	content := filepath.Join(filepath.Dir(info), "$R"+strings.TrimPrefix(filepath.Base(info), "$I"))
	t.Cleanup(func() {
		for _, f := range []string{content, info} {
			if err := os.Remove(f); err != nil {
				t.Logf("cleanup: %v", err)
			}
		}
	})
	if b, err := os.ReadFile(content); err != nil || string(b) != "x" {
		t.Fatalf("recycled content = %q, %v", b, err)
	}
}

func findRecycleRecord(t *testing.T, volume, name string) string {
	t.Helper()
	var want []byte
	for _, u := range utf16.Encode([]rune(name)) {
		want = binary.LittleEndian.AppendUint16(want, u)
	}
	// One folder per user SID; other users' folders are unreadable and
	// simply yield no matches.
	records, err := filepath.Glob(volume + `\$Recycle.Bin\*\$I*`)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range records {
		if b, err := os.ReadFile(r); err == nil && bytes.Contains(b, want) {
			return r
		}
	}
	t.Fatalf("%s is not in the Recycle Bin on %s (%d records checked)", name, volume, len(records))
	return ""
}

func TestAvailable(t *testing.T) {
	if !Available(filepath.Join(t.TempDir(), "a.jpg")) {
		t.Error("the temp folder's fixed drive: want true")
	}
	if Available(`\\server\share\a.jpg`) {
		t.Error("a network share: want false")
	}
}
