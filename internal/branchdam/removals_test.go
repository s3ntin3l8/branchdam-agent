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
			_, _ = w.Write([]byte(`{"items":[{"id":42,"nodeUuid":"n1","fileName":"a.jpg","trashedAt":1760000000}],"nextCursor":"NDI"}`))
		case "/api/v1/agent/removals/ack":
			ackMethod = r.Method
			_ = json.NewDecoder(r.Body).Decode(&gotAck)
			_, _ = w.Write([]byte(`{}`))
		default:
			http.NotFound(w, r)
		}
	})
	got, err := c.ListRemovals(context.Background(), "NDE", 50)
	if err != nil || len(got.Items) != 1 || got.Items[0].ID != 42 || got.Items[0].NodeUUID != "n1" || got.Items[0].TrashedAt != 1760000000 || got.NextCursor != "NDI" {
		t.Fatalf("ListRemovals = %+v, %v", got, err)
	}
	if listQuery != "GET cursor=NDE&limit=50" {
		t.Errorf("list request = %q", listQuery)
	}
	if err := c.AckRemovals(context.Background(), []RemovalResult{{ID: 42, Result: RemovalRemoved}}); err != nil {
		t.Fatal(err)
	}
	if ackMethod != http.MethodPost || len(gotAck.Results) != 1 || gotAck.Results[0] != (RemovalResult{ID: 42, Result: "removed"}) {
		t.Errorf("ack = %s %+v", ackMethod, gotAck)
	}
}
