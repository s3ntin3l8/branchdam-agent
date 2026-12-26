package ingest

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/exiftool"
)

func TestIngestCardContinuesWhenExiftoolHangsOnOneFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake exiftool is a POSIX shell script")
	}
	dir := t.TempDir()
	// A -stay_open fake that answers every request except HANG.mp4's.
	fake := filepath.Join(dir, "exiftool")
	script := `#!/bin/sh
req=
while IFS= read -r line; do
  case "$line" in
    -execute)
      case "$req" in *HANG*) exec sleep 30 ;; esac
      echo '[{"EXIF:Model":"FakeCam"}]'
      echo '{ready}'
      req= ;;
    False) exit 0 ;;
    *) req="$req $line" ;;
  esac
done
`
	if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	cardRoot := filepath.Join(dir, "card")
	localRoot := filepath.Join(dir, "local")
	archiveRoot := filepath.Join(dir, "archive")
	names := []string{"A.mp4", "HANG.mp4", "Z.mp4"}
	for _, name := range names {
		writeUploadCardFile(t, cardRoot, name, "clip "+name, time.Date(2026, 8, 18, 12, 0, 0, 0, time.UTC))
	}

	e := newTestEngine(t, &fakeClient{}, archiveRoot, localRoot)
	e.Ingest.UploadStream = new(false)
	pool := exiftool.NewPool(fake)
	pool.Timeout = 2 * time.Second
	e.Exiftool = &Exiftool{path: fake, pool: pool}
	defer e.Close()

	result, err := e.IngestCard(context.Background(), cardRoot)
	if err != nil || len(result.Files) != len(names) {
		t.Fatalf("result = %+v, err = %v", result, err)
	}
	for _, file := range result.Files {
		name := filepath.Base(file.SourcePath)
		if file.Err != nil {
			t.Errorf("%s: %v", name, file.Err)
		}
		if hung := name == "HANG.mp4"; hung != (file.Exif == nil) {
			t.Errorf("%s: Exif = %+v", name, file.Exif)
		}
		for _, root := range []string{localRoot, archiveRoot} {
			if _, err := os.Stat(filepath.Join(root, name)); err != nil {
				t.Errorf("%s not copied: %v", name, err)
			}
		}
	}
}
