package tray

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
)

func TestHandleActionIngest(t *testing.T) {
	cardPath := filepath.Join(t.TempDir(), "Card..2024")
	if err := os.Mkdir(cardPath, 0o755); err != nil {
		t.Fatal(err)
	}
	actions := &spyActions{ingestSummary: IngestSummary{CardPath: cardPath, Submitted: 3, Queued: 2, QueuedRedirected: 1, Deferred: 4, DeferredRedirected: 4}}
	s := &StatusServer{Addr: "127.0.0.1:38080", Token: "tok", Actions: actions}
	mux := http.NewServeMux()
	s.registerAPIRoutes(mux)

	body, _ := json.Marshal(ingestActionRequest{CardPath: cardPath + string(filepath.Separator)})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, newAuthedRequest(http.MethodPost, "/api/actions/ingest", body))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if actions.lastCardPath != cardPath {
		t.Errorf("TriggerIngest called with %q, want %q", actions.lastCardPath, cardPath)
	}
	var got ingestActionResult
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Submitted != 3 {
		t.Errorf("Submitted = %d, want 3", got.Submitted)
	}
	if got.Queued != 2 {
		t.Errorf("Queued = %d, want 2", got.Queued)
	}
	if got.QueuedRedirected != 1 || got.DeferredRedirected != 4 {
		t.Errorf("QueuedRedirected, DeferredRedirected = %d, %d, want 1, 4", got.QueuedRedirected, got.DeferredRedirected)
	}
}

func TestHandleActionIngestRejectsInvalidCardPath(t *testing.T) {
	tests := map[string]string{
		"empty":          "",
		"relative":       "card",
		"parent segment": t.TempDir() + string(filepath.Separator) + "..",
	}
	for name, cardPath := range tests {
		t.Run(name, func(t *testing.T) {
			actions := &spyActions{}
			s := &StatusServer{Addr: "127.0.0.1:38080", Token: "tok", Actions: actions}
			mux := http.NewServeMux()
			s.registerAPIRoutes(mux)

			body, _ := json.Marshal(ingestActionRequest{CardPath: cardPath})
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, newAuthedRequest(http.MethodPost, "/api/actions/ingest", body))

			if rec.Code != http.StatusBadRequest {
				t.Errorf("status = %d, want %d", rec.Code, http.StatusBadRequest)
			}
			if actions.lastCardPath != "" {
				t.Errorf("TriggerIngest called with %q", actions.lastCardPath)
			}
		})
	}
}

func TestHandleActionIngestRejectsWatchDirAndNonDirectory(t *testing.T) {
	watchDir := t.TempDir()
	file := filepath.Join(t.TempDir(), "clip.mov")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	tests := map[string]string{
		"watch dir parent": watchDir,
		"regular file":     file,
		"missing":          filepath.Join(t.TempDir(), "gone"),
	}
	for name, cardPath := range tests {
		t.Run(name, func(t *testing.T) {
			actions := &spyActions{watchDirs: []string{watchDir}}
			s := &StatusServer{Addr: "127.0.0.1:38080", Token: "tok", Actions: actions}
			mux := http.NewServeMux()
			s.registerAPIRoutes(mux)

			body, _ := json.Marshal(ingestActionRequest{CardPath: cardPath})
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, newAuthedRequest(http.MethodPost, "/api/actions/ingest", body))

			if rec.Code != http.StatusBadRequest {
				t.Errorf("status = %d, want %d, body = %s", rec.Code, http.StatusBadRequest, rec.Body.String())
			}
			if actions.lastCardPath != "" {
				t.Errorf("TriggerIngest called with %q", actions.lastCardPath)
			}
		})
	}
}

func TestAPIRoutesRejectOversizedBody(t *testing.T) {
	s := &StatusServer{Addr: "127.0.0.1:38080", Token: "tok", Actions: &spyActions{}, Settings: &spySettings{}}
	mux := http.NewServeMux()
	s.registerAPIRoutes(mux)
	body := []byte(`{"pad":"` + strings.Repeat("a", maxAPIBodyBytes) + `"}`)

	for _, path := range []string{
		"/api/settings",
		"/api/settings/integration-path",
		"/api/settings/integration-rewrites",
		"/api/settings/resolve-server",
		"/api/settings/path-mappings",
		"/api/settings/archive-mapping",
		"/api/settings/tier0-location",
		"/api/actions/ingest",
		"/api/actions/sync",
		"/api/actions/pause",
		"/api/actions/pair",
		"/api/actions/ingest-start",
		"/api/actions/queue-retry",
		"/api/actions/deleted-copies-answer",
		"/api/actions/release-plan",
		"/api/actions/release-apply",
	} {
		t.Run(path, func(t *testing.T) {
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, newAuthedRequest(http.MethodPost, path, body))
			if rec.Code != http.StatusBadRequest {
				t.Errorf("status = %d, want %d", rec.Code, http.StatusBadRequest)
			}
		})
	}
}

// A body far larger than a real settings or release request still decodes.
func TestAPIRoutesAcceptLargeLegitimateBody(t *testing.T) {
	s := &StatusServer{Addr: "127.0.0.1:38080", Token: "tok", Actions: &spyActions{}}
	mux := http.NewServeMux()
	s.registerAPIRoutes(mux)
	ids := make([]string, 20000)
	for i := range ids {
		ids[i] = fmt.Sprintf("00000000-0000-0000-0000-%012d", i)
	}
	body, _ := json.Marshal(map[string]any{"trash": false, "rowIds": ids})

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, newAuthedRequest(http.MethodPost, "/api/actions/deleted-copies-answer", body))
	if rec.Code != http.StatusOK {
		t.Errorf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
}

func TestAPIRoutesCheckOriginAgainstBoundPort(t *testing.T) {
	tests := []struct {
		name, addr, origin string
		want               int
	}{
		{"ephemeral port", "127.0.0.1:0", "http://127.0.0.1:54321", http.StatusOK},
		{"configured name kept", "localhost:0", "http://localhost:54321", http.StatusOK},
		{"configured port rejected", "127.0.0.1:0", "http://127.0.0.1:0", http.StatusForbidden},
		{"other port rejected", "127.0.0.1:0", "http://127.0.0.1:54322", http.StatusForbidden},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := &StatusServer{Addr: tt.addr, boundAddr: "127.0.0.1:54321", Token: "tok", Actions: &spyActions{}}
			mux := http.NewServeMux()
			s.registerAPIRoutes(mux)

			req := newAuthedRequest(http.MethodPost, "/api/actions/cancel-ingest", nil)
			req.Header.Set("Origin", tt.origin)
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			if rec.Code != tt.want {
				t.Errorf("status = %d, want %d", rec.Code, tt.want)
			}
		})
	}
}

func TestHandleActionDrainReportsErr(t *testing.T) {
	actions := &spyActions{drainSummary: DrainSummary{Err: errors.New("boom")}, drainRan: true}
	s := &StatusServer{Addr: "127.0.0.1:38080", Token: "tok", Actions: actions}
	mux := http.NewServeMux()
	s.registerAPIRoutes(mux)

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, newAuthedRequest(http.MethodPost, "/api/actions/drain", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var got drainActionResult
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if !got.Ran || got.Err != "boom" {
		t.Errorf("got %+v, want Ran=true Err=boom", got)
	}
}

func TestHandleActionPruneNotRun(t *testing.T) {
	s := &StatusServer{Addr: "127.0.0.1:38080", Token: "tok", Actions: &spyActions{pruneRan: false}}
	mux := http.NewServeMux()
	s.registerAPIRoutes(mux)

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, newAuthedRequest(http.MethodPost, "/api/actions/prune", nil))

	var got pruneActionResult
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Ran {
		t.Errorf("Ran = true, want false")
	}
}

func TestHandleActionTestConnectionReportsOK(t *testing.T) {
	actions := &spyActions{probeResult: ProbeResult{OK: true, Version: "1.10.0"}, probeRan: true}
	s := &StatusServer{Addr: "127.0.0.1:38080", Token: "tok", Actions: actions}
	mux := http.NewServeMux()
	s.registerAPIRoutes(mux)

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, newAuthedRequest(http.MethodPost, "/api/actions/test-connection", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var got testConnectionActionResult
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if !got.Ran || !got.OK || got.Version != "1.10.0" {
		t.Errorf("got %+v, want Ran=true OK=true Version=1.10.0", got)
	}
}

func TestHandleActionTestConnectionReportsErr(t *testing.T) {
	actions := &spyActions{probeResult: ProbeResult{Err: errors.New("dial tcp: connection refused")}, probeRan: true}
	s := &StatusServer{Addr: "127.0.0.1:38080", Token: "tok", Actions: actions}
	mux := http.NewServeMux()
	s.registerAPIRoutes(mux)

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, newAuthedRequest(http.MethodPost, "/api/actions/test-connection", nil))

	var got testConnectionActionResult
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if !got.Ran || got.OK || got.Err != "dial tcp: connection refused" {
		t.Errorf("got %+v, want Ran=true OK=false Err set", got)
	}
}

func TestHandleActionTestConnectionNotRun(t *testing.T) {
	s := &StatusServer{Addr: "127.0.0.1:38080", Token: "tok", Actions: &spyActions{probeRan: false}}
	mux := http.NewServeMux()
	s.registerAPIRoutes(mux)

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, newAuthedRequest(http.MethodPost, "/api/actions/test-connection", nil))

	var got testConnectionActionResult
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Ran {
		t.Errorf("Ran = true, want false")
	}
}

func TestHandleActionTestConnectionRequiresActions(t *testing.T) {
	s := &StatusServer{Addr: "127.0.0.1:38080", Token: "tok"}
	mux := http.NewServeMux()
	s.registerAPIRoutes(mux)

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, newAuthedRequest(http.MethodPost, "/api/actions/test-connection", nil))

	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusServiceUnavailable)
	}
}

func TestHandleActionCheckUpdateReturnsStatus(t *testing.T) {
	updates := &spyUpdates{status: UpdateStatus{Enabled: true, Checked: true, CurrentVersion: "1.11.0", LatestVersion: "1.12.0", UpdateFound: true}, ran: true}
	s := &StatusServer{Addr: "127.0.0.1:38080", Token: "tok", Updates: updates}
	mux := http.NewServeMux()
	s.registerAPIRoutes(mux)

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, newAuthedRequest(http.MethodPost, "/api/actions/check-update", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if !updates.called {
		t.Error("CheckNow was never called")
	}
	var got checkUpdateActionResult
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if !got.Ran || !got.Status.UpdateFound || got.Status.LatestVersion != "1.12.0" {
		t.Errorf("got %+v, want Ran=true UpdateFound=true LatestVersion=1.12.0", got)
	}
}

func TestHandleActionCheckUpdateRanFalse(t *testing.T) {
	updates := &spyUpdates{status: UpdateStatus{Enabled: false}, ran: false}
	s := &StatusServer{Addr: "127.0.0.1:38080", Token: "tok", Updates: updates}
	mux := http.NewServeMux()
	s.registerAPIRoutes(mux)

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, newAuthedRequest(http.MethodPost, "/api/actions/check-update", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d -- ran=false is not an error", rec.Code, http.StatusOK)
	}
	var got checkUpdateActionResult
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Ran {
		t.Errorf("Ran = true, want false")
	}
}

// TestHandleActionCheckUpdateRendersErrAsString confirms the route's
// response renders a failed check's Err as a JSON string, matching what
// status.selfUpdate already does elsewhere on this same page (app.js's
// renderSelfUpdate reads both with the same "Err" field name). This is
// checked against the raw response body, not by unmarshaling into
// checkUpdateActionResult -- UpdateStatus.Err is typed `error`, an
// interface encoding/json cannot decode a JSON string into, so a
// round-trip through the Go struct would fail at the decode step
// regardless of whether the handler's own encoding is correct.
func TestHandleActionCheckUpdateRendersErrAsString(t *testing.T) {
	updates := &spyUpdates{status: UpdateStatus{Enabled: true, Checked: true, Err: errors.New("boom")}, ran: true}
	s := &StatusServer{Addr: "127.0.0.1:38080", Token: "tok", Updates: updates}
	mux := http.NewServeMux()
	s.registerAPIRoutes(mux)

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, newAuthedRequest(http.MethodPost, "/api/actions/check-update", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"Err":"boom"`) {
		t.Errorf("body = %s, want an \"Err\":\"boom\" string field", rec.Body.String())
	}
}

func TestHandleActionCheckUpdateNotConfigured(t *testing.T) {
	s := &StatusServer{Addr: "127.0.0.1:38080", Token: "tok"}
	mux := http.NewServeMux()
	s.registerAPIRoutes(mux)

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, newAuthedRequest(http.MethodPost, "/api/actions/check-update", nil))

	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusServiceUnavailable)
	}
}

func TestHandleActionApplyUpdateStartsAndReturnsStatus(t *testing.T) {
	apply := &spyUpdateApply{status: UpdateStatus{Enabled: true, Phase: "downloading", UpdateFound: true}, started: true}
	s := &StatusServer{Addr: "127.0.0.1:38080", Token: "tok", UpdateApply: apply}
	mux := http.NewServeMux()
	s.registerAPIRoutes(mux)

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, newAuthedRequest(http.MethodPost, "/api/actions/apply-update", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if !apply.called {
		t.Fatal("StartApply was never called")
	}
	var got struct {
		Started bool         `json:"started"`
		Status  UpdateStatus `json:"status"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if !got.Started || got.Status.Phase != "downloading" {
		t.Errorf("got %+v, want started=true and phase=downloading", got)
	}
}

func TestHandleActionApplyUpdateNotConfigured(t *testing.T) {
	s := &StatusServer{Addr: "127.0.0.1:38080", Token: "tok"}
	mux := http.NewServeMux()
	s.registerAPIRoutes(mux)

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, newAuthedRequest(http.MethodPost, "/api/actions/apply-update", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusServiceUnavailable)
	}
}

func TestHandleActionSyncRequiresID(t *testing.T) {
	s := &StatusServer{Addr: "127.0.0.1:38080", Token: "tok", Actions: &spyActions{}}
	mux := http.NewServeMux()
	s.registerAPIRoutes(mux)

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, newAuthedRequest(http.MethodPost, "/api/actions/sync", []byte(`{}`)))

	if rec.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusBadRequest)
	}
}

func TestHandleActionSyncPassesID(t *testing.T) {
	actions := &spyActions{syncRan: true}
	s := &StatusServer{Addr: "127.0.0.1:38080", Token: "tok", Actions: actions}
	mux := http.NewServeMux()
	s.registerAPIRoutes(mux)

	body, _ := json.Marshal(idActionRequest{ID: "resolve"})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, newAuthedRequest(http.MethodPost, "/api/actions/sync", body))

	if actions.lastSyncID != IntegrationID("resolve") {
		t.Errorf("TriggerSync called with %q, want %q", actions.lastSyncID, "resolve")
	}
}

func TestHandleActionPauseSetsSessionGateOnly(t *testing.T) {
	actions := &spyActions{}
	s := &StatusServer{Addr: "127.0.0.1:38080", Token: "tok", Actions: actions}
	mux := http.NewServeMux()
	s.registerAPIRoutes(mux)

	body, _ := json.Marshal(pauseActionRequest{Paused: true})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, newAuthedRequest(http.MethodPost, "/api/actions/pause", body))

	if !actions.paused {
		t.Error("SetPaused was not called with true")
	}
	var got pauseActionResult
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if !got.Paused {
		t.Errorf("response Paused = false, want true")
	}
}

func TestHandleActionPairSuccess(t *testing.T) {
	settings := &spySettings{}
	s := &StatusServer{Addr: "127.0.0.1:38080", Token: "tok", Settings: settings}
	mux := http.NewServeMux()
	s.registerAPIRoutes(mux)

	rawURL := "branchdam://?server=https%3A%2F%2Fdam.example.com&key=01234567890123456789012345678901&agent=dev-x123"
	body, _ := json.Marshal(pairActionRequest{URL: rawURL})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, newAuthedRequest(http.MethodPost, "/api/actions/pair", body))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d (body: %s)", rec.Code, http.StatusOK, rec.Body.String())
	}
	var res pairActionResult
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if !res.OK {
		t.Errorf("res.OK = false, want true")
	}
	if res.Server != "https://dam.example.com" {
		t.Errorf("Server = %q, want https://dam.example.com", res.Server)
	}
	if res.AgentID != "dev-x123" {
		t.Errorf("AgentID = %q, want dev-x123", res.AgentID)
	}
	if settings.lastStringKey != "pair" || settings.lastStringVal != "https://dam.example.com" {
		t.Errorf("settings.Pair was not invoked as expected: key=%q val=%q", settings.lastStringKey, settings.lastStringVal)
	}
}

func TestHandleActionPairRejectsInvalidURL(t *testing.T) {
	settings := &spySettings{}
	s := &StatusServer{Addr: "127.0.0.1:38080", Token: "tok", Settings: settings}
	mux := http.NewServeMux()
	s.registerAPIRoutes(mux)

	body, _ := json.Marshal(pairActionRequest{URL: "invalid://bad-scheme"})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, newAuthedRequest(http.MethodPost, "/api/actions/pair", body))

	if rec.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusBadRequest)
	}
}

func TestHandleActionPairPropagatesPairError(t *testing.T) {
	// Hello() key rejection surfaces as a wrapped *branchdam.HTTPError;
	// the handler must classify it via errors.As, not message text.
	settings := &spySettings{setErr: fmt.Errorf("server at https://dam.example.com rejected the key: %w", &branchdam.HTTPError{StatusCode: 401, Body: "unauthorized"})}
	s := &StatusServer{Addr: "127.0.0.1:38080", Token: "tok", Settings: settings}
	mux := http.NewServeMux()
	s.registerAPIRoutes(mux)

	rawURL := "branchdam://?server=https%3A%2F%2Fdam.example.com&key=01234567890123456789012345678901&agent=dev-x123"
	body, _ := json.Marshal(pairActionRequest{URL: rawURL})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, newAuthedRequest(http.MethodPost, "/api/actions/pair", body))

	if rec.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusBadRequest)
	}
	if !strings.Contains(rec.Body.String(), "rejected the key") {
		t.Errorf("body = %q, want rejected the key", rec.Body.String())
	}
}

// TestHandleActionPairPostPatchFailureIs500 pins the 400/500 contract
// Hermes flagged in round 2: "config problem: ..." is emitted by BOTH
// pairConfig's pre-write validation (wrapped in ErrPairingConfigInvalid,
// 400 -- covered elsewhere) and the post-patch reload (a genuine 500 even
// though the text is identical, because the file has already been
// rewritten). Only the typed sentinel may map to 400; a bare
// "config problem: ..." error from Settings.Pair must stay 500.
func TestHandleActionPairPostPatchFailureIs500(t *testing.T) {
	settings := &spySettings{setErr: errors.New("config problem: server.baseUrl is unreachable after reload")}
	s := &StatusServer{Addr: "127.0.0.1:38080", Token: "tok", Settings: settings}
	mux := http.NewServeMux()
	s.registerAPIRoutes(mux)

	rawURL := "branchdam://?server=https%3A%2F%2Fdam.example.com&key=01234567890123456789012345678901&agent=dev-x123"
	body, _ := json.Marshal(pairActionRequest{URL: rawURL})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, newAuthedRequest(http.MethodPost, "/api/actions/pair", body))

	if rec.Code != http.StatusInternalServerError {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusInternalServerError)
	}
}

// TestHandleActionPairValidationErrorIs400 covers the pre-write
// validation half of the contract: pairConfig wraps its snapshot
// validation in ErrPairingConfigInvalid, which maps to 400.
func TestHandleActionPairValidationErrorIs400(t *testing.T) {
	settings := &spySettings{setErr: fmt.Errorf("%w: server.baseUrl must not end with a trailing slash", branchdam.ErrPairingConfigInvalid)}
	s := &StatusServer{Addr: "127.0.0.1:38080", Token: "tok", Settings: settings}
	mux := http.NewServeMux()
	s.registerAPIRoutes(mux)

	rawURL := "branchdam://?server=https%3A%2F%2Fdam.example.com&key=01234567890123456789012345678901&agent=dev-x123"
	body, _ := json.Marshal(pairActionRequest{URL: rawURL})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, newAuthedRequest(http.MethodPost, "/api/actions/pair", body))

	if rec.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusBadRequest)
	}
}

// TestHandleActionPairHelloNetworkErrorIs400 covers the dead-host half of
// the credential-validation contract: when the server never answers
// (dial/DNS/timeout), pairConfig still wraps the failure in
// ErrPairingHelloFailed, so a mistyped paste maps to 400 rather than 500.
func TestHandleActionPairHelloNetworkErrorIs400(t *testing.T) {
	settings := &spySettings{setErr: fmt.Errorf("%w: server at https://dam.example.com rejected the key: dial tcp: lookup dam.example.com: no such host", branchdam.ErrPairingHelloFailed)}
	s := &StatusServer{Addr: "127.0.0.1:38080", Token: "tok", Settings: settings}
	mux := http.NewServeMux()
	s.registerAPIRoutes(mux)

	rawURL := "branchdam://?server=https%3A%2F%2Fdam.example.com&key=01234567890123456789012345678901&agent=dev-x123"
	body, _ := json.Marshal(pairActionRequest{URL: rawURL})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, newAuthedRequest(http.MethodPost, "/api/actions/pair", body))

	if rec.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusBadRequest)
	}
}

func TestHandleActionPairPropagatesInternalError(t *testing.T) {
	settings := &spySettings{setErr: errors.New("disk write failure")}
	s := &StatusServer{Addr: "127.0.0.1:38080", Token: "tok", Settings: settings}
	mux := http.NewServeMux()
	s.registerAPIRoutes(mux)

	rawURL := "branchdam://?server=https%3A%2F%2Fdam.example.com&key=01234567890123456789012345678901&agent=dev-x123"
	body, _ := json.Marshal(pairActionRequest{URL: rawURL})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, newAuthedRequest(http.MethodPost, "/api/actions/pair", body))

	if rec.Code != http.StatusInternalServerError {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusInternalServerError)
	}
	if !strings.Contains(rec.Body.String(), "disk write failure") {
		t.Errorf("body = %q, want disk write failure", rec.Body.String())
	}
}
