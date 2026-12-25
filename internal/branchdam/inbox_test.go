package branchdam

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
)

func TestUploadInboxHashMismatch(t *testing.T) {
	for status, wantErr := range map[string]bool{"RECEIVED": true, "DEDUPLICATED": false} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"status":"` + status + `","state":"WAITING","blake3Hash":"bbbb"}`))
		}))
		_, err := New(srv.URL, "0123456789012345678901234567890123456789").UploadInbox(
			context.Background(), bytes.NewReader([]byte("x")),
			InboxUploadOptions{Filename: "a.jpg", MtimeUnix: 1, Blake3Hash: "aaaa", SizeBytes: 1})
		if errors.Is(err, ErrUploadHashMismatch) != wantErr {
			t.Errorf("%s: err = %v, want mismatch=%v", status, err, wantErr)
		}
		srv.Close()
	}
}

// TestUploadInboxRequiresStateAndHash: a 2xx JSON body that is not an inbox
// answer (a proxy's, say) is an error, so the file is sent again.
func TestUploadInboxRequiresStateAndHash(t *testing.T) {
	for _, body := range []string{`{}`, `{"status":"RECEIVED","state":"WAITING"}`} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(body))
		}))
		_, err := New(srv.URL, "0123456789012345678901234567890123456789").UploadInbox(
			context.Background(), bytes.NewReader([]byte("x")),
			InboxUploadOptions{Filename: "a.jpg", MtimeUnix: 1, Blake3Hash: "aaaa", SizeBytes: 1})
		if err == nil {
			t.Errorf("%s: accepted", body)
		}
		srv.Close()
	}
}

// TestContractInboxUploadHeaders: UploadInbox sends exactly the server
// fixture's headers.
func TestContractInboxUploadHeaders(t *testing.T) {
	var want map[string]string
	if err := json.Unmarshal(readContractFixture(t, "inbox_upload_request_headers"), &want); err != nil {
		t.Fatal(err)
	}
	var got http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write(readContractFixture(t, "inbox_upload_response"))
	}))
	defer srv.Close()

	mtime, err := strconv.ParseInt(want["X-File-Mtime"], 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	c := New(srv.URL, "0123456789012345678901234567890123456789")
	resp, err := c.UploadInbox(context.Background(), bytes.NewReader([]byte("x")), InboxUploadOptions{
		Filename: want["X-Filename"], MtimeUnix: mtime, Blake3Hash: want["X-Blake3-Hash"], SizeBytes: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if resp.ItemID != 12 || resp.State != InboxStateWaiting {
		t.Fatalf("response = %+v", resp)
	}
	for name, v := range want {
		if got.Get(name) != v {
			t.Errorf("header %s = %q, want %q", name, got.Get(name), v)
		}
	}
}
