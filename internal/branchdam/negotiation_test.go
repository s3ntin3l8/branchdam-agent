package branchdam

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

// The handshake's capabilities gate the requests the client otherwise probes
// with; an empty or missing list asks the server, as before.
func TestCapabilitiesGateProbedRequests(t *testing.T) {
	cases := []struct {
		name      string
		handshake string
		wantAsked bool
	}{
		{"no capabilities field", `{"ok":true}`, true},
		{"empty list", `{"ok":true,"capabilities":[]}`, true},
		{"listed", `{"ok":true,"capabilities":["tusUpload","catalogSnapshot"]}`, true},
		{"not listed", `{"ok":true,"capabilities":["upload","rebase"]}`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var tus, catalog atomic.Int64
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				switch r.URL.Path {
				case handshakePath:
					_, _ = io.WriteString(w, tc.handshake)
				case tusPath:
					tus.Add(1)
					w.WriteHeader(http.StatusNotFound)
				default:
					catalog.Add(1)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer srv.Close()
			c := New(srv.URL, "key")
			if _, err := c.Handshake(context.Background(), HandshakeRequest{AgentID: "a"}); err != nil {
				t.Fatal(err)
			}

			// Either way the caller sees the same "unsupported" error.
			if _, err := c.TusCreate(context.Background(), 1, UploadOptions{Filename: "a.jpg"}); !errors.Is(err, ErrTusUnsupported) {
				t.Errorf("TusCreate error = %v", err)
			}
			snap := CatalogSnapshot{Catalog: CatalogRef{App: CatalogAppLuminarNeo, Key: "k"}}
			if _, err := c.PostCatalogSnapshot(context.Background(), snap); !errors.Is(err, ErrCatalogSnapshotUnsupported) {
				t.Errorf("PostCatalogSnapshot error = %v", err)
			}
			want := int64(0)
			if tc.wantAsked {
				want = 1
			}
			if tus.Load() != want || catalog.Load() != want {
				t.Errorf("requests: tus %d, catalog %d, want %d each", tus.Load(), catalog.Load(), want)
			}
		})
	}
}
