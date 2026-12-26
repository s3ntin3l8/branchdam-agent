package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
	"github.com/s3ntin3l8/branchdam-agent/internal/hashing"
	"github.com/s3ntin3l8/branchdam-agent/internal/release"
)

type releaseServer struct{ hash string }

func (s releaseServer) CheckContent(context.Context, branchdam.ContentCheckQuery) (branchdam.ContentCheckResult, error) {
	return branchdam.ContentCheckResult{Found: true, NodeUUID: "n", LifecycleState: "ACTIVE"}, nil
}

func (s releaseServer) NodeStatus(context.Context, branchdam.NodeStatusRequest) (*branchdam.NodeStatusResponse, error) {
	return &branchdam.NodeStatusResponse{Statuses: []branchdam.NodeStatusEntry{{
		NodeUUID: "n", Found: true, Verified: true, Tier: "TIER3_MASTER_ARCHIVE", LifecycleState: "ACTIVE", FullHash: s.hash,
	}}}, nil
}

func TestRunReleaseAsksAndHonoursDryRun(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "a.jpg")
	if err := os.WriteFile(path, []byte("aaaa"), 0o600); err != nil {
		t.Fatal(err)
	}
	hash, err := hashing.FullHash(strings.NewReader("aaaa"))
	if err != nil {
		t.Fatal(err)
	}
	opts := release.Options{EditRoot: root, Server: releaseServer{hash},
		CanTrash: func(string) bool { return false }}
	run := func(answer string, dryRun, yes bool) string {
		var out bytes.Buffer
		if code := runRelease(context.Background(), strings.NewReader(answer), &out, opts, []string{root}, dryRun, yes); code != 0 {
			t.Fatalf("exit %d: %s", code, out.String())
		}
		return out.String()
	}
	for _, out := range []string{run("", true, true), run("n\n", false, false), run("", false, false)} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("removed: %s", out)
		}
	}
	out := run("y\n", false, false)
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("still there: %s", out)
	}
	if !strings.Contains(out, "Deleting them is final") || !strings.Contains(out, "released 1 files") {
		t.Errorf("output: %s", out)
	}
}
