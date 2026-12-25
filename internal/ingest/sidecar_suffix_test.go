package ingest

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
)

// A sidecar follows its master's collision suffix, whether it was matched by
// full file name or by stem, and a re-run recognises what it placed (#594).
func TestSidecarTakesMasterCollisionSuffix(t *testing.T) {
	templates := []struct {
		name, tpl           string
		master, byName, stm string // names card B's files land under
	}{
		{"default", "{original_name}", "IMG_1_2.CR3", "IMG_1_2.CR3.xmp", "IMG_1_2.xmp"},
		{"custom", "{stem}_cam.{ext}", "IMG_1_2_cam.CR3", "IMG_1_2_cam.CR3.xmp", "IMG_1_2_cam.xmp"},
	}
	for _, mode := range []string{"nas", "offline"} {
		for _, tc := range templates {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				dir := t.TempDir()
				local := filepath.Join(dir, "local")
				e := newTestEngine(t, &fakeClient{}, filepath.Join(dir, "archive"), local)
				e.Ingest.UploadStream = new(false)
				e.Ingest.PathTemplate = tc.tpl
				e.NewNodeUUID = func() (string, error) { return branchdam.MintEventUUID(), nil }
				if mode == "offline" {
					e.Queue = openStoreT(t)
					e.Tier0ContainerRoot = "/storage/staging/agent-1"
				}
				ingest := func(card string) {
					t.Helper()
					var errs []error
					if mode == "offline" {
						res, err := e.IngestCardOffline(context.Background(), card)
						errs = append(errs, err)
						for _, f := range res.Files {
							errs = append(errs, f.Err)
						}
					} else {
						res, err := e.IngestCard(context.Background(), card)
						errs = append(errs, err)
						for _, f := range res.Files {
							errs = append(errs, f.Err)
						}
					}
					for _, err := range errs {
						if err != nil {
							t.Fatalf("ingest %s: %v", card, err)
						}
					}
				}

				mtime := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
				cardA := filepath.Join(dir, "cardA")
				writeUploadCardFile(t, cardA, "IMG_1.CR3", "raw from card A", mtime)
				ingest(cardA)
				cardB := filepath.Join(dir, "cardB")
				writeUploadCardFile(t, cardB, "IMG_1.CR3", "a different raw from card B", mtime)
				writeUploadCardFile(t, cardB, "IMG_1.CR3.xmp", "by-name xmp for card B", mtime)
				writeUploadCardFile(t, cardB, "IMG_1.xmp", "stem xmp for card B", mtime)
				want := map[string]string{
					tc.master: "a different raw from card B",
					tc.byName: "by-name xmp for card B",
					tc.stm:    "stem xmp for card B",
				}

				// The second pass is the re-run: nothing new may appear.
				for pass := range 2 {
					ingest(cardB)
					entries, err := os.ReadDir(local)
					if err != nil {
						t.Fatal(err)
					}
					if len(entries) != len(want)+1 {
						t.Fatalf("pass %d: got %v, want card A's master plus %v", pass, entries, want)
					}
					for name, content := range want {
						got, err := os.ReadFile(filepath.Join(local, name))
						if err != nil || string(got) != content {
							t.Fatalf("pass %d: %s = %q, %v; want %q", pass, name, got, err, content)
						}
					}
				}
			})
		}
	}
}
