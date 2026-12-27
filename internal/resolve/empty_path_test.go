package resolve

import (
	"context"
	"strings"
	"testing"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
)

func TestSyncSkipsEmptyMediaPath(t *testing.T) {
	db, err := Open(context.Background(), "file::memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.db.ExecContext(context.Background(), resolveSchema); err != nil {
		t.Fatalf("create schema: %v", err)
	}
	insertClip(t, db, "t1", "Master", "seq1", "tr1", "i1", "Title", "", "", "0", "10")
	insertClip(t, db, "t2", "Second", "seq2", "tr2", "i2", "clip.mov", `D:\Videos\clip.mov`, "", "0", "10")

	client := &fakeSnapshotSubmitter{response: branchdam.ResolveSnapshotResponse{}}
	s := &Syncer{
		DB: db, AgentID: "agent-a", DatabaseURL: "file::memory:",
		SnapshotClient: client, Index: &fakeIndex{},
	}
	stats, err := s.Sync(context.Background())
	if err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if stats.ClipsFound != 1 {
		t.Errorf("ClipsFound = %d, want 1", stats.ClipsFound)
	}
	if len(client.calls) != 1 {
		t.Fatalf("snapshot posts = %d, want 1", len(client.calls))
	}
	members := client.calls[0].Memberships
	if len(members) != 1 || members[0].MediaFilePath != `D:\Videos\clip.mov` {
		t.Errorf("memberships = %+v, want only the media-bearing clip", members)
	}
}

func TestSyncFailsWhenEveryMediaPathIsEmpty(t *testing.T) {
	db, err := Open(context.Background(), "file::memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.db.ExecContext(context.Background(), resolveSchema); err != nil {
		t.Fatalf("create schema: %v", err)
	}
	insertClip(t, db, "t1", "Master", "seq1", "tr1", "i1", "Title", "", "", "0", "10")

	client := &fakeSnapshotSubmitter{}
	s := &Syncer{
		DB: db, AgentID: "agent-a", DatabaseURL: "file::memory:",
		SnapshotClient: client, Index: &fakeIndex{},
	}
	_, err = s.Sync(context.Background())
	if err == nil || !strings.Contains(err.Error(), "schema mismatch") {
		t.Fatalf("Sync error = %v, want schema mismatch", err)
	}
	if len(client.calls) != 0 {
		t.Errorf("snapshot posts = %d, want 0", len(client.calls))
	}
}

// A custom Query skips CheckSchema, so AllowNoMediaPaths must not apply to it.
func TestSyncAllowNoMediaPaths(t *testing.T) {
	for _, tc := range []struct {
		name    string
		query   string
		wantErr bool
	}{
		{name: "default query posts an empty snapshot"},
		{name: "custom query still fails", query: DefaultTimelineQuery, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, err := Open(context.Background(), "file::memory:")
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			defer func() { _ = db.Close() }()
			if _, err := db.db.ExecContext(context.Background(), resolveSchema); err != nil {
				t.Fatalf("create schema: %v", err)
			}
			insertClip(t, db, "t1", "Master", "seq1", "tr1", "i1", "Title", "", "", "0", "10")

			client := &fakeSnapshotSubmitter{}
			s := &Syncer{
				DB: db, AgentID: "agent-a", DatabaseURL: "file::memory:",
				SnapshotClient: client, Index: &fakeIndex{},
				AllowNoMediaPaths: true, Query: tc.query,
			}
			_, err = s.Sync(context.Background())
			if tc.wantErr {
				if err == nil || !strings.Contains(err.Error(), "schema mismatch") {
					t.Fatalf("Sync error = %v, want schema mismatch", err)
				}
				if len(client.calls) != 0 {
					t.Errorf("snapshot posts = %d, want 0", len(client.calls))
				}
				return
			}
			if err != nil {
				t.Fatalf("Sync: %v", err)
			}
			if len(client.calls) != 1 {
				t.Fatalf("snapshot posts = %d, want 1", len(client.calls))
			}
			if members := client.calls[0].Memberships; len(members) != 0 {
				t.Errorf("memberships = %+v, want none", members)
			}
		})
	}
}
