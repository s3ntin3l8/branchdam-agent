package ingest

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestCountImportable(t *testing.T) {
	root := t.TempDir()
	day := func(d int) time.Time { return time.Date(2026, time.March, d, 12, 0, 0, 0, time.UTC) }
	write := func(rel string, size, d int) {
		t.Helper()
		path := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, make([]byte, size), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, day(d), day(d)); err != nil {
			t.Fatal(err)
		}
	}
	write("DCIM/100/IMG_0001.JPG", 10, 5)
	write("DCIM/100/IMG_0002.ARW", 20, 3)
	write("DCIM/100/MVI_0003.MP4", 40, 9)
	write("DCIM/100/IMG_0001.XMP", 1, 7)
	write("DCIM/100/notes.txt", 80, 20)
	// Skipped by shouldSkipDir and shouldSkipByName.
	write(".Trashes/501/IMG_9999.JPG", 1000, 1)
	write("DCIM/100/._IMG_0001.JPG", 1000, 28)

	for _, tc := range []struct {
		name    string
		allowed []string
		want    ImportableCounts
	}{
		{"all extensions", nil, ImportableCounts{Files: 5, Bytes: 151, Photos: 2, Videos: 1, Oldest: day(3), Newest: day(20)}},
		{"allowlist", []string{".jpg", "mp4"}, ImportableCounts{Files: 2, Bytes: 50, Photos: 1, Videos: 1, Oldest: day(5), Newest: day(9)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := CountImportable(context.Background(), root, tc.allowed)
			if err != nil {
				t.Fatal(err)
			}
			if !got.Oldest.Equal(tc.want.Oldest) || !got.Newest.Equal(tc.want.Newest) {
				t.Errorf("got dates %v..%v, want %v..%v", got.Oldest, got.Newest, tc.want.Oldest, tc.want.Newest)
			}
			got.Oldest, got.Newest = tc.want.Oldest, tc.want.Newest
			if got != tc.want {
				t.Errorf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestCountImportableErrors(t *testing.T) {
	if _, err := CountImportable(context.Background(), filepath.Join(t.TempDir(), "gone"), nil); err == nil {
		t.Error("expected an error for a missing root")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := CountImportable(ctx, t.TempDir(), nil); err == nil {
		t.Error("expected an error for a canceled context")
	}
}
