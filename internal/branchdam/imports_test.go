package branchdam

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestReportImport(t *testing.T) {
	var (
		gotMethod string
		gotPath   string
		gotAPIKey string
		gotBody   map[string]any
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		gotAPIKey = r.Header.Get("X-API-Key")
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			t.Fatalf("decode body: %v", err)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	client := New(srv.URL, "test-api-key-0123456789abcdef")
	startedAt := time.Date(2026, 12, 9, 23, 11, 27, 0, time.FixedZone("CET", 3600))
	snap := ImportSnapshot{
		Source:            "/Users/me/Videos/card-01",
		State:             ImportStateRunning,
		StartedAt:         startedAt,
		FilesDone:         6,
		FilesTotal:        68,
		FilesFailed:       1,
		FilesQueued:       2,
		BytesDone:         1300000000,
		BytesTotal:        5600000000,
		CurrentFile:       "DJI_20260808074156_0259_D.MP4",
		CurrentPhase:      "uploading",
		CurrentBytesDone:  138000000,
		CurrentBytesTotal: 193000000,
	}

	if err := client.ReportImport(context.Background(), "run_01-ABC", snap); err != nil {
		t.Fatalf("ReportImport: %v", err)
	}

	if gotMethod != http.MethodPut {
		t.Errorf("method = %q, want PUT", gotMethod)
	}
	if gotPath != "/api/v1/agent/imports/run_01-ABC" {
		t.Errorf("path = %q, want /api/v1/agent/imports/run_01-ABC", gotPath)
	}
	if gotAPIKey != "test-api-key-0123456789abcdef" { // pragma: allowlist secret -- test fixture
		t.Errorf("X-API-Key = %q", gotAPIKey)
	}

	wantKeys := []string{
		"source", "state", "startedAt",
		"filesDone", "filesTotal", "filesFailed", "filesQueued",
		"bytesDone", "bytesTotal",
		"currentFile", "currentPhase", "currentBytesDone", "currentBytesTotal",
	}
	if len(gotBody) != len(wantKeys) {
		t.Errorf("body key count = %d, want %d: %v", len(gotBody), len(wantKeys), gotBody)
	}
	for _, k := range wantKeys {
		if _, ok := gotBody[k]; !ok {
			t.Errorf("missing JSON key %q", k)
		}
	}
	if gotBody["source"] != "/Users/me/Videos/card-01" {
		t.Errorf("source = %v", gotBody["source"])
	}
	if gotBody["state"] != "running" {
		t.Errorf("state = %v", gotBody["state"])
	}
	if gotBody["startedAt"] != "2026-12-09T22:11:27Z" {
		t.Errorf("startedAt = %v, want 2026-12-09T22:11:27Z", gotBody["startedAt"])
	}
	if gotBody["currentFile"] != "DJI_20260808074156_0259_D.MP4" {
		t.Errorf("currentFile = %v", gotBody["currentFile"])
	}
	if gotBody["currentPhase"] != "uploading" {
		t.Errorf("currentPhase = %v", gotBody["currentPhase"])
	}
}

func TestReportImportTruncatesAndValidates(t *testing.T) {
	var got ImportSnapshot
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Fatalf("decode body: %v", err)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	client := New(srv.URL, "test-api-key-0123456789abcdef")

	for _, badID := range []string{"", "has space", "has/slash", strings.Repeat("a", 65)} {
		if err := client.ReportImport(context.Background(), badID, ImportSnapshot{State: ImportStateRunning}); err == nil {
			t.Errorf("ReportImport(%q) = nil, want error", badID)
		}
	}

	longSource := strings.Repeat("ä", 1200)
	longFile := strings.Repeat("b", 1500)
	longPhase := strings.Repeat("c", 50)
	err := client.ReportImport(context.Background(), "valid-id_1", ImportSnapshot{
		Source:       longSource,
		CurrentFile:  longFile,
		CurrentPhase: longPhase,
		State:        ImportStateRunning,
	})
	if err != nil {
		t.Fatalf("ReportImport: %v", err)
	}
	if utf8.RuneCountInString(got.Source) != 1024 {
		t.Errorf("Source rune len = %d, want 1024", utf8.RuneCountInString(got.Source))
	}
	if utf8.RuneCountInString(got.CurrentFile) != 1024 {
		t.Errorf("CurrentFile rune len = %d, want 1024", utf8.RuneCountInString(got.CurrentFile))
	}
	if utf8.RuneCountInString(got.CurrentPhase) != 32 {
		t.Errorf("CurrentPhase rune len = %d, want 32", utf8.RuneCountInString(got.CurrentPhase))
	}
}

func TestReportImportReturnsHTTPError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	client := New(srv.URL, "test-api-key-0123456789abcdef")
	err := client.ReportImport(context.Background(), "run-1", ImportSnapshot{State: ImportStateRunning})
	var httpErr *HTTPError
	if !errors.As(err, &httpErr) || httpErr.StatusCode != http.StatusNotFound {
		t.Fatalf("err = %v, want *HTTPError 404", err)
	}
}
