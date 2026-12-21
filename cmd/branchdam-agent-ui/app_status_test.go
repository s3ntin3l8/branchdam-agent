//go:build windows || darwin

package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/s3ntin3l8/branchdam-agent/internal/config"
	"github.com/s3ntin3l8/branchdam-agent/internal/sessiontoken"
)

func TestStatusJSONReturnsAgentBodyOnSuccess(t *testing.T) {
	withTempAgentDir(t)
	token, err := sessiontoken.Generate()
	if err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/status" {
			t.Errorf("path = %q, want /api/status", r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer "+token {
			t.Errorf("Authorization header = %q, want Bearer %s", got, token)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"version":"1.2.3"}`))
	}))
	defer srv.Close()
	withStatusServerAddr(t, strings.TrimPrefix(srv.URL, "http://"))

	a := newTestApp(t)
	got, err := a.StatusJSON()
	if err != nil {
		t.Fatalf("StatusJSON: %v", err)
	}
	if got != `{"version":"1.2.3"}` {
		t.Errorf("StatusJSON() = %q", got)
	}
}

func TestStatusJSONWithoutRunningAgent(t *testing.T) {
	withTempAgentDir(t) // no sessiontoken.Generate call -- no token file exists

	a := newTestApp(t)
	_, err := a.StatusJSON()
	if err == nil {
		t.Fatal("StatusJSON succeeded with no session token present, want an error")
	}
}

func TestStatusJSONUnreachableAgent(t *testing.T) {
	withTempAgentDir(t)
	if _, err := sessiontoken.Generate(); err != nil {
		t.Fatal(err)
	}
	// 127.0.0.1:1 -- a port nothing listens on, so the request fails at
	// the transport level rather than getting any HTTP response at all.
	withStatusServerAddr(t, "127.0.0.1:1")

	a := newTestApp(t)
	_, err := a.StatusJSON()
	if err == nil {
		t.Fatal("StatusJSON succeeded against an unreachable address, want an error")
	}
}

func TestStatusJSONStaleToken(t *testing.T) {
	withTempAgentDir(t)
	if _, err := sessiontoken.Generate(); err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	}))
	defer srv.Close()
	withStatusServerAddr(t, strings.TrimPrefix(srv.URL, "http://"))

	a := newTestApp(t)
	_, err := a.StatusJSON()
	if err == nil {
		t.Fatal("StatusJSON succeeded against a 401 response, want an error")
	}
}

func TestStatusJSONRejectsInvalidJSONBody(t *testing.T) {
	withTempAgentDir(t)
	if _, err := sessiontoken.Generate(); err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("not json"))
	}))
	defer srv.Close()
	withStatusServerAddr(t, strings.TrimPrefix(srv.URL, "http://"))

	a := newTestApp(t)
	_, err := a.StatusJSON()
	if err == nil {
		t.Fatal("StatusJSON succeeded with a non-JSON 200 body, want an error")
	}
}

// TestStatusPollNeverRebuildsSettingsContainers is the load-bearing test for
// the config-zone/live-zone split: render(view) runs on every 5s status
// poll and rebuilds each live-status container's DOM via innerHTML. If it
// were ever changed to also touch a "-config" container (or to call
// renderSettingsForm), an operator mid-typing into a settings field would
// have their edit silently wiped out on the next poll tick -- a failure
// mode with no error, no crash, just lost input. This mechanically pins
// that render()'s own function body never mentions a "-config" id or
// renderSettingsForm; loadSettings() -- which does both -- is called
// exactly once, outside render()'s call graph, and must stay that way.
func TestStatusPollNeverRebuildsSettingsContainers(t *testing.T) {
	src := readFrontendJS(t)
	body := string(src)

	start := strings.Index(body, "function render(view) {")
	if start == -1 {
		t.Fatal("app.js: could not find `function render(view) {`")
	}
	end := strings.Index(body[start:], "\nfunction showError(")
	if end == -1 {
		t.Fatal("app.js: could not find the end of render(view) (expected `function showError(` to follow it)")
	}
	renderBody := body[start : start+end]

	if strings.Contains(renderBody, "-config") {
		t.Error("render(view) must never reference a \"-config\" container -- that's the settings poll-clobber bug this test exists to catch")
	}
	if strings.Contains(renderBody, "renderSettingsForm") {
		t.Error("render(view) must never call renderSettingsForm -- settings load exactly once, via loadSettings(), never on the status poll")
	}
	if !strings.Contains(renderBody, "renderSetupBanner(status)") {
		t.Error("render(view) must call renderSetupBanner(status) so the missing-fields banner refreshes on every status poll")
	}
}

// The status poll may ask loadSettings() to refresh the form when the agent's
// config changed underneath it (a deep-link pair handled by the tray), but only
// through noteConfigRevision -- never from render(), and never under the
// operator's hands. Mechanically pin the pieces so a refactor cannot turn this
// into the mid-typing wipe TestStatusPollNeverRebuildsSettingsContainers exists
// to prevent.
func TestStatusPollRefreshesSettingsOnlyThroughGuardedRevisionCheck(t *testing.T) {
	src := readFrontendJS(t)
	body := string(src)

	start := strings.Index(body, "function render(view) {")
	end := strings.Index(body[start:], "\nfunction showError(")
	if start == -1 || end == -1 {
		t.Fatal("app.js: could not extract render(view)")
	}
	if renderBody := body[start : start+end]; strings.Contains(renderBody, "loadSettings") || strings.Contains(renderBody, "noteConfigRevision") {
		t.Error("render(view) must not refresh settings; only poll() may call noteConfigRevision")
	}

	pollStart := strings.Index(body, "async function poll() {")
	pollEnd := strings.Index(body[pollStart:], "\n}\n")
	if pollStart == -1 || pollEnd == -1 {
		t.Fatal("app.js: could not extract poll()")
	}
	if !strings.Contains(body[pollStart:pollStart+pollEnd], "noteConfigRevision(") {
		t.Error("poll() must call noteConfigRevision so out-of-band config changes reach the form")
	}

	nStart := strings.Index(body, "function noteConfigRevision(status) {")
	nEnd := strings.Index(body[nStart:], "\nloadSettings();")
	if nStart == -1 || nEnd == -1 {
		t.Fatal("app.js: could not extract noteConfigRevision")
	}
	guard := body[nStart : nStart+nEnd]
	for _, must := range []string{"configRevision", "loadedConfigRevision", "inFlightActions.size", "lastSettingsInteractionAt", "SETTINGS_QUIET_MS", "loadSettings(false)"} {
		if !strings.Contains(guard, must) {
			t.Errorf("noteConfigRevision must keep its guard %q (never refresh under an in-flight action or recent edit)", must)
		}
	}
}

// After tray.statusAddr is edited (restart required) the window must keep
// reaching the tray on the address it recorded, not the config's new one.
func TestStatusServerAddrPrefersBoundAddress(t *testing.T) {
	withTempAgentDir(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(srv.Close)

	if _, err := sessiontoken.Generate(); err != nil {
		t.Fatal(err)
	}
	if err := sessiontoken.WriteAddr(srv.Listener.Addr().String()); err != nil {
		t.Fatal(err)
	}
	got, err := statusServerAddr()
	if err != nil {
		t.Fatal(err)
	}
	if got != srv.Listener.Addr().String() {
		t.Fatalf("statusServerAddr = %q, want bound %q", got, srv.Listener.Addr())
	}
	a := newTestApp(t)
	if _, err := a.agentRequest(http.MethodGet, "/api/status", nil); err != nil {
		t.Fatalf("agentRequest at bound address: %v", err)
	}
}

// A non-loopback bound address (a widened tray.statusAddr) must never
// receive the session token: fail closed to the default.
func TestStatusServerAddrRejectsNonLoopback(t *testing.T) {
	withTempAgentDir(t)
	if err := sessiontoken.WriteAddr("192.0.2.1:38080"); err != nil {
		t.Fatal(err)
	}
	got, err := statusServerAddr()
	if err != nil {
		t.Fatal(err)
	}
	if got != config.DefaultStatusAddr {
		t.Fatalf("statusServerAddr = %q, want default %q", got, config.DefaultStatusAddr)
	}
}
