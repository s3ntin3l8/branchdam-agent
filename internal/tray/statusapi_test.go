package tray

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/ingest"
)

func TestIsLoopbackHost(t *testing.T) {
	tests := []struct {
		addr string
		want bool
	}{
		{"127.0.0.1:38080", true},
		{"127.5.6.7:38080", true},
		{"localhost:38080", true},
		// Host names are case-insensitive: a hand-edited LocalHost binds
		// loopback too and must keep the Host check.
		{"LocalHost:38080", true},
		{"LOCALHOST:38080", true},
		{"[::1]:38080", true},
		{"0.0.0.0:38080", false},
		{"192.168.1.5:38080", false},
		{"example.com:38080", false},
		{"", false},
	}
	for _, tt := range tests {
		if got := isLoopbackHost(tt.addr); got != tt.want {
			t.Errorf("isLoopbackHost(%q) = %v, want %v", tt.addr, got, tt.want)
		}
	}
}

// TestIsLoopbackBound: the BOUND address is always a numeric IP:port, so a
// host NAME is never loopback evidence here.
//
// The distinction from isLoopbackHost is the whole point of the bound
// check: "localhost:38080" is resolved by the host, so net.Listen can land
// it on a routable interface while the configured string still reads
// "localhost".
func TestIsLoopbackBound(t *testing.T) {
	tests := []struct {
		addr string
		want bool
	}{
		{"127.0.0.1:38080", true},
		{"127.5.6.7:38080", true},
		{"[::1]:38080", true},
		{"0.0.0.0:38080", false},
		{"192.168.1.5:38080", false},
		// A name is not a bound address: only the resolved IP counts.
		{"localhost:38080", false},
		// ...and the name check is case-SENSITIVE here, unlike
		// isLoopbackHost's EqualFold: a bound address is never a name at
		// all, so there is nothing to fold.
		{"LocalHost:38080", false},
		// An address with no port is not a bound address either:
		// net.SplitHostPort rejects it, so the check fails closed on it.
		{"[::]", false},
		{"127.0.0.1", false},
		{"localhost", false},
		{"", false},
	}
	for _, tt := range tests {
		if got := isLoopbackBound(tt.addr); got != tt.want {
			t.Errorf("isLoopbackBound(%q) = %v, want %v", tt.addr, got, tt.want)
		}
	}
}

// TestLoopbackOnlyRequiresTheBoundAddress: the loopback-only protections
// (the Host-header check and the whole /api/* route table) must follow the
// address the listener ACTUALLY holds.
//
// A configured "localhost:38080" whose name resolves to a routable address
// used to get the loopback-only treatment while listening on a routable
// interface -- the Host check accepting "localhost:38080" from any peer.
func TestLoopbackOnlyRequiresTheBoundAddress(t *testing.T) {
	s := &StatusServer{Addr: "localhost:38080"}

	// No listener yet: the configured address is all there is, and it says
	// loopback. Serve records the bind before it builds the handler, so a
	// served server never takes this branch -- this is the construction
	// path a test uses.
	if !s.loopbackOnly() {
		t.Error("loopbackOnly() = false before any listener was bound")
	}

	// A routable bind disqualifies it even though the configured string
	// says localhost.
	s.boundAddr = "192.168.1.5:38080"
	if s.loopbackOnly() {
		t.Error("loopbackOnly() = true with a non-loopback bind")
	}

	// A real loopback bind qualifies.
	s.boundAddr = "127.0.0.1:38080"
	if !s.loopbackOnly() {
		t.Error("loopbackOnly() = false with a loopback bind and a loopback configured address")
	}

	// An operator-widened configured address stays widened.
	s.Addr = "0.0.0.0:38080"
	if s.loopbackOnly() {
		t.Error("loopbackOnly() = true for an operator-widened bind")
	}
}

// TestMismatchBindKeepsTheHostGateAndDropsTheAPI pins the CONSEQUENCE of
// the mismatch state, not just the predicate.
//
// A configured "localhost:38080" that the host's resolver mapped to a
// routable address sits in an awkward middle. The /api/* routes must not be
// registered -- they are gated on the bind, so a routable listener never
// gets the mutating surface. But the read-only page must still refuse a
// non-loopback Host: the gate is intent-based, and dropping it here would
// let a LAN browser read /status.json (watch dirs, local paths, queue
// state) from a server the operator configured for loopback.
func TestMismatchBindKeepsTheHostGateAndDropsTheAPI(t *testing.T) {
	s := &StatusServer{
		Addr:       "localhost:38080",
		StatusFunc: func() Status { return Status{} },
		boundAddr:  "192.168.1.5:38080",
	}
	handler := s.handler("38080")

	// A LAN name is refused: the Host gate survived the routable bind.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/status.json", nil)
	req.Host = "workstation.lan:38080"
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Errorf("GET /status.json with a LAN Host = %d, want %d -- the Host gate must survive a routable bind",
			rec.Code, http.StatusForbidden)
	}

	// A loopback Host still reads the page.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/status.json", nil)
	req.Host = "127.0.0.1:38080"
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Errorf("GET /status.json with a loopback Host = %d, want %d", rec.Code, http.StatusOK)
	}

	// The /api/* surface is gone: the bind disqualifies it.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/status", nil)
	req.Host = "127.0.0.1:38080"
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Errorf("GET /api/status = %d, want %d -- the api routes must not be registered on a routable bind",
			rec.Code, http.StatusNotFound)
	}
}

func TestOriginAllowed(t *testing.T) {
	const addr = "127.0.0.1:38080"
	tests := []struct {
		name     string
		origin   string
		secFetch string
		want     bool
	}{
		{"no headers", "", "", true},
		{"matching origin", "http://127.0.0.1:38080", "", true},
		{"mismatched origin", "http://evil.example", "", false},
		{"same-origin fetch metadata", "http://127.0.0.1:38080", "same-origin", true},
		{"cross-site fetch metadata always rejected", "http://127.0.0.1:38080", "cross-site", false},
		{"cross-site with no origin still rejected", "", "cross-site", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:38080/api/actions/drain", nil)
			if tt.origin != "" {
				req.Header.Set("Origin", tt.origin)
			}
			if tt.secFetch != "" {
				req.Header.Set("Sec-Fetch-Site", tt.secFetch)
			}
			if got := originAllowed(req, addr); got != tt.want {
				t.Errorf("originAllowed() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestTokenValid(t *testing.T) {
	tests := []struct {
		name        string
		serverToken string
		header      string
		want        bool
	}{
		{"correct token", "secret-token", "Bearer secret-token", true},
		{"wrong token", "secret-token", "Bearer nope", false},
		{"missing header", "secret-token", "", false},
		{"missing bearer prefix", "secret-token", "secret-token", false},
		{"empty server token fails closed", "", "Bearer anything", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := &StatusServer{Token: tt.serverToken}
			req := httptest.NewRequest(http.MethodPost, "/api/actions/drain", nil)
			if tt.header != "" {
				req.Header.Set("Authorization", tt.header)
			}
			if got := srv.tokenValid(req); got != tt.want {
				t.Errorf("tokenValid() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestRegisterAPIRoutesSkipsNonLoopback(t *testing.T) {
	s := &StatusServer{Addr: "0.0.0.0:38080", Token: "tok"}
	mux := http.NewServeMux()
	s.registerAPIRoutes(mux)

	req := httptest.NewRequest(http.MethodGet, "/api/status", nil)
	req.Header.Set("Authorization", "Bearer tok")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Errorf("GET /api/status on a non-loopback bind = %d, want %d (route must not be registered at all)", rec.Code, http.StatusNotFound)
	}
}

func TestAPIRoutesRequireToken(t *testing.T) {
	s := &StatusServer{
		Addr:     "127.0.0.1:38080",
		Token:    "tok",
		Actions:  &spyActions{},
		Settings: &spySettings{},
	}
	mux := http.NewServeMux()
	s.registerAPIRoutes(mux)

	routes := []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/api/status"},
		{http.MethodGet, "/api/settings"},
		{http.MethodPost, "/api/settings"},
		{http.MethodPost, "/api/settings/integration-path"},
		{http.MethodPost, "/api/settings/integration-rewrites"},
		{http.MethodPost, "/api/settings/path-mappings"},
		{http.MethodPost, "/api/settings/archive-mapping"},
		{http.MethodPost, "/api/settings/tier0-location"},
		{http.MethodPost, "/api/actions/ingest"},
		{http.MethodPost, "/api/actions/drain"},
		{http.MethodPost, "/api/actions/prune"},
		{http.MethodPost, "/api/actions/sync"},
		{http.MethodPost, "/api/actions/hook-install"},
		{http.MethodPost, "/api/actions/hook-reveal"},
		{http.MethodPost, "/api/actions/pause"},
		{http.MethodPost, "/api/actions/test-connection"},
		{http.MethodPost, "/api/actions/check-update"},
		{http.MethodPost, "/api/actions/apply-update"},
		{http.MethodPost, "/api/actions/ingest-start"},
		{http.MethodPost, "/api/actions/cancel-ingest"},
		{http.MethodGet, "/api/queue/failed"},
		{http.MethodPost, "/api/actions/queue-retry"},
		{http.MethodPost, "/api/actions/deleted-copies-answer"},
		{http.MethodPost, "/api/actions/rollback-update"},
		{http.MethodPost, "/api/actions/pair"},
	}
	for _, rt := range routes {
		t.Run(rt.method+" "+rt.path, func(t *testing.T) {
			req := httptest.NewRequest(rt.method, rt.path, nil)
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			if rec.Code != http.StatusUnauthorized {
				t.Errorf("without a token, %s %s = %d, want %d", rt.method, rt.path, rec.Code, http.StatusUnauthorized)
			}
		})
	}
}

func TestAPIRoutesRejectCrossSiteEvenWithValidToken(t *testing.T) {
	s := &StatusServer{Addr: "127.0.0.1:38080", Token: "tok", Actions: &spyActions{}}
	mux := http.NewServeMux()
	s.registerAPIRoutes(mux)

	req := httptest.NewRequest(http.MethodPost, "/api/actions/drain", nil)
	req.Header.Set("Authorization", "Bearer tok")
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusForbidden {
		t.Errorf("cross-site request with a valid token = %d, want %d", rec.Code, http.StatusForbidden)
	}
}

// spyActions is a fake ActionRunner recording the last call made to each
// method, and returning configurable canned results.
type spyActions struct {
	releasePaths  []string
	releaseID     string
	inboxErr      error
	ingestSummary IngestSummary
	drainSummary  DrainSummary
	drainRan      bool
	pruneSummary  PruneSummary
	pruneRan      bool
	syncSummary   SyncSummary
	syncRan       bool
	hookState     HookState
	hookRan       bool
	probeResult   ProbeResult
	probeRan      bool
	revealErr     error
	paused        bool

	// ingest-start / cancel / failed-row state (window actions).
	busy             bool
	gateHeld         bool
	gateHeldFn       func() bool // overrides gateHeld when set; may be called concurrently
	configIncomplete bool
	nowVolumes       []string
	watchDirs        []string
	uploadMode       bool
	lastInPlace      bool // whether the last TriggerIngest ctx asked for in place
	cancelResult     bool
	cancelCalls      int
	ingested         chan string // receives every TriggerIngest cardPath when non-nil
	failedRows       []FailedQueueRow
	failedErr        error
	failedLimit      int
	retryCounts      QueueRetryCounts
	retryErr         error
	answer           *LocalDeleteAnswer
	answerRows       []string
	answerSent       int
	answerErr        error
	retryNodeUUID    *string

	lastCardPath string
	lastSyncID   IntegrationID
	lastHookID   HookID
	lastRevealID HookID
}

func (a *spyActions) TriggerIngest(ctx context.Context, cardPath string) IngestSummary {
	a.lastCardPath = cardPath
	a.lastInPlace = ingest.InPlaceOf(ctx)
	if a.ingested != nil {
		a.ingested <- cardPath
	}
	return a.ingestSummary
}
func (a *spyActions) TriggerIngestNoWait(ctx context.Context, cardPath string) IngestSummary {
	if a.GateHeld() {
		return IngestSummary{CardPath: cardPath, Err: ErrGateBusy}
	}
	return a.TriggerIngest(ctx, cardPath)
}
func (a *spyActions) OpenInboxPage() error { return a.inboxErr }

func (a *spyActions) CancelIngest() bool {
	a.cancelCalls++
	return a.cancelResult
}
func (a *spyActions) Busy() (string, time.Time, bool) { return "", time.Time{}, a.busy }
func (a *spyActions) Quitting() bool                  { return false }

func (a *spyActions) GateHeld() bool {
	if a.gateHeldFn != nil {
		return a.gateHeldFn()
	}
	return a.gateHeld
}
func (a *spyActions) ConfigIncomplete() bool     { return a.configIncomplete }
func (a *spyActions) IngestNowVolumes() []string { return a.nowVolumes }
func (a *spyActions) UploadMode() bool           { return a.uploadMode }
func (a *spyActions) WatchDirs() []string        { return a.watchDirs }
func (a *spyActions) FailedQueueRows(_ context.Context, limit int) ([]FailedQueueRow, error) {
	a.failedLimit = limit
	return a.failedRows, a.failedErr
}
func (a *spyActions) RetryFailedQueueRows(_ context.Context, nodeUUID string) (QueueRetryCounts, error) {
	a.retryNodeUUID = &nodeUUID
	return a.retryCounts, a.retryErr
}
func (a *spyActions) AnswerDeletedCopies(_ context.Context, rowIDs []string, answer LocalDeleteAnswer) (int, error) {
	a.answerRows = rowIDs
	a.answer = &answer
	return a.answerSent, a.answerErr
}
func (a *spyActions) TriggerDrain(_ context.Context) (DrainSummary, bool) {
	return a.drainSummary, a.drainRan
}
func (a *spyActions) TriggerPrune(_ context.Context) (PruneSummary, bool) {
	return a.pruneSummary, a.pruneRan
}
func (a *spyActions) TriggerSync(_ context.Context, id IntegrationID) (SyncSummary, bool) {
	a.lastSyncID = id
	return a.syncSummary, a.syncRan
}
func (a *spyActions) TriggerHookInstall(_ context.Context, id HookID) (HookState, bool) {
	a.lastHookID = id
	return a.hookState, a.hookRan
}
func (a *spyActions) TriggerServerProbe(_ context.Context) (ProbeResult, bool) {
	return a.probeResult, a.probeRan
}
func (a *spyActions) RevealHook(id HookID) error {
	a.lastRevealID = id
	return a.revealErr
}
func (a *spyActions) Paused() bool     { return a.paused }
func (a *spyActions) SetPaused(v bool) { a.paused = v }

// spySettings is a fake Settings recording SetBool/SetInt/SetString/
// SetStringSlice/SetIntegrationPath/SetIntegrationRewrites calls and
// returning a configurable error from each.
type spySettings struct {
	snapshot SettingsView
	setErr   error

	lastBoolKey    string
	lastBoolVal    bool
	lastIntKey     string
	lastIntVal     int
	lastSliceKey   string
	lastSliceVal   []string
	lastStringKey  string
	lastStringVal  string
	lastPathID     IntegrationID
	lastPathVal    string
	lastRewriteID  IntegrationID
	lastRewriteVal string
	lastMappings   []PathMappingEntry
	lastLocalPath  string
	lastLocationID int64
	lastTier0ID    int64
}

func (s *spySettings) Snapshot() SettingsView { return s.snapshot }
func (s *spySettings) SetBool(key string, v bool) error {
	s.lastBoolKey, s.lastBoolVal = key, v
	return s.setErr
}
func (s *spySettings) SetInt(key string, v int) error {
	s.lastIntKey, s.lastIntVal = key, v
	return s.setErr
}
func (s *spySettings) SetStringSlice(key string, v []string) error {
	s.lastSliceKey, s.lastSliceVal = key, v
	return s.setErr
}
func (s *spySettings) SetString(key, v string) error {
	s.lastStringKey, s.lastStringVal = key, v
	return s.setErr
}
func (s *spySettings) SetIntegrationPath(id IntegrationID, v string) error {
	s.lastPathID, s.lastPathVal = id, v
	return s.setErr
}
func (s *spySettings) SetIntegrationRewrites(id IntegrationID, v string) error {
	s.lastRewriteID, s.lastRewriteVal = id, v
	return s.setErr
}
func (s *spySettings) SetPathMappings(mappings []PathMappingEntry) error {
	s.lastMappings = mappings
	return s.setErr
}
func (s *spySettings) SetArchiveMapping(localPath string, locationID int64) error {
	s.lastLocalPath, s.lastLocationID = localPath, locationID
	return s.setErr
}
func (s *spySettings) SetTier0Location(locationID int64) error {
	s.lastTier0ID = locationID
	return s.setErr
}
func (s *spySettings) Pair(server, key, agent string) error {
	s.lastStringKey = "pair"
	s.lastStringVal = server
	return s.setErr
}
func (s *spySettings) Reload() error             { return nil }
func (s *spySettings) OpenConfigFile() error     { return nil }
func (s *spySettings) RevealConfigFolder() error { return nil }

func newAuthedRequest(method, path string, body []byte) *http.Request {
	var req *http.Request
	if body == nil {
		req = httptest.NewRequest(method, path, nil)
	} else {
		req = httptest.NewRequest(method, path, bytes.NewReader(body))
	}
	req.Header.Set("Authorization", "Bearer tok")
	return req
}

// spyUpdates is a fake UpdateChecker recording whether CheckNow was
// called and returning a configurable canned result.
type spyUpdates struct {
	status UpdateStatus
	ran    bool
	called bool
}

type spyUpdateApply struct {
	status  UpdateStatus
	started bool
	called  bool
}

func (u *spyUpdateApply) StartApply() (UpdateStatus, bool) {
	u.called = true
	return u.status, u.started
}

func (u *spyUpdates) CheckNow(_ context.Context) (UpdateStatus, bool) {
	u.called = true
	return u.status, u.ran
}

func TestNewSyncActionResultAnnotations(t *testing.T) {
	keys := []string{
		"annotationsSent",
		"annotationsRated",
		"annotationsPicks",
		"annotationsRejects",
		"annotationsEdited",
		"annotationsUnresolved",
		"annotationsSkipped",
		"annotationsUnchecked",
	}

	zeroRaw, err := json.Marshal(newSyncActionResult(SyncSummary{Emitted: 1}, true))
	if err != nil {
		t.Fatal(err)
	}
	var zeroMap map[string]any
	if err := json.Unmarshal(zeroRaw, &zeroMap); err != nil {
		t.Fatal(err)
	}
	for _, k := range keys {
		if _, ok := zeroMap[k]; ok {
			t.Errorf("zero summary included JSON key %q: %s", k, zeroRaw)
		}
	}

	fullRaw, err := json.Marshal(newSyncActionResult(SyncSummary{
		Emitted:               1,
		AnnotationsSent:       466,
		AnnotationsRated:      1,
		AnnotationsPicks:      232,
		AnnotationsRejects:    233,
		AnnotationsEdited:     24,
		AnnotationsUnresolved: 12,
		AnnotationsSkipped:    3,
		AnnotationsUnchecked:  4,
	}, true))
	if err != nil {
		t.Fatal(err)
	}
	var fullMap map[string]any
	if err := json.Unmarshal(fullRaw, &fullMap); err != nil {
		t.Fatal(err)
	}
	want := map[string]float64{
		"annotationsSent":       466,
		"annotationsRated":      1,
		"annotationsPicks":      232,
		"annotationsRejects":    233,
		"annotationsEdited":     24,
		"annotationsUnresolved": 12,
		"annotationsSkipped":    3,
		"annotationsUnchecked":  4,
	}
	for k, w := range want {
		if got, ok := fullMap[k]; !ok || got != w {
			t.Errorf("key %q = %v (present=%v), want %v", k, got, ok, w)
		}
	}
}

func TestActionRoutesReturn503WithoutActions(t *testing.T) {
	s := &StatusServer{Addr: "127.0.0.1:38080", Token: "tok"}
	mux := http.NewServeMux()
	s.registerAPIRoutes(mux)

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, newAuthedRequest(http.MethodPost, "/api/actions/drain", nil))

	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusServiceUnavailable)
	}
}

func TestHandleAPISettingsGet(t *testing.T) {
	settings := &spySettings{snapshot: SettingsView{AgentID: "agent-1"}}
	s := &StatusServer{Addr: "127.0.0.1:38080", Token: "tok", Settings: settings}
	mux := http.NewServeMux()
	s.registerAPIRoutes(mux)

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, newAuthedRequest(http.MethodGet, "/api/settings", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var got SettingsView
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.AgentID != "agent-1" {
		t.Errorf("AgentID = %q, want %q", got.AgentID, "agent-1")
	}
}

func TestHandleAPISettingsGetReturns503WithoutSettings(t *testing.T) {
	s := &StatusServer{Addr: "127.0.0.1:38080", Token: "tok"}
	mux := http.NewServeMux()
	s.registerAPIRoutes(mux)

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, newAuthedRequest(http.MethodGet, "/api/settings", nil))

	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusServiceUnavailable)
	}
}

func TestHandleAPISettingsPostBool(t *testing.T) {
	settings := &spySettings{}
	s := &StatusServer{Addr: "127.0.0.1:38080", Token: "tok", Settings: settings}
	mux := http.NewServeMux()
	s.registerAPIRoutes(mux)

	body, _ := json.Marshal(settingsPatchRequest{Key: "ingest.pauseUploadOnMetered", Value: true})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, newAuthedRequest(http.MethodPost, "/api/settings", body))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if settings.lastBoolKey != "ingest.pauseUploadOnMetered" || !settings.lastBoolVal {
		t.Errorf("SetBool called with (%q, %v)", settings.lastBoolKey, settings.lastBoolVal)
	}
}

func TestHandleAPISettingsPostInt(t *testing.T) {
	settings := &spySettings{}
	s := &StatusServer{Addr: "127.0.0.1:38080", Token: "tok", Settings: settings}
	mux := http.NewServeMux()
	s.registerAPIRoutes(mux)

	body, _ := json.Marshal(settingsPatchRequest{Key: "selfUpdate.checkIntervalHours", Value: 6})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, newAuthedRequest(http.MethodPost, "/api/settings", body))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if settings.lastIntKey != "selfUpdate.checkIntervalHours" || settings.lastIntVal != 6 {
		t.Errorf("SetInt called with (%q, %v)", settings.lastIntKey, settings.lastIntVal)
	}
}

func TestHandleAPISettingsPostRejectsFractionalInt(t *testing.T) {
	settings := &spySettings{}
	s := &StatusServer{Addr: "127.0.0.1:38080", Token: "tok", Settings: settings}
	mux := http.NewServeMux()
	s.registerAPIRoutes(mux)

	body, _ := json.Marshal(settingsPatchRequest{Key: "selfUpdate.checkIntervalHours", Value: 3.7})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, newAuthedRequest(http.MethodPost, "/api/settings", body))

	if rec.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusBadRequest)
	}
	if settings.lastIntKey != "" {
		t.Errorf("SetInt was called with a fractional value, want rejected before reaching Settings")
	}
}

func TestHandleAPISettingsPostRejectsOutOfRangeInt(t *testing.T) {
	settings := &spySettings{}
	s := &StatusServer{Addr: "127.0.0.1:38080", Token: "tok", Settings: settings}
	mux := http.NewServeMux()
	s.registerAPIRoutes(mux)

	body, _ := json.Marshal(settingsPatchRequest{Key: "selfUpdate.checkIntervalHours", Value: 1e18})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, newAuthedRequest(http.MethodPost, "/api/settings", body))

	if rec.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusBadRequest)
	}
	if settings.lastIntKey != "" {
		t.Errorf("SetInt was called with an out-of-range value, want rejected before reaching Settings")
	}
}

func TestHandleAPISettingsPostStringSlice(t *testing.T) {
	settings := &spySettings{}
	s := &StatusServer{Addr: "127.0.0.1:38080", Token: "tok", Settings: settings}
	mux := http.NewServeMux()
	s.registerAPIRoutes(mux)

	body, _ := json.Marshal(settingsPatchRequest{Key: "ingest.allowedExtensions", Value: []string{"cr3", "arw"}})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, newAuthedRequest(http.MethodPost, "/api/settings", body))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if len(settings.lastSliceVal) != 2 || settings.lastSliceVal[0] != "cr3" {
		t.Errorf("SetStringSlice called with %v", settings.lastSliceVal)
	}
}

func TestHandleAPISettingsPostString(t *testing.T) {
	settings := &spySettings{}
	s := &StatusServer{Addr: "127.0.0.1:38080", Token: "tok", Settings: settings}
	mux := http.NewServeMux()
	s.registerAPIRoutes(mux)

	body, _ := json.Marshal(settingsPatchRequest{Key: "agentId", Value: "workstation-7"})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, newAuthedRequest(http.MethodPost, "/api/settings", body))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if settings.lastStringKey != "agentId" || settings.lastStringVal != "workstation-7" {
		t.Errorf("SetString called with (%q, %q)", settings.lastStringKey, settings.lastStringVal)
	}
}

func TestHandleAPISettingsIntegrationPath(t *testing.T) {
	settings := &spySettings{}
	s := &StatusServer{Addr: "127.0.0.1:38080", Token: "tok", Settings: settings}
	mux := http.NewServeMux()
	s.registerAPIRoutes(mux)

	body, _ := json.Marshal(idValueSettingsRequest{ID: string(IntegrationLuminar), Value: "/data/catalog.db"})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, newAuthedRequest(http.MethodPost, "/api/settings/integration-path", body))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if settings.lastPathID != IntegrationLuminar || settings.lastPathVal != "/data/catalog.db" {
		t.Errorf("SetIntegrationPath called with (%q, %q)", settings.lastPathID, settings.lastPathVal)
	}
}

func TestHandleAPISettingsIntegrationPathRequiresID(t *testing.T) {
	settings := &spySettings{}
	s := &StatusServer{Addr: "127.0.0.1:38080", Token: "tok", Settings: settings}
	mux := http.NewServeMux()
	s.registerAPIRoutes(mux)

	body, _ := json.Marshal(idValueSettingsRequest{Value: "/data/catalog.db"})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, newAuthedRequest(http.MethodPost, "/api/settings/integration-path", body))

	if rec.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusBadRequest)
	}
}

func TestHandleAPISettingsIntegrationRewrites(t *testing.T) {
	settings := &spySettings{}
	s := &StatusServer{Addr: "127.0.0.1:38080", Token: "tok", Settings: settings}
	mux := http.NewServeMux()
	s.registerAPIRoutes(mux)

	body, _ := json.Marshal(idValueSettingsRequest{ID: string(IntegrationResolveDB), Value: `D:\Videos\:/storage/archive/videos/`})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, newAuthedRequest(http.MethodPost, "/api/settings/integration-rewrites", body))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if settings.lastRewriteID != IntegrationResolveDB || settings.lastRewriteVal != `D:\Videos\:/storage/archive/videos/` {
		t.Errorf("SetIntegrationRewrites called with (%q, %q)", settings.lastRewriteID, settings.lastRewriteVal)
	}
}

func TestHandleAPISettingsIntegrationRewritesRequiresID(t *testing.T) {
	settings := &spySettings{}
	s := &StatusServer{Addr: "127.0.0.1:38080", Token: "tok", Settings: settings}
	mux := http.NewServeMux()
	s.registerAPIRoutes(mux)

	body, _ := json.Marshal(idValueSettingsRequest{Value: "a:b"})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, newAuthedRequest(http.MethodPost, "/api/settings/integration-rewrites", body))

	if rec.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusBadRequest)
	}
}

func TestHandleAPISettingsPathMappings(t *testing.T) {
	settings := &spySettings{}
	s := &StatusServer{Addr: "127.0.0.1:38080", Token: "tok", Settings: settings}
	mux := http.NewServeMux()
	s.registerAPIRoutes(mux)

	want := []PathMappingEntry{{WorkstationPath: `D:\Photos\Archive`, ContainerPath: "/storage/archive"}}
	body, _ := json.Marshal(pathMappingsSettingsRequest{Mappings: want})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, newAuthedRequest(http.MethodPost, "/api/settings/path-mappings", body))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if len(settings.lastMappings) != 1 || settings.lastMappings[0] != want[0] {
		t.Errorf("SetPathMappings called with %+v, want %+v", settings.lastMappings, want)
	}
}

func TestHandleAPISettingsPathMappingsEmptyArrayClears(t *testing.T) {
	settings := &spySettings{}
	s := &StatusServer{Addr: "127.0.0.1:38080", Token: "tok", Settings: settings}
	mux := http.NewServeMux()
	s.registerAPIRoutes(mux)

	body, _ := json.Marshal(pathMappingsSettingsRequest{})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, newAuthedRequest(http.MethodPost, "/api/settings/path-mappings", body))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	// A nil "mappings" in the request must reach SetPathMappings as a
	// non-nil empty slice, not nil -- see handleAPISettingsPathMappings'
	// own doc comment for why the distinction matters downstream.
	if settings.lastMappings == nil {
		t.Error("SetPathMappings called with nil, want a non-nil empty slice")
	}
	if len(settings.lastMappings) != 0 {
		t.Errorf("SetPathMappings called with %+v, want empty", settings.lastMappings)
	}
}

func TestHandleAPISettingsPathMappingsSurfacesSetterError(t *testing.T) {
	settings := &spySettings{setErr: errors.New("config problem: pathMappings entry has an empty side")}
	s := &StatusServer{Addr: "127.0.0.1:38080", Token: "tok", Settings: settings}
	mux := http.NewServeMux()
	s.registerAPIRoutes(mux)

	body, _ := json.Marshal(pathMappingsSettingsRequest{Mappings: []PathMappingEntry{{WorkstationPath: "/a"}}})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, newAuthedRequest(http.MethodPost, "/api/settings/path-mappings", body))

	if rec.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusBadRequest)
	}
}

func TestHandleAPISettingsPathMappingsNotConfigured(t *testing.T) {
	s := &StatusServer{Addr: "127.0.0.1:38080", Token: "tok"}
	mux := http.NewServeMux()
	s.registerAPIRoutes(mux)

	body, _ := json.Marshal(pathMappingsSettingsRequest{})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, newAuthedRequest(http.MethodPost, "/api/settings/path-mappings", body))

	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusServiceUnavailable)
	}
}

func TestHandleAPISettingsPostRejectsUnsupportedType(t *testing.T) {
	settings := &spySettings{}
	s := &StatusServer{Addr: "127.0.0.1:38080", Token: "tok", Settings: settings}
	mux := http.NewServeMux()
	s.registerAPIRoutes(mux)

	body, _ := json.Marshal(settingsPatchRequest{Key: "some.key", Value: map[string]string{"a": "b"}})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, newAuthedRequest(http.MethodPost, "/api/settings", body))

	if rec.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusBadRequest)
	}
}

func TestHandleAPISettingsPostRequiresKey(t *testing.T) {
	settings := &spySettings{}
	s := &StatusServer{Addr: "127.0.0.1:38080", Token: "tok", Settings: settings}
	mux := http.NewServeMux()
	s.registerAPIRoutes(mux)

	body, _ := json.Marshal(settingsPatchRequest{Value: true})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, newAuthedRequest(http.MethodPost, "/api/settings", body))

	if rec.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusBadRequest)
	}
}

func TestHandleAPISettingsPostPropagatesValidationError(t *testing.T) {
	settings := &spySettings{setErr: errors.New("invalid value")}
	s := &StatusServer{Addr: "127.0.0.1:38080", Token: "tok", Settings: settings}
	mux := http.NewServeMux()
	s.registerAPIRoutes(mux)

	body, _ := json.Marshal(settingsPatchRequest{Key: "some.key", Value: true})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, newAuthedRequest(http.MethodPost, "/api/settings", body))

	if rec.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusBadRequest)
	}
}

func TestHandleAPISettingsArchiveMapping(t *testing.T) {
	settings := &spySettings{}
	s := &StatusServer{Addr: "127.0.0.1:38080", Token: "tok", Settings: settings}
	mux := http.NewServeMux()
	s.registerAPIRoutes(mux)

	body := []byte(`{"localPath":"/mnt/nas/archive","locationId":3}`)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, newAuthedRequest(http.MethodPost, "/api/settings/archive-mapping", body))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if settings.lastLocalPath != "/mnt/nas/archive" || settings.lastLocationID != 3 {
		t.Errorf("SetArchiveMapping called with (%q, %d), want (/mnt/nas/archive, 3)", settings.lastLocalPath, settings.lastLocationID)
	}
}

func TestHandleAPISettingsArchiveMappingSurfacesSetterError(t *testing.T) {
	settings := &spySettings{setErr: errors.New("storage location 9 is not one the server listed")}
	s := &StatusServer{Addr: "127.0.0.1:38080", Token: "tok", Settings: settings}
	mux := http.NewServeMux()
	s.registerAPIRoutes(mux)

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, newAuthedRequest(http.MethodPost, "/api/settings/archive-mapping", []byte(`{"localPath":"/a","locationId":9}`)))

	if rec.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusBadRequest)
	}
}

func TestHandleAPISettingsTier0Location(t *testing.T) {
	settings := &spySettings{}
	s := &StatusServer{Addr: "127.0.0.1:38080", Token: "tok", Settings: settings}
	mux := http.NewServeMux()
	s.registerAPIRoutes(mux)

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, newAuthedRequest(http.MethodPost, "/api/settings/tier0-location", []byte(`{"locationId":5}`)))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if settings.lastTier0ID != 5 {
		t.Errorf("SetTier0Location called with %d, want 5", settings.lastTier0ID)
	}
}

func TestHandleAPISettingsLocationRoutesNotConfigured(t *testing.T) {
	s := &StatusServer{Addr: "127.0.0.1:38080", Token: "tok"}
	mux := http.NewServeMux()
	s.registerAPIRoutes(mux)

	for _, path := range []string{"/api/settings/archive-mapping", "/api/settings/tier0-location"} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, newAuthedRequest(http.MethodPost, path, []byte(`{"locationId":1}`)))
		if rec.Code != http.StatusServiceUnavailable {
			t.Errorf("%s: status = %d, want %d", path, rec.Code, http.StatusServiceUnavailable)
		}
	}
}

func TestHandleStatusIncludesTelemetryBlock(t *testing.T) {
	r := NewRunner(&fakeIngester{}, nil, "")
	r.SetTelemetry(&fakeTelemetrySender{err: errors.New("boom")}, "agent-1", "1.0.0")
	_, _ = r.TriggerTelemetry(context.Background())

	s := NewStatusServer("127.0.0.1:38080", func() Status { return r.Status(UpdateStatus{}) }, nil, "1.0.0")
	s.Token = "tok"
	mux := http.NewServeMux()
	s.registerAPIRoutes(mux)

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, newAuthedRequest(http.MethodGet, "/api/status", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var decoded struct {
		Status struct {
			Telemetry *TelemetryStatus `json:"telemetry"`
		} `json:"status"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &decoded); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if decoded.Status.Telemetry == nil {
		t.Fatalf("telemetry block missing from %s", rec.Body.String())
	}
	if decoded.Status.Telemetry.Outcome != "failed" || decoded.Status.Telemetry.Err != "boom" || decoded.Status.Telemetry.LastAttemptAt.IsZero() {
		t.Errorf("telemetry = %+v, want outcome=failed err=boom non-zero lastAttemptAt", *decoded.Status.Telemetry)
	}

	// Skipped pass replaces the block with outcome=skipped and reason.
	r.SetPaused(true)
	_, _ = r.TriggerTelemetry(context.Background())
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, newAuthedRequest(http.MethodGet, "/api/status", nil))
	var afterSkip struct {
		Status struct {
			Telemetry *TelemetryStatus `json:"telemetry"`
		} `json:"status"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &afterSkip); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if afterSkip.Status.Telemetry == nil || afterSkip.Status.Telemetry.Outcome != "skipped" || afterSkip.Status.Telemetry.Reason != "paused" || afterSkip.Status.Telemetry.Err != "" {
		t.Errorf("telemetry after skip = %+v, want outcome=skipped reason=paused err=\"\"", afterSkip.Status.Telemetry)
	}
}
