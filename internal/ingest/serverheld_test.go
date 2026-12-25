package ingest

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
)

// The server locations the content-check fakes of this package report:
// /storage/archive is the Tier-3 archive newTestEngine maps to.
var testStorageLocations = []branchdam.StorageLocation{
	{ID: 1, Tier: branchdam.TierMasterArchive, RootPath: "/storage/archive"},
	{ID: 2, Tier: branchdam.TierLocalStaging, RootPath: "/storage/staging"},
}

func testHandshake() (*branchdam.HandshakeResponse, error) {
	return &branchdam.HandshakeResponse{OK: true, StorageLocations: testStorageLocations}, nil
}

func (f *fakeCheckContentClient) Handshake(context.Context, branchdam.HandshakeRequest) (*branchdam.HandshakeResponse, error) {
	return testHandshake()
}

func (duplicateCheckClient) Handshake(context.Context, branchdam.HandshakeRequest) (*branchdam.HandshakeResponse, error) {
	return testHandshake()
}

func (scriptedCheckClient) Handshake(context.Context, branchdam.HandshakeRequest) (*branchdam.HandshakeResponse, error) {
	return testHandshake()
}

// matchClient reports every file as a live node at filePath and answers the
// handshake with locations or handshakeErr.
type matchClient struct {
	fakeClient
	filePath     string
	locations    []branchdam.StorageLocation
	handshakeErr error
	handshakes   int
}

func (m *matchClient) CheckContent(context.Context, branchdam.ContentCheckQuery) (branchdam.ContentCheckResult, error) {
	return branchdam.ContentCheckResult{Found: true, PossibleMatch: true, NodeUUID: "node-other", FilePath: m.filePath, LifecycleState: "ACTIVE"}, nil
}

func (m *matchClient) Handshake(context.Context, branchdam.HandshakeRequest) (*branchdam.HandshakeResponse, error) {
	m.handshakes++
	if m.handshakeErr != nil {
		return nil, m.handshakeErr
	}
	return &branchdam.HandshakeResponse{OK: true, StorageLocations: m.locations}, nil
}

var matchCases = []struct {
	name      string
	client    matchClient
	duplicate bool
}{
	{"node under a Tier-3 root", matchClient{filePath: "/storage/archive/a/IMG.jpg", locations: testStorageLocations}, true},
	{"node under a Tier-0 root", matchClient{filePath: "/storage/staging/a/IMG.jpg", locations: testStorageLocations}, false},
	{"node under no listed root", matchClient{filePath: "/elsewhere/IMG.jpg", locations: testStorageLocations}, false},
	{"root is only a name prefix", matchClient{filePath: "/storage/archive-old/IMG.jpg", locations: testStorageLocations}, false},
	{"Tier-0 root inside the Tier-3 root", matchClient{filePath: "/storage/archive/staging/IMG.jpg", locations: []branchdam.StorageLocation{
		{Tier: branchdam.TierMasterArchive, RootPath: "/storage/archive"},
		{Tier: branchdam.TierLocalStaging, RootPath: "/storage/archive/staging/"},
	}}, false},
	{"no location list", matchClient{filePath: "/storage/archive/a/IMG.jpg"}, false},
	{"handshake fails", matchClient{filePath: "/storage/archive/a/IMG.jpg", handshakeErr: errors.New("boom")}, false},
}

func TestIngestCardDuplicateNeedsAServerHeldNode(t *testing.T) {
	for _, tc := range matchCases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			cardRoot, archiveRoot, localRoot := filepath.Join(dir, "card"), filepath.Join(dir, "archive"), filepath.Join(dir, "local")
			writeCardFile(t, cardRoot, "IMG_1.jpg", []byte("one"))
			writeCardFile(t, cardRoot, "IMG_2.jpg", []byte("two"))
			client := tc.client
			e := newTestEngine(t, &client, archiveRoot, localRoot)

			res, err := e.IngestCard(context.Background(), cardRoot)
			if err != nil {
				t.Fatal(err)
			}
			for _, fr := range res.Files {
				if fr.Err != nil || fr.Skipped != tc.duplicate {
					t.Fatalf("%s: Skipped=%v Err=%v, want Skipped=%v", fr.SourcePath, fr.Skipped, fr.Err, tc.duplicate)
				}
				for _, p := range []string{fr.ArchivePath, fr.LocalPath} {
					if _, statErr := os.Stat(p); os.IsNotExist(statErr) != tc.duplicate {
						t.Errorf("%s: stat err=%v, want removed=%v", p, statErr, tc.duplicate)
					}
				}
			}
			wantPosts := 2
			if tc.duplicate {
				wantPosts = 0
			}
			if len(client.calls) != wantPosts {
				t.Errorf("posts = %d, want %d", len(client.calls), wantPosts)
			}
			if client.handshakes != 1 {
				t.Errorf("handshakes = %d, want 1 per pass", client.handshakes)
			}
		})
	}
}

// The offline route applies the same rule: a match that is not server-held
// keeps the local copy and queues it for the archive.
func TestIngestCardOfflineDuplicateNeedsAServerHeldNode(t *testing.T) {
	for _, tc := range matchCases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			cardRoot, archiveRoot, localRoot := filepath.Join(dir, "card"), filepath.Join(dir, "archive"), filepath.Join(dir, "local")
			writeCardFile(t, cardRoot, "IMG_1.jpg", []byte("one"))
			client := tc.client
			e := newOfflineTestEngine(t, &client, archiveRoot, localRoot, "/storage/staging/b", openStoreT(t))

			res, err := e.IngestCardOffline(context.Background(), cardRoot)
			if err != nil {
				t.Fatal(err)
			}
			fr := res.Files[0]
			if fr.Err != nil || fr.Skipped != tc.duplicate || fr.Queued == tc.duplicate {
				t.Fatalf("Skipped=%v Queued=%v Err=%v, want duplicate=%v", fr.Skipped, fr.Queued, fr.Err, tc.duplicate)
			}
		})
	}
}

// Copies already at both destinations, unknown to the queue: a node the
// server does not hold itself is no evidence, so the file is registered.
func TestIngestCardReingestRegistersDespiteStagingNode(t *testing.T) {
	dir := t.TempDir()
	cardRoot, archiveRoot, localRoot := filepath.Join(dir, "card"), filepath.Join(dir, "archive"), filepath.Join(dir, "local")
	seedPresentCopies(t, cardRoot, archiveRoot, localRoot, "IMG_1.jpg", []byte("one"))
	client := &matchClient{filePath: "/storage/staging/a/IMG_1.jpg", locations: testStorageLocations}
	e := newTestEngine(t, client, archiveRoot, localRoot)

	res, err := e.IngestCard(context.Background(), cardRoot)
	if err != nil {
		t.Fatal(err)
	}
	if fr := res.Files[0]; fr.Err != nil || fr.Skipped || fr.EventID == "" {
		t.Fatalf("Skipped=%v EventID=%q Err=%v, want registered", fr.Skipped, fr.EventID, fr.Err)
	}
}

// A card ingested offline whose archive copy then FAILED (the local copy was
// edited) is ingested again online: the node this device registered at its
// Tier-0 path must not make the original look safe.
func TestIngestCardAfterFailedArchiveCopyArchivesTheOriginal(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	cardRoot, archiveRoot, localRoot := filepath.Join(dir, "card"), filepath.Join(dir, "archive"), filepath.Join(dir, "local")
	original := []byte("original-bytes")
	writeCardFile(t, cardRoot, "IMG_1.jpg", original)
	store := openStoreT(t)
	offline := newOfflineTestEngine(t, &fakeClient{}, archiveRoot, localRoot, "/storage/staging/a", store)
	first, err := offline.IngestCardOffline(ctx, cardRoot)
	if err != nil || first.Files[0].Err != nil {
		t.Fatalf("offline ingest: %v / %+v", err, first.Files)
	}
	if err := os.WriteFile(first.Files[0].LocalPath, []byte("edited"), 0o644); err != nil {
		t.Fatal(err)
	}
	stats, err := Drain(ctx, &fakeDrainClient{}, store, "test-agent", nil)
	if err != nil || stats.ArchiveCopiesFailed != 1 {
		t.Fatalf("drain: err=%v ArchiveCopiesFailed=%d, want 1", err, stats.ArchiveCopiesFailed)
	}

	client := &matchClient{filePath: "/storage/staging/a/IMG_1.jpg", locations: testStorageLocations}
	online := newTestEngine(t, client, archiveRoot, localRoot)
	online.Queue = store
	online.NewNodeUUID = func() (string, error) { return "second-uuid", nil }
	res, err := online.IngestCard(ctx, cardRoot)
	if err != nil {
		t.Fatal(err)
	}
	fr := res.Files[0]
	if fr.Err != nil || fr.Skipped || fr.EventID == "" {
		t.Fatalf("Skipped=%v EventID=%q Err=%v, want registered", fr.Skipped, fr.EventID, fr.Err)
	}
	if got, err := os.ReadFile(fr.ArchivePath); err != nil || !bytes.Equal(got, original) {
		t.Errorf("archive copy = %q (err=%v), want the original", got, err)
	}
}

// The server aliases the uuid of duplicate content onto its existing node
// and answers that uuid's rebase ALIASED, naming the other node: the row
// must finish rather than stay pending or fail.
func TestDrainFinishesAnAliasedRebase(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	cardRoot, archiveRoot, localRoot := filepath.Join(dir, "card"), filepath.Join(dir, "archive"), filepath.Join(dir, "local")
	writeCardFile(t, cardRoot, "IMG_1.jpg", []byte("one"))
	store := openStoreT(t)
	client := &matchClient{filePath: "/storage/staging/a/IMG_1.jpg", locations: testStorageLocations}
	e := newOfflineTestEngine(t, client, archiveRoot, localRoot, "/storage/staging/b", store)
	res, err := e.IngestCardOffline(ctx, cardRoot)
	if err != nil || res.Files[0].Err != nil {
		t.Fatalf("offline ingest: %v / %+v", err, res.Files)
	}

	drainer := &fakeDrainClient{rebase: func(branchdam.RebaseRequest) (*branchdam.RebaseResponse, error) {
		return &branchdam.RebaseResponse{NodeUUID: "node-other", Status: "ALIASED"}, nil
	}}
	later := func() time.Time { return time.Now().Add(MinRebaseDwell + time.Second) }
	stats, err := Drain(ctx, drainer, store, "test-agent", later)
	if err != nil || stats.RebasesDone != 1 || stats.Remaining != 0 {
		t.Fatalf("err=%v RebasesDone=%d Remaining=%d, want 1 and 0", err, stats.RebasesDone, stats.Remaining)
	}
}
