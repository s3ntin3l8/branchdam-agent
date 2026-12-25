package ingest

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestDualWriteKeepsFinalNamesEmptyWhileCopying(t *testing.T) {
	dir := t.TempDir()
	src := writeSourceFile(t, dir, 4096)
	archivePath := filepath.Join(dir, "archive", "photo.bin")
	localPath := filepath.Join(dir, "local", "photo.bin")

	seen := false
	_, err := DualWrite(src, archivePath, localPath, WithProgress(func(int64) {
		seen = true
		for _, p := range []string{archivePath, localPath} {
			if _, err := os.Lstat(p); !os.IsNotExist(err) {
				t.Errorf("%s exists mid-copy, stat err = %v", p, err)
			}
		}
	}))
	if err != nil {
		t.Fatalf("DualWrite: %v", err)
	}
	if !seen {
		t.Fatal("progress callback never ran")
	}
	for _, p := range []string{archivePath, localPath} {
		if _, err := os.Lstat(agentTempName(p)); !os.IsNotExist(err) {
			t.Errorf("temp for %s left behind, stat err = %v", p, err)
		}
	}
}

// A destination that appears during the copy is left alone, and the copy
// already renamed into place (local) is rolled back.
func TestDualWriteRollsBackWhenArchiveRenameRefused(t *testing.T) {
	dir := t.TempDir()
	src := writeSourceFile(t, dir, 4096)
	archivePath := filepath.Join(dir, "archive", "photo.bin")
	localPath := filepath.Join(dir, "local", "photo.bin")

	_, err := DualWrite(src, archivePath, localPath, WithProgress(func(int64) {
		if err := os.WriteFile(archivePath, []byte("someone else's"), 0o644); err != nil {
			t.Error(err)
		}
	}))
	if err == nil {
		t.Fatal("expected DualWrite to refuse to overwrite the archive destination")
	}
	if got, err := os.ReadFile(archivePath); err != nil || string(got) != "someone else's" {
		t.Errorf("archive destination = %q, %v; want it untouched", got, err)
	}
	for _, p := range []string{localPath, agentTempName(localPath), agentTempName(archivePath)} {
		if _, err := os.Lstat(p); !os.IsNotExist(err) {
			t.Errorf("%s left behind, stat err = %v", p, err)
		}
	}
}

// The state a killed ingest leaves: truncated temp files and nothing under
// the final names. The retry must take the unsuffixed name.
func TestIngestCardOverLeftoverTempFiles(t *testing.T) {
	cardDir := t.TempDir()
	content := bytes.Repeat([]byte("x"), 4096)
	if err := os.WriteFile(filepath.Join(cardDir, "IMG_1.JPG"), content, 0o644); err != nil {
		t.Fatal(err)
	}
	e := newTestEngine(t, &fakeClient{}, t.TempDir(), t.TempDir())

	finals := []string{
		filepath.Join(e.Ingest.ArchiveRoot, "IMG_1.JPG"),
		filepath.Join(e.Ingest.LocalEditRoot, "IMG_1.JPG"),
	}
	for _, p := range finals {
		if err := os.WriteFile(agentTempName(p), content[:8], 0o644); err != nil {
			t.Fatal(err)
		}
	}

	res, err := e.IngestCard(context.Background(), cardDir)
	if err != nil {
		t.Fatalf("IngestCard: %v", err)
	}
	if len(res.Files) != 1 || res.Files[0].Err != nil {
		t.Fatalf("files = %+v", res.Files)
	}
	for i, p := range finals {
		if got := []string{res.Files[0].ArchivePath, res.Files[0].LocalPath}[i]; got != p {
			t.Errorf("destination = %s, want %s", got, p)
		}
		if got, err := os.ReadFile(p); err != nil || !bytes.Equal(got, content) {
			t.Errorf("%s: %d bytes, %v; want the complete source", p, len(got), err)
		}
		if _, err := os.Lstat(agentTempName(p)); !os.IsNotExist(err) {
			t.Errorf("temp for %s left behind, stat err = %v", p, err)
		}
	}
}
