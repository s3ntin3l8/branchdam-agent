package resolve

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
	"github.com/s3ntin3l8/branchdam-agent/internal/hashing"
)

type matchingSubmitter struct{ ctxCheckingSubmitter }

func (*matchingSubmitter) HasCapability(name string) bool {
	return name == branchdam.CapabilityResolveClipMatching
}

// matchFixture is a database with one timeline holding the given paths.
func matchFixture(t *testing.T, paths ...string) *DB {
	t.Helper()
	clips := make([]struct {
		timelineID, timelineName, seqID, trackID, itemID, name, mediaPath, inPoint, start, duration string
	}, len(paths))
	for i, p := range paths {
		clips[i].timelineID, clips[i].timelineName, clips[i].seqID, clips[i].trackID = "tl1", "Master", "seq1", "track1"
		clips[i].itemID, clips[i].name, clips[i].mediaPath = "item-"+string(rune('a'+i)), "clip", p
		clips[i].inPoint, clips[i].start, clips[i].duration = "0", "0", "10"
	}
	db := openTestDBForSyncWithClips(t, clips)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func writeClips(t *testing.T, names ...string) []string {
	t.Helper()
	dir := t.TempDir()
	var paths []string
	for _, n := range names {
		p := filepath.Join(dir, n)
		if err := os.WriteFile(p, []byte(n), 0o600); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, p)
	}
	return paths
}

func fingerprinted(s branchdam.ResolveSnapshot) map[string]bool {
	got := map[string]bool{}
	for _, m := range s.Memberships {
		got[filepath.Base(m.MediaFilePath)] = m.FastHash != "" && m.SizeBytes > 0 && len(m.EvidenceJSON) > 0
	}
	return got
}

// manualDeadline is a context whose deadline expires when done is closed.
type manualDeadline struct {
	context.Context
	done chan struct{}
}

func (c *manualDeadline) Done() <-chan struct{} { return c.done }

func (c *manualDeadline) Err() error {
	select {
	case <-c.done:
		return context.DeadlineExceeded
	default:
		return nil
	}
}

func TestFastHashStalledReadAndDeadlineStillPost(t *testing.T) {
	paths := writeClips(t, "a.mov", "b.mov", "c.mov")
	release := make(chan struct{})
	defer close(release)
	var logs bytes.Buffer
	for _, tc := range []struct {
		name    string
		perFile time.Duration
		expire  bool // the pass deadline expires while b stalls
		want    map[string]bool
		log     string
	}{
		// b stalls: it is given up on after its own bound and c is still read.
		// The bound is generous because a and c must be read within it.
		{"per-file bound", 2 * time.Second, false,
			map[string]bool{"a.mov": true, "b.mov": false, "c.mov": true}, "cannot read clips"},
		// b stalls until the pass deadline: b and c go without a hash.
		{"pass deadline", time.Minute, true,
			map[string]bool{"a.mov": true, "b.mov": false, "c.mov": false}, "files=2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs.Reset()
			// Expired by hand, so a slow database read cannot use it up.
			ctx := &manualDeadline{Context: context.Background(), done: make(chan struct{})}
			cache := &FastHashCache{timeout: tc.perFile, hash: func(r io.ReaderAt, size int64) (string, error) {
				if strings.HasSuffix(r.(*os.File).Name(), "b.mov") {
					if tc.expire {
						close(ctx.done)
					}
					<-release
					return "", errors.New("released")
				}
				return hashing.FastHash(r, size)
			}}
			client := &matchingSubmitter{}
			s := &Syncer{
				DB: matchFixture(t, paths...), AgentID: "agent-a", DatabaseURL: "file:/tmp/resolve.db",
				SnapshotClient: client, FastHashes: cache, Logger: slog.New(slog.NewTextHandler(&logs, nil)),
			}
			if _, err := s.Sync(ctx); err != nil {
				t.Fatal(err)
			}
			if len(client.calls) != 1 {
				t.Fatalf("posts = %d, want 1", len(client.calls))
			}
			got := fingerprinted(client.calls[0])
			for name, want := range tc.want {
				if has, ok := got[name]; !ok || has != want {
					t.Errorf("%s: in snapshot %v, fingerprinted %v, want %v", name, ok, has, want)
				}
			}
			if !strings.Contains(logs.String(), tc.log) {
				t.Errorf("log lacks %q:\n%s", tc.log, logs.String())
			}
		})
	}
}

func TestFastHashCacheReadsOnlyChangedFiles(t *testing.T) {
	paths := writeClips(t, "a.mov")
	reads := 0
	cache := &FastHashCache{hash: func(r io.ReaderAt, size int64) (string, error) {
		reads++
		return hashing.FastHash(r, size)
	}}
	db := matchFixture(t, paths[0])
	sync := func(ctx context.Context) branchdam.ResolveSnapshot {
		t.Helper()
		client := &matchingSubmitter{}
		s := &Syncer{DB: db, AgentID: "agent-a", DatabaseURL: "file:/tmp/resolve.db", SnapshotClient: client, FastHashes: cache}
		cache.BeginPass()
		if _, err := s.Sync(ctx); err != nil {
			t.Fatal(err)
		}
		return client.calls[0]
	}
	sync(context.Background())
	sync(context.Background())
	if reads != 1 {
		t.Fatalf("reads after two passes = %d, want 1", reads)
	}
	// An expired deadline still sends a cached hash.
	hash, size, err := cache.fingerprint(expired(t), paths[0])
	if err != nil || hash == "" || size == 0 {
		t.Fatalf("cached after deadline = %q, %d, %v", hash, size, err)
	}
	if err := os.WriteFile(paths[0], []byte("longer content"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := cache.fingerprint(expired(t), paths[0]); !errors.Is(err, errNotReached) {
		t.Fatalf("changed file after deadline: err = %v", err)
	}
	sync(context.Background())
	if reads != 2 {
		t.Fatalf("reads after a change = %d, want 2", reads)
	}
}

func expired(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	t.Cleanup(cancel)
	return ctx
}
