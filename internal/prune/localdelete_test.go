package prune

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
	"github.com/s3ntin3l8/branchdam-agent/internal/localdelete"
)

type recordingPoster struct {
	sent []branchdam.NodeDeletedPayload
}

func (r *recordingPoster) PostNodeDeleted(_ context.Context, _ string, p branchdam.NodeDeletedPayload) (*branchdam.EventResponse, error) {
	r.sent = append(r.sent, p)
	return &branchdam.EventResponse{}, nil
}

// A copy prune removes is never reported as a user deletion; one the user
// deletes is.
func TestPrunedCopyIsNotReportedAsDeleted(t *testing.T) {
	cfg, store, root := pruneTestFixture(t)
	pruned := filepath.Join(root, "pruned.jpg")
	user := filepath.Join(root, "user.jpg")
	insertDoneRow(t, store, "uuid-pruned", pruned, "a", 48, "MEDIA")
	insertDoneRow(t, store, "uuid-user", user, "b", 48, "MEDIA")

	stats, _ := runPass(t, cfg, store, map[string]branchdam.NodeStatusEntry{"uuid-pruned": verifiedEntry("uuid-pruned")})
	if stats.Pruned != 1 {
		t.Fatalf("Pruned = %d, want 1", stats.Pruned)
	}
	// An untracked file, so the emptied root does not read as unmounted.
	if err := os.WriteFile(filepath.Join(root, ".keep"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(user); err != nil {
		t.Fatal(err)
	}

	p := &recordingPoster{}
	if _, err := localdelete.Sweep(context.Background(), p, store, "agent", root, branchdam.DeleteDefaultTrash); err != nil {
		t.Fatal(err)
	}
	if len(p.sent) != 1 || p.sent[0].NodeUUID != "uuid-user" {
		t.Fatalf("sent = %+v, want only uuid-user", p.sent)
	}
}
