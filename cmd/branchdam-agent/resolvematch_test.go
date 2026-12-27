package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
	"github.com/s3ntin3l8/branchdam-agent/internal/hashing"
	runtimeState "github.com/s3ntin3l8/branchdam-agent/internal/runtime"
)

// matchServer records snapshot bodies and every other agent request.
type matchServer struct {
	mu     sync.Mutex
	bodies []string
	other  []string
}

func newMatchServer(t *testing.T, capabilities ...string) (*matchServer, *branchdam.Client) {
	t.Helper()
	rec := &matchServer{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		rec.mu.Lock()
		defer rec.mu.Unlock()
		switch r.URL.Path {
		case "/api/v1/agent/handshake":
			_ = json.NewEncoder(w).Encode(branchdam.HandshakeResponse{OK: true, Capabilities: capabilities})
		case "/api/v1/agent/resolve-snapshot":
			rec.bodies = append(rec.bodies, string(body))
			_ = json.NewEncoder(w).Encode(branchdam.ResolveSnapshotResponse{Created: 2, Refreshed: 1, Unresolved: 4, MatchedByFastHash: 3, FilmsLinked: 1})
		default:
			rec.other = append(rec.other, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return rec, branchdam.New(srv.URL, "test-key")
}

func matchSyncer(t *testing.T, client *branchdam.Client, clipPath string) *resolveDBSyncer {
	t.Helper()
	statePath := filepath.Join(t.TempDir(), "runtime.json")
	db := buildTestResolveDB(t, "tl-1", "seq-1", "trk-1", "item-1", clipPath)
	return &resolveDBSyncer{
		snapshotClient: client, checker: client, agentID: "agent-a", databaseURL: "file:" + db + "?mode=ro",
		virtualRoot: "/virtual/resolve", timeout: 5 * time.Second,
		loadState: func() (runtimeState.State, error) { return runtimeState.Load(statePath) },
		saveState: wireResolveStateWriter(statePath),
	}
}

func handshake(t *testing.T, client *branchdam.Client) {
	t.Helper()
	if _, err := client.Handshake(context.Background(), branchdam.HandshakeRequest{AgentID: "agent-a"}); err != nil {
		t.Fatal(err)
	}
}

func localClip(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "clip.mov")
	if err := os.WriteFile(path, []byte("original"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func member(t *testing.T, body string) branchdam.ResolveSnapshotMembership {
	t.Helper()
	var s branchdam.ResolveSnapshot
	if err := json.Unmarshal([]byte(body), &s); err != nil {
		t.Fatal(err)
	}
	if len(s.Memberships) != 1 {
		t.Fatalf("memberships = %+v", s.Memberships)
	}
	return s.Memberships[0]
}

func TestResolveSyncSendsFastHashes(t *testing.T) {
	server, client := newMatchServer(t, branchdam.CapabilityResolveClipMatching)
	handshake(t, client)
	path := localClip(t)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	want, err := hashing.FastHash(strings.NewReader("original"), info.Size())
	if err != nil {
		t.Fatal(err)
	}
	syncer := matchSyncer(t, client, path)

	summary, err := syncer.Sync(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	m := member(t, server.bodies[0])
	if m.FastHash != want || m.SizeBytes != info.Size() || m.SourceNodeUUID != "" || !strings.Contains(string(m.EvidenceJSON), `"placements"`) {
		t.Fatalf("member = %+v", m)
	}
	if len(server.other) != 0 {
		t.Fatalf("unexpected requests: %v", server.other)
	}
	if summary.Emitted != 3 || summary.Unidentified != 4 || strings.Contains(server.bodies[0], "dryRun") {
		t.Fatalf("summary = %+v, body = %s", summary, server.bodies[0])
	}

	// Same size and mtime, other bytes: the second pass must not read them.
	if err := os.WriteFile(path, []byte("changed!"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	if _, err := syncer.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if m := member(t, server.bodies[1]); m.FastHash != want {
		t.Fatalf("second pass fastHash = %q, want the cached %q", m.FastHash, want)
	}
}

func TestResolveSyncMissingClipHasNoHash(t *testing.T) {
	server, client := newMatchServer(t, branchdam.CapabilityResolveClipMatching)
	handshake(t, client)
	if _, err := matchSyncer(t, client, filepath.Join(t.TempDir(), "gone.mov")).Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if m := member(t, server.bodies[0]); m.FastHash != "" || m.SizeBytes != 0 || len(m.EvidenceJSON) != 0 {
		t.Fatalf("member = %+v", m)
	}
}

func TestResolveSyncWithoutCapabilitySendsNoNewFields(t *testing.T) {
	for _, tc := range []struct {
		name         string
		capabilities []string
		handshake    bool
	}{
		{"not listed", []string{branchdam.CapabilityCheckContent}, true},
		{"nothing listed", nil, true},
		{"before a handshake", []string{branchdam.CapabilityResolveClipMatching}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server, client := newMatchServer(t, tc.capabilities...)
			if tc.handshake {
				handshake(t, client)
			}
			syncer := matchSyncer(t, client, localClip(t))
			if _, err := syncer.Sync(context.Background()); err != nil {
				t.Fatal(err)
			}
			// "placements" is only in a membership's evidence.
			for _, field := range []string{"fastHash", "sizeBytes", "dryRun", "placements"} {
				if strings.Contains(server.bodies[0], field) {
					t.Errorf("body has %s: %s", field, server.bodies[0])
				}
			}
			syncer.dryRun = true
			if _, err := syncer.Sync(context.Background()); err != nil {
				t.Fatal(err)
			}
			if len(server.bodies) != 1 {
				t.Fatalf("a dry run posted: %v", server.bodies)
			}
		})
	}
}

func TestResolveSyncDryRunAsksTheServer(t *testing.T) {
	server, client := newMatchServer(t, branchdam.CapabilityResolveClipMatching)
	handshake(t, client)
	syncer := matchSyncer(t, client, localClip(t))
	syncer.dryRun = true

	summary, err := syncer.Sync(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(server.bodies) != 1 || !strings.Contains(server.bodies[0], `"dryRun":true`) || strings.Contains(server.bodies[0], "retireScopeId") {
		t.Fatalf("bodies = %v", server.bodies)
	}
	if !summary.DryRun || summary.Emitted != 3 || summary.EdgesAttached != 2 || summary.Unidentified != 4 {
		t.Fatalf("summary = %+v", summary)
	}
	st, err := syncer.loadState()
	if err != nil {
		t.Fatal(err)
	}
	if scopes := storedResolveScopes(st); len(scopes) != 0 {
		t.Fatalf("a dry run saved scopes: %v", scopes)
	}
}
