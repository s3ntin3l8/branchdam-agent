package tray

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
)

func TestStatusReportsUpdateRequired(t *testing.T) {
	cases := []struct {
		name, version, minimum, want string
	}{
		{"below the minimum", "1.0.0", "2.0.0", "Update required: server needs v2.0.0"},
		{"at the minimum", "2.0.0", "2.0.0", ""},
		{"above the minimum", "v2.1.0", "2.0.0", ""},
		{"no minimum", "1.0.0", "", ""},
		{"dev build", "dev", "2.0.0", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_ = json.NewEncoder(w).Encode(branchdam.HandshakeResponse{OK: true, MinClientVersion: tc.minimum})
			}))
			defer srv.Close()
			client := branchdam.New(srv.URL, "key")
			r := NewRunner(nil, nil, "")
			r.SetVersionCheck(tc.version, client.MinClientVersion)
			if got := r.Status(UpdateStatus{}).UpdateRequired; got != "" {
				t.Fatalf("before a handshake: %q", got)
			}
			if _, err := client.Handshake(context.Background(), branchdam.HandshakeRequest{AgentID: "a"}); err != nil {
				t.Fatal(err)
			}

			s := NewStatusServer("127.0.0.1:0", func() Status { return r.Status(UpdateStatus{}) }, nil, tc.version)
			rec := httptest.NewRecorder()
			s.handleStatusJSON(rec, httptest.NewRequest(http.MethodGet, "/api/status", nil))
			body, err := io.ReadAll(rec.Body)
			if err != nil {
				t.Fatal(err)
			}
			var wire struct {
				Status struct {
					UpdateRequired string `json:"updateRequired"`
				}
			}
			if err := json.Unmarshal(body, &wire); err != nil {
				t.Fatalf("decode %s: %v", body, err)
			}
			if wire.Status.UpdateRequired != tc.want {
				t.Errorf("updateRequired = %q, want %q", wire.Status.UpdateRequired, tc.want)
			}

			got := r.Status(UpdateStatus{})
			if line := TrayTooltip(got); strings.Contains(line, "Update required") != (tc.want != "") {
				t.Errorf("tooltip = %q", line)
			}
		})
	}
}
