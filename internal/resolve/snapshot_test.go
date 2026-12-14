package resolve

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
	"github.com/s3ntin3l8/branchdam-agent/internal/nodeindex"
	"github.com/s3ntin3l8/branchdam-agent/internal/queue"
)

type fakeSnapshotSubmitter struct {
	calls    []branchdam.ResolveSnapshot
	response branchdam.ResolveSnapshotResponse
	err      error
}

func (f *fakeSnapshotSubmitter) PostResolveSnapshot(_ context.Context, snapshot branchdam.ResolveSnapshot) (*branchdam.ResolveSnapshotResponse, error) {
	f.calls = append(f.calls, snapshot)
	if f.err != nil {
		return nil, f.err
	}
	return &f.response, nil
}

func TestSnapshotAggregatesPlacementsAndProtectsUnresolved(t *testing.T) {
	clipRows := []struct {
		timelineID, timelineName, seqID, trackID, itemID, name, mediaPath, inPoint, start, duration string
	}{
		{"tl1", "Master", "seq1", "track1", "item-b", "clip B", `D:\Videos\a.mov`, "2", "20", "30"},
		{"tl1", "Master", "seq1", "track1", "item-a", "clip A", `D:\Videos\a.mov`, "1", "10", "30"},
		{"tl1", "Master", "seq1", "track1", "item-c", "missing", `D:\Videos\missing.mov`, "", "40", "10"},
	}
	db := openTestDBForSyncWithClips(t, clipRows)
	defer func() { _ = db.Close() }()
	client := &fakeSnapshotSubmitter{response: branchdam.ResolveSnapshotResponse{Created: 1, Unresolved: 1}}
	saved := false
	expectedScope := ScopeID("file:/tmp/resolve.db?mode=ro")
	s := &Syncer{
		DB: db, AgentID: "agent-a", DatabaseURL: "file:/tmp/resolve.db?mode=ro",
		UseSnapshot: true, SnapshotClient: client,
		Index:                &fakeIndex{entries: map[string]string{"/storage/a.mov": "018f0000-0000-7000-8000-000000000101"}},
		PathRewrites:         []PathRewrite{{From: `D:\Videos\`, To: "/storage/"}},
		LegacyTimelineIDs:    []string{"old-tl"},
		OnSuccessfulSnapshot: func(scope string) error { saved = scope == expectedScope; return nil },
	}
	stats, err := s.Sync(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(client.calls) != 1 || !saved || stats.Emitted != 1 || stats.Unresolved != 1 {
		t.Fatalf("snapshot result: calls=%d saved=%v stats=%+v", len(client.calls), saved, stats)
	}
	request := client.calls[0]
	if len(request.Timelines) != 1 || len(request.Memberships) != 2 || len(request.LegacyTimelineNodeUUIDs) != 1 {
		t.Fatalf("snapshot shape = %+v", request)
	}
	var ev struct {
		Placements []snapshotPlacement `json:"placements"`
	}
	if err := json.Unmarshal(request.Memberships[0].EvidenceJSON, &ev); err != nil {
		t.Fatal(err)
	}
	if len(ev.Placements) != 2 || ev.Placements[0].ItemID != "item-a" || ev.Placements[1].ItemID != "item-b" {
		t.Fatalf("placements = %+v", ev.Placements)
	}
	if request.Memberships[1].SourceNodeUUID != "" {
		t.Fatal("unresolved member should be present without source UUID")
	}
}

func TestSnapshotFailureDoesNotAdvanceState(t *testing.T) {
	db := openTestDBForSyncWithClips(t, []struct {
		timelineID, timelineName, seqID, trackID, itemID, name, mediaPath, inPoint, start, duration string
	}{{"tl1", "Master", "seq1", "track1", "item1", "a", `D:\Videos\a.mov`, "", "", ""}})
	defer func() { _ = db.Close() }()
	client := &fakeSnapshotSubmitter{err: errors.New("server returned HTTP 404")}
	saves := 0
	s := &Syncer{DB: db, AgentID: "agent-a", DatabaseURL: "file:/tmp/resolve.db",
		UseSnapshot: true, SnapshotClient: client,
		Index:                &fakeIndex{entries: map[string]string{"/storage/a.mov": "018f0000-0000-7000-8000-000000000101"}},
		PathRewrites:         []PathRewrite{{From: `D:\Videos\`, To: "/storage/"}},
		OnSuccessfulSnapshot: func(string) error { saves++; return nil },
	}
	if _, err := s.Sync(context.Background()); err == nil || !strings.Contains(err.Error(), "404") {
		t.Fatalf("failed snapshot error = %v", err)
	}
	if saves != 0 {
		t.Fatal("failed server reconciliation advanced runtime scope")
	}
}

func TestSnapshotEmptyDatabaseSubmitsAuthoritativeEmptySnapshot(t *testing.T) {
	db := openTestDBForSyncWithClips(t, nil)
	defer func() { _ = db.Close() }()
	client := &fakeSnapshotSubmitter{}
	saves := 0
	wantScope := ScopeID("file:/tmp/resolve.db")
	s := &Syncer{
		DB: db, AgentID: "agent-a", DatabaseURL: "file:/tmp/resolve.db",
		UseSnapshot: true, SnapshotClient: client,
		LegacyTimelineNodeUUIDs: []string{"legacy-node"},
		LegacyTimelineIDs:       []string{"old-timeline"},
		OnSuccessfulSnapshot: func(scope string) error {
			if scope == wantScope {
				saves++
			}
			return nil
		},
	}
	stats, err := s.Sync(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(client.calls) != 1 {
		t.Fatalf("empty database calls = %d, want 1", len(client.calls))
	}
	if len(client.calls[0].Timelines) != 0 || len(client.calls[0].Memberships) != 0 {
		t.Fatalf("empty database snapshot = %+v", client.calls[0])
	}
	legacyFound := false
	for _, id := range client.calls[0].LegacyTimelineNodeUUIDs {
		legacyFound = legacyFound || id == "legacy-node"
	}
	if len(client.calls[0].LegacyTimelineNodeUUIDs) != 2 || !legacyFound {
		t.Fatalf("empty database migration companions = %+v", client.calls[0].LegacyTimelineNodeUUIDs)
	}
	if stats.ClipsFound != 0 || stats.VirtualNodes != 0 || stats.Emitted != 0 || saves != 1 {
		t.Fatalf("empty database result: stats=%+v saves=%d", stats, saves)
	}
}

func TestSnapshotQueryFailureDoesNotSubmitEmptySnapshot(t *testing.T) {
	db := openTestDBForSyncWithClips(t, nil)
	defer func() { _ = db.Close() }()
	client := &fakeSnapshotSubmitter{}
	saves := 0
	s := &Syncer{
		DB: db, AgentID: "agent-a", DatabaseURL: "file:/tmp/resolve.db",
		Query:       `SELECT missing_column FROM missing_table`,
		UseSnapshot: true, SnapshotClient: client,
		OnSuccessfulSnapshot: func(string) error { saves++; return nil },
	}
	if _, err := s.Sync(context.Background()); err == nil {
		t.Fatal("query failure unexpectedly produced a successful empty snapshot")
	}
	if len(client.calls) != 0 || saves != 0 {
		t.Fatalf("query failure advanced snapshot state: calls=%d saves=%d", len(client.calls), saves)
	}
}

func TestSnapshotStatsOriginalPathNotContainerPath(t *testing.T) {
	dir := t.TempDir()
	original := filepath.Join(dir, "a.mov")
	if err := os.WriteFile(original, []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	db := openTestDBForSyncWithClips(t, []struct {
		timelineID, timelineName, seqID, trackID, itemID, name, mediaPath, inPoint, start, duration string
	}{{"tl1", "Master", "seq1", "track1", "item1", "a", original, "", "", ""}})
	defer func() { _ = db.Close() }()
	client := &fakeSnapshotSubmitter{}
	s := &Syncer{DB: db, AgentID: "agent-a", DatabaseURL: "file:/tmp/resolve.db",
		UseSnapshot: true, SnapshotClient: client,
		PathRewrites: []PathRewrite{{From: dir + string(os.PathSeparator), To: "/server-only/"}},
		Index:        &fakeIndex{entries: map[string]string{"/server-only/a.mov": "018f0000-0000-7000-8000-000000000101"}},
	}
	stats, err := s.Sync(context.Background())
	if err != nil || stats.FileMissing != 0 {
		t.Fatalf("server-only path wrongly reported missing: stats=%+v err=%v", stats, err)
	}
	if err := os.Remove(original); err != nil {
		t.Fatal(err)
	}
	stats, err = s.Sync(context.Background())
	if err != nil || stats.FileMissing != 1 {
		t.Fatalf("missing native path not detected: stats=%+v err=%v", stats, err)
	}
}

func TestSnapshotMergesPathAliasesResolvedToSameNode(t *testing.T) {
	clipRows := []struct {
		timelineID, timelineName, seqID, trackID, itemID, name, mediaPath, inPoint, start, duration string
	}{
		{"tl1", "Master", "seq1", "track1", "item-a", "upper", `D:\Videos\A.mov`, "", "10", "20"},
		{"tl1", "Master", "seq1", "track1", "item-b", "lower", `D:\Videos\a.mov`, "", "30", "20"},
	}
	db := openTestDBForSyncWithClips(t, clipRows)
	defer func() { _ = db.Close() }()
	client := &fakeSnapshotSubmitter{}
	s := &Syncer{
		DB: db, AgentID: "agent-a", DatabaseURL: "file:/tmp/resolve.db", UseSnapshot: true, SnapshotClient: client,
		Index: &fakeIndex{entries: map[string]string{
			"/storage/A.mov": "018f0000-0000-7000-8000-000000000101",
			"/storage/a.mov": "018f0000-0000-7000-8000-000000000101",
		}},
		PathRewrites: []PathRewrite{{From: `D:\Videos\`, To: "/storage/"}},
	}
	if _, err := s.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(client.calls) != 1 || len(client.calls[0].Memberships) != 1 {
		t.Fatalf("alias memberships were not merged: %+v", client.calls)
	}
	member := client.calls[0].Memberships[0]
	var ev snapshotEvidence
	if err := json.Unmarshal(member.EvidenceJSON, &ev); err != nil {
		t.Fatal(err)
	}
	if member.MediaFilePath != `D:\Videos\A.mov` || len(ev.MediaFilePaths) != 2 || len(ev.Placements) != 2 {
		t.Fatalf("merged alias evidence = member=%+v evidence=%+v", member, ev)
	}
}

func TestScopeIDIgnoresCredentialsAndTransportQuery(t *testing.T) {
	a := ScopeID("postgres://alice:secret@db.local/Projects?sslmode=disable")
	b := ScopeID("postgres://bob:new@db.local/Projects?sslmode=require")
	if a != b || len(a) != 64 {
		t.Fatalf("scope identity changed with credentials/transport query: %q %q", a, b)
	}
}

func TestScopeIDIncludesPostgresQueryDatabaseIdentity(t *testing.T) {
	cases := [][2]string{
		{"postgres://db.local/?dbname=ResolveA", "postgres://db.local/?dbname=ResolveB"},
		{"postgres://db.local/?service=resolve-a", "postgres://db.local/?service=resolve-b"},
		{"postgres:///?host=db-a&port=5432", "postgres:///?host=db-b&port=5433"},
		{"postgres://db.local/resolve?search_path=project_a", "postgres://db.local/resolve?search_path=project_b"},
	}
	for _, pair := range cases {
		if ScopeID(pair[0]) == ScopeID(pair[1]) {
			t.Fatalf("distinct PostgreSQL identities collided: %q and %q", pair[0], pair[1])
		}
	}
	a := ScopeID("postgres://db.local/?search_path=project&dbname=resolve")
	b := ScopeID("postgres://db.local/?dbname=resolve&search_path=project")
	if a != b {
		t.Fatal("query parameter ordering changed canonical database identity")
	}
}

func TestLegacyVirtualNodeUUIDUsesPreSnapshotDatabaseIdentity(t *testing.T) {
	const databaseURL = "postgres://alice:secret@db.local/?dbname=ResolveA&sslmode=require" // pragma: allowlist secret
	legacy := legacyVirtualNodeUUID("agent-a", "tl1", databaseURL)
	wantLegacy := VirtualNodeUUID("agent-a", "tl1", "postgres://db.local/")
	if legacy != wantLegacy {
		t.Fatalf("legacy UUID = %q, want pre-snapshot UUID %q", legacy, wantLegacy)
	}
	if legacy == VirtualNodeUUID("agent-a", "tl1", databaseURL) {
		t.Fatal("legacy and current UUID unexpectedly collide for a query-selected database")
	}
}

func TestSnapshotResolvesWorkstationPathFromQueueAfterRepath(t *testing.T) {
	ctx := context.Background()
	store, err := queue.Open(filepath.Join(t.TempDir(), "queue.db"))
	if err != nil {
		t.Fatalf("queue.Open: %v", err)
	}
	defer func() { _ = store.Close() }()

	const scratchPath = `/scratch/shoot-01/clip_a.mov`
	const wantUUID = "018f0000-0000-7000-8000-000000000777"
	if err := store.InsertPending(ctx, queue.NewRecord{
		NodeUUID:             wantUUID,
		Kind:                 queue.KindMedia,
		SourcePath:           `/card/clip_a.mov`,
		LocalPath:            scratchPath,
		ArchivePath:          `/nas/old/clip_a.mov`,
		ArchiveContainerPath: `/storage/old/clip_a.mov`,
	}); err != nil {
		t.Fatalf("InsertPending: %v", err)
	}
	if err := store.MarkNodeCreatedSubmitted(ctx, wantUUID, "evt-1", time.Now()); err != nil {
		t.Fatalf("MarkNodeCreatedSubmitted: %v", err)
	}
	if err := store.MarkArchiveCopyDone(ctx, wantUUID); err != nil {
		t.Fatalf("MarkArchiveCopyDone: %v", err)
	}

	db := openTestDBForSyncWithClips(t, []struct {
		timelineID, timelineName, seqID, trackID, itemID, name, mediaPath, inPoint, start, duration string
	}{
		{"tl1", "Master", "seq1", "track1", "item-1", "clip A", scratchPath, "0", "0", "10"},
	})
	defer func() { _ = db.Close() }()

	client := &fakeSnapshotSubmitter{response: branchdam.ResolveSnapshotResponse{Created: 1}}
	// Rewritten path points at /storage/repathed/..., which is not in any
	// index; the workstation scratchPath must resolve from queue.db and
	// must not be counted as NoRewrite.
	s := &Syncer{
		DB:             db,
		AgentID:        "agent-a",
		DatabaseURL:    "file:/tmp/resolve.db?mode=ro",
		UseSnapshot:    true,
		SnapshotClient: client,
		Index:          nodeindex.Chain{nodeindex.NewQueueResolver(ctx, store)},
		PathRewrites:   []PathRewrite{{From: "/other/", To: "/storage/repathed/"}},
	}
	stats, err := s.Sync(ctx)
	if err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if stats.NoRewrite != 0 || stats.Unresolved != 0 || stats.Emitted != 1 {
		t.Fatalf("stats = %+v, want NoRewrite=0 Unresolved=0 Emitted=1", stats)
	}
	if len(client.calls) != 1 || len(client.calls[0].Memberships) != 1 {
		t.Fatalf("calls = %+v", client.calls)
	}
	if got := client.calls[0].Memberships[0].SourceNodeUUID; got != wantUUID {
		t.Fatalf("SourceNodeUUID = %q, want %q", got, wantUUID)
	}
}

func TestSnapshotFallsBackToRewrittenIndexForFileIndex(t *testing.T) {
	ctx := context.Background()
	db := openTestDBForSyncWithClips(t, []struct {
		timelineID, timelineName, seqID, trackID, itemID, name, mediaPath, inPoint, start, duration string
	}{
		{"tl1", "Master", "seq1", "track1", "item-1", "clip A", `D:\Videos\legacy.mov`, "0", "0", "10"},
	})
	defer func() { _ = db.Close() }()

	idxPath := filepath.Join(t.TempDir(), "node-index.json")
	if err := os.WriteFile(idxPath, []byte(`{"/storage/legacy.mov": "018f0000-0000-7000-8000-000000000888"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	fileIdx, err := nodeindex.Load(idxPath)
	if err != nil {
		t.Fatal(err)
	}

	client := &fakeSnapshotSubmitter{response: branchdam.ResolveSnapshotResponse{Created: 1}}
	s := &Syncer{
		DB:             db,
		AgentID:        "agent-a",
		DatabaseURL:    "file:/tmp/resolve.db?mode=ro",
		UseSnapshot:    true,
		SnapshotClient: client,
		Index:          nodeindex.Chain{fileIdx},
		RewrittenIndex: fileIdx,
		PathRewrites:   []PathRewrite{{From: `D:\Videos\`, To: "/storage/"}},
	}
	stats, err := s.Sync(ctx)
	if err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if stats.Unresolved != 0 || stats.Emitted != 1 {
		t.Fatalf("stats = %+v, want Unresolved=0 Emitted=1", stats)
	}
	if got := client.calls[0].Memberships[0].SourceNodeUUID; got != "018f0000-0000-7000-8000-000000000888" {
		t.Fatalf("SourceNodeUUID = %q, want legacy UUID", got)
	}
}

type panicResolver struct{}

func (panicResolver) Resolve(path string) (string, bool, error) {
	return "", false, fmt.Errorf("unexpected ContentIndex call for %q", path)
}

func TestSnapshotConsultsRewrittenIndexBeforeContentIndex(t *testing.T) {
	ctx := context.Background()
	db := openTestDBForSyncWithClips(t, []struct {
		timelineID, timelineName, seqID, trackID, itemID, name, mediaPath, inPoint, start, duration string
	}{
		{"tl1", "Master", "seq1", "track1", "item-1", "clip A", `D:\Videos\legacy.mov`, "0", "0", "10"},
	})
	defer func() { _ = db.Close() }()

	idxPath := filepath.Join(t.TempDir(), "node-index.json")
	if err := os.WriteFile(idxPath, []byte(`{"/storage/legacy.mov": "018f0000-0000-7000-8000-000000000888"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	fileIdx, err := nodeindex.Load(idxPath)
	if err != nil {
		t.Fatal(err)
	}

	client := &fakeSnapshotSubmitter{response: branchdam.ResolveSnapshotResponse{Created: 1}}
	s := &Syncer{
		DB:             db,
		AgentID:        "agent-a",
		DatabaseURL:    "file:/tmp/resolve.db?mode=ro",
		UseSnapshot:    true,
		SnapshotClient: client,
		Index:          nodeindex.Chain{fileIdx},
		RewrittenIndex: fileIdx,
		ContentIndex:   panicResolver{},
		PathRewrites:   []PathRewrite{{From: `D:\Videos\`, To: "/storage/"}},
	}
	stats, err := s.Sync(ctx)
	if err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if stats.Unresolved != 0 || stats.Emitted != 1 {
		t.Fatalf("stats = %+v, want Unresolved=0 Emitted=1", stats)
	}
	if got := client.calls[0].Memberships[0].SourceNodeUUID; got != "018f0000-0000-7000-8000-000000000888" {
		t.Fatalf("SourceNodeUUID = %q, want legacy UUID", got)
	}
}

type recordingResolver struct {
	queried []string
	uuidBy  map[string]string
}

func (r *recordingResolver) Resolve(path string) (string, bool, error) {
	r.queried = append(r.queried, path)
	u, ok := r.uuidBy[path]
	return u, ok, nil
}

func TestSnapshotResolvesContentIndexWithWorkstationPath(t *testing.T) {
	ctx := context.Background()
	const clipPath = `D:\Videos\new_export.mov`
	const wantUUID = "018f0000-0000-7000-8000-000000000999"
	db := openTestDBForSyncWithClips(t, []struct {
		timelineID, timelineName, seqID, trackID, itemID, name, mediaPath, inPoint, start, duration string
	}{
		{"tl1", "Master", "seq1", "track1", "item-1", "clip A", clipPath, "0", "0", "10"},
	})
	defer func() { _ = db.Close() }()

	emptyIdx := &recordingResolver{}
	contentIdx := &recordingResolver{
		uuidBy: map[string]string{clipPath: wantUUID},
	}

	client := &fakeSnapshotSubmitter{response: branchdam.ResolveSnapshotResponse{Created: 1}}
	s := &Syncer{
		DB:             db,
		AgentID:        "agent-a",
		DatabaseURL:    "file:/tmp/resolve.db?mode=ro",
		UseSnapshot:    true,
		SnapshotClient: client,
		Index:          nodeindex.Chain{emptyIdx},
		RewrittenIndex: emptyIdx,
		ContentIndex:   contentIdx,
		PathRewrites:   []PathRewrite{{From: `D:\Videos\`, To: "/storage/"}},
	}
	stats, err := s.Sync(ctx)
	if err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if stats.Unresolved != 0 || stats.Emitted != 1 {
		t.Fatalf("stats = %+v, want Unresolved=0 Emitted=1", stats)
	}
	if got := client.calls[0].Memberships[0].SourceNodeUUID; got != wantUUID {
		t.Fatalf("SourceNodeUUID = %q, want %q", got, wantUUID)
	}
	if len(contentIdx.queried) != 1 || contentIdx.queried[0] != clipPath {
		t.Fatalf("ContentIndex queried = %v, want [%q] (workstation path, not rewritten)", contentIdx.queried, clipPath)
	}
}
