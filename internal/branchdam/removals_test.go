package branchdam

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
)

func TestClientListAndAckRemovals(t *testing.T) {
	var gotAck RemovalAck
	var listQuery, ackMethod string
	_, c := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/agent/removals":
			listQuery = r.Method + " " + r.URL.RawQuery
			_, _ = w.Write([]byte(`{"removals":[{"id":"r1","nodeUuid":"n1","fileName":"a.jpg","trashedAt":"2026-12-18T10:00:00Z"}]}`))
		case "/api/v1/agent/removals/ack":
			ackMethod = r.Method
			_ = json.NewDecoder(r.Body).Decode(&gotAck)
			_, _ = w.Write([]byte(`{}`))
		default:
			http.NotFound(w, r)
		}
	})
	got, err := c.ListRemovals(context.Background(), 50)
	if err != nil || len(got) != 1 || got[0].ID != "r1" || got[0].NodeUUID != "n1" || got[0].FileName != "a.jpg" {
		t.Fatalf("ListRemovals = %+v, %v", got, err)
	}
	if listQuery != "GET limit=50" {
		t.Errorf("list request = %q", listQuery)
	}
	if err := c.AckRemovals(context.Background(), []RemovalResult{{ID: "r1", Result: RemovalRemoved}}); err != nil {
		t.Fatal(err)
	}
	if ackMethod != http.MethodPost || len(gotAck.Results) != 1 || gotAck.Results[0] != (RemovalResult{ID: "r1", Result: "removed"}) {
		t.Errorf("ack = %s %+v", ackMethod, gotAck)
	}
}
