package branchdam

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestPostCatalogSnapshot(t *testing.T) {
	var got CatalogSnapshot
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/agent/catalog-snapshot" {
			t.Errorf("request = %s %s", r.Method, r.URL.Path)
		}
		_ = json.NewDecoder(r.Body).Decode(&got)
		_, _ = w.Write([]byte(`{"applied":1,"skippedUnknownNode":2,"skippedInvalid":3,"removed":4}`))
	}))
	defer srv.Close()
	resp, err := New(srv.URL, "k").PostCatalogSnapshot(context.Background(), CatalogSnapshot{
		Catalog: CatalogRef{App: CatalogAppLuminarNeo, Key: "abc"}, Complete: true,
	})
	if err != nil || *resp != (CatalogSnapshotResponse{Applied: 1, SkippedUnknownNode: 2, SkippedInvalid: 3, Removed: 4}) {
		t.Fatalf("resp = %+v, err = %v", resp, err)
	}
	if !got.Complete || got.Items == nil {
		t.Errorf("sent %+v; items must be an empty array, not null", got)
	}
}

func TestPostCatalogSnapshotErrorCodes(t *testing.T) {
	for status, want := range map[int]error{400: ErrCatalogSnapshotInvalid, 413: ErrCatalogSnapshotTooLarge, 404: ErrCatalogSnapshotUnsupported} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, `{"code":"X"}`, status)
		}))
		_, err := New(srv.URL, "k").PostCatalogSnapshot(context.Background(), CatalogSnapshot{Catalog: CatalogRef{App: "luminar-neo", Key: "k"}})
		srv.Close()
		var he *HTTPError
		if !errors.Is(err, want) || !errors.As(err, &he) || he.StatusCode != status {
			t.Errorf("status %d: err = %v", status, err)
		}
	}
	if _, err := New("http://localhost:1", "k").PostCatalogSnapshot(context.Background(), CatalogSnapshot{}); err == nil {
		t.Error("missing catalog accepted")
	}
	big := CatalogSnapshot{Catalog: CatalogRef{App: "a", Key: "k"}, Items: make([]CatalogSnapshotItem, MaxCatalogSnapshotItems+1)}
	if _, err := New("http://localhost:1", "k").PostCatalogSnapshot(context.Background(), big); !errors.Is(err, ErrCatalogSnapshotTooLarge) {
		t.Errorf("oversize err = %v", err)
	}
}
