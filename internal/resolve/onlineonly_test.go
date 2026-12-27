package resolve

import (
	"bytes"
	"context"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestSyncDoesNotOpenOnlineOnlyClips(t *testing.T) {
	paths := writeClips(t, "a.mov", "b.mov")
	var opened []string
	var logs bytes.Buffer
	cache := &FastHashCache{
		onlineOnly: func(i fs.FileInfo) bool { return i.Name() == "b.mov" },
		open: func(p string) (*os.File, error) {
			opened = append(opened, filepath.Base(p))
			return os.Open(p)
		},
	}
	client := &matchingSubmitter{}
	s := &Syncer{
		DB: matchFixture(t, paths...), AgentID: "agent-a", DatabaseURL: "file:/tmp/resolve.db",
		SnapshotClient: client, FastHashes: cache, Logger: slog.New(slog.NewTextHandler(&logs, nil)),
	}
	if _, err := s.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(opened, []string{"a.mov"}) {
		t.Fatalf("opened = %v, want only a.mov", opened)
	}
	if len(client.calls) != 1 {
		t.Fatalf("posts = %d, want 1", len(client.calls))
	}
	got := fingerprinted(client.calls[0])
	if has, ok := got["b.mov"]; !ok || has || !got["a.mov"] {
		t.Fatalf("fingerprinted = %v, want a.mov with and b.mov without a hash", got)
	}
	out := logs.String()
	if strings.Count(out, "online-only files") != 1 || !strings.Contains(out, "files=1") ||
		!strings.Contains(out, "b.mov") || strings.Contains(out, "cannot read clips") {
		t.Fatalf("log:\n%s", out)
	}
}

func TestOnlineOnlyFileKeepsItsCachedHash(t *testing.T) {
	path := writeClips(t, "a.mov")[0]
	online := false
	cache := &FastHashCache{onlineOnly: func(fs.FileInfo) bool { return online }}
	want, _, err := cache.fingerprint(context.Background(), path)
	if err != nil || want == "" {
		t.Fatalf("first read = %q, %v", want, err)
	}
	online = true
	cache.BeginPass()
	if got, _, err := cache.fingerprint(context.Background(), path); err != nil || got != want {
		t.Fatalf("evicted file = %q, %v, want the cached %q", got, err, want)
	}
}

func TestOnlineOnlyRenderOutputIsNotOpened(t *testing.T) {
	film := writeClips(t, "film.mp4")[0]
	db := renderDB(t, oneClip, []testJob{job(film, time.Now().Add(-time.Hour))})
	cache := &FastHashCache{
		onlineOnly: func(fs.FileInfo) bool { return true },
		open: func(p string) (*os.File, error) {
			t.Errorf("opened %q", p)
			return os.Open(p)
		},
	}
	snapshot, logs := syncRenders(t, db, cache)
	if len(snapshot.Renders) != 0 {
		t.Fatalf("renders = %+v, want none", snapshot.Renders)
	}
	if !strings.Contains(logs, "online-only files") || strings.Contains(logs, "output was not read") {
		t.Fatalf("log:\n%s", logs)
	}
}
