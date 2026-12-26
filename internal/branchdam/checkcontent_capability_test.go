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

func TestCheckContentSkippedWhenCapabilityNotListed(t *testing.T) {
	var checks atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/agent/check-content" {
			checks.Add(1)
		}
		_, _ = io.WriteString(w, `{"ok":true,"capabilities":["tusUpload"]}`)
	}))
	defer srv.Close()
	ctx := context.Background()
	c := New(srv.URL, "key")
	q := ContentCheckQuery{FullHash: "abc"}

	// Before a handshake the server is asked.
	if _, err := c.CheckContent(ctx, q); err != nil || checks.Load() != 1 {
		t.Fatalf("before handshake: err = %v, checks = %d", err, checks.Load())
	}
	if _, err := c.Handshake(ctx, HandshakeRequest{AgentID: "a"}); err != nil {
		t.Fatal(err)
	}
	_, err := c.CheckContent(ctx, q)
	var he *HTTPError
	if !errors.Is(err, ErrCheckContentUnsupported) || !errors.As(err, &he) || he.StatusCode != http.StatusNotFound {
		t.Errorf("err = %v", err)
	}
	if checks.Load() != 1 {
		t.Errorf("checks = %d, want 1", checks.Load())
	}
}
