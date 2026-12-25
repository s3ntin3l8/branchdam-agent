package resolve

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
	"github.com/s3ntin3l8/branchdam-agent/internal/nodeindex"
)

type knowsEverything struct{}

func (knowsEverything) CheckContent(context.Context, branchdam.ContentCheckQuery) (branchdam.ContentCheckResult, error) {
	return branchdam.ContentCheckResult{Found: true, NodeUUID: "018f0000-0000-7000-8000-000000000101"}, nil
}

func TestSnapshotContinuesPastAnUnreadableClip(t *testing.T) {
	dir := t.TempDir()
	locked := filepath.Join(dir, "a.mov")
	good := filepath.Join(dir, "b.mov")
	for _, p := range []string{locked, good} {
		if err := os.WriteFile(p, []byte(p), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	if f, err := os.Open(locked); err == nil {
		_ = f.Close()
		t.Skip("cannot make a file unreadable here")
	}
	db := openTestDBForSyncWithClips(t, []struct {
		timelineID, timelineName, seqID, trackID, itemID, name, mediaPath, inPoint, start, duration string
	}{
		{"tl1", "Master", "seq1", "track1", "item-1", "a", locked, "0", "0", "10"},
		{"tl1", "Master", "seq1", "track1", "item-2", "b", good, "0", "10", "10"},
	})
	defer func() { _ = db.Close() }()

	client := &fakeSnapshotSubmitter{}
	s := &Syncer{
		DB: db, AgentID: "agent-a", DatabaseURL: "file:/tmp/resolve.db",
		UseSnapshot: true, SnapshotClient: client,
		ContentIndex: nodeindex.NewContentHashResolver(context.Background(), knowsEverything{}),
	}
	stats, err := s.Sync(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(client.calls) != 1 || stats.NoRewrite != 1 {
		t.Fatalf("calls = %d, stats = %+v; want one snapshot with 1 unresolved", len(client.calls), stats)
	}
	got := map[string]bool{}
	for _, m := range client.calls[0].Memberships {
		got[m.MediaFilePath] = m.SourceNodeUUID != ""
	}
	if len(got) != 2 || got[locked] || !got[good] {
		t.Fatalf("resolved memberships = %v, want only %q resolved", got, good)
	}
}
