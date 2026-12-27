package resolve

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
)

func TestSyncLogsServerMatchCounts(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/agent/handshake", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(branchdam.HandshakeResponse{
			Capabilities: []string{branchdam.CapabilityResolveClipMatching},
		})
	})
	mux.HandleFunc("/api/v1/agent/resolve-snapshot", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(branchdam.ResolveSnapshotResponse{
			MatchedByFastHash: 2, MatchedByPath: 3, MatchedByName: 4, Unresolved: 5,
		})
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	client := branchdam.New(server.URL, "test-key")
	if _, err := client.Handshake(context.Background(), branchdam.HandshakeRequest{AgentID: "agent-a"}); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	s := &Syncer{
		DB: matchFixture(t, writeClips(t, "a.mov")...), AgentID: "agent-a", DatabaseURL: "file:/tmp/resolve.db",
		SnapshotClient: client, Logger: slog.New(slog.NewJSONHandler(&logs, nil)),
	}
	if _, err := s.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}

	want := map[string]float64{"matchedByFastHash": 2, "matchedByPath": 3, "matchedByName": 4, "unresolved": 5}
	dec := json.NewDecoder(&logs)
	for dec.More() {
		var record map[string]any
		if err := dec.Decode(&record); err != nil {
			t.Fatal(err)
		}
		if record["msg"] != "resolve-sync: snapshot matched by the server" {
			continue
		}
		for key, value := range want {
			if record[key] != value {
				t.Errorf("%s = %v, want %v", key, record[key], value)
			}
		}
		return
	}
	t.Fatal("match record not logged")
}
