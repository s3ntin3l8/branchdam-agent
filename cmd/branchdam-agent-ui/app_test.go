//go:build windows || darwin

package main

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

	wailsruntime "github.com/wailsapp/wails/v2/pkg/runtime"

	"github.com/s3ntin3l8/branchdam-agent/internal/sessiontoken"
)

// withTempAgentDir points internal/agentlog (and therefore
// internal/sessiontoken) at a temp directory, mirroring the seam
// sessiontoken's own tests use for the "other" GOOS branch -- windows and
// darwin each need their own env var, since agentlog.pathForGOOS switches
// on runtime.GOOS rather than honoring XDG_STATE_HOME on either.
func withTempAgentDir(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	switch runtime.GOOS {
	case "windows":
		t.Setenv("LOCALAPPDATA", dir)
	case "darwin":
		t.Setenv("HOME", dir)
	}
}

func withStatusServerAddr(t *testing.T, addr string) {
	t.Helper()
	orig := statusServerAddrFunc
	statusServerAddrFunc = func() (string, error) { return addr, nil }
	t.Cleanup(func() { statusServerAddrFunc = orig })
}

func newTestApp(t *testing.T) *App {
	t.Helper()
	a := NewApp()
	a.Startup(context.Background())
	t.Cleanup(func() { a.ctx = nil })
	return a
}

func TestVersionReturnsStampedValue(t *testing.T) {
	orig := version
	version = "1.2.3"
	t.Cleanup(func() { version = orig })

	a := NewApp()
	if got := a.Version(); got != "1.2.3" {
		t.Errorf("Version() = %q, want %q", got, "1.2.3")
	}
}

// TestAgentRequestTimeoutIsNotNotRunning: an agent that accepts the
// request but answers late (busy) must not be reported as not running.
func TestAgentRequestTimeoutIsNotNotRunning(t *testing.T) {
	withTempAgentDir(t)
	if _, err := sessiontoken.Generate(); err != nil {
		t.Fatal(err)
	}
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })
	withStatusServerAddr(t, strings.TrimPrefix(srv.URL, "http://"))

	a := newTestApp(t)
	a.client.Timeout = 50 * time.Millisecond
	_, err := a.SettingsJSON()
	if !errors.Is(err, errAgentBusy) {
		t.Fatalf("err = %v, want errAgentBusy", err)
	}
	if strings.Contains(err.Error(), "doesn't seem to be running") {
		t.Errorf("busy agent reported as not running: %v", err)
	}
}

// TestAgentRequestDialTimeoutIsNotBusy: a timeout before any connection
// was made (a dial that never completes, e.g. a firewall dropping packets
// to the loopback port) must not claim the agent is running.
func TestAgentRequestDialTimeoutIsNotBusy(t *testing.T) {
	withTempAgentDir(t)
	if _, err := sessiontoken.Generate(); err != nil {
		t.Fatal(err)
	}
	withStatusServerAddr(t, "127.0.0.1:1")

	a := newTestApp(t)
	a.client.Timeout = 50 * time.Millisecond
	a.client.Transport = &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		},
	}
	_, err := a.SettingsJSON()
	if !errors.Is(err, errAgentNoAnswer) {
		t.Fatalf("err = %v, want errAgentNoAnswer", err)
	}
	// errAgentBusy's claim; the no-answer text may still tell the user to
	// check that the tray app is running.
	if strings.Contains(err.Error(), "branchDAM is running") {
		t.Errorf("unreached agent reported as running: %v", err)
	}
}

func TestSettingsJSONReturnsAgentBodyOnSuccess(t *testing.T) {
	withTempAgentDir(t)
	token, err := sessiontoken.Generate()
	if err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/settings" {
			t.Errorf("method/path = %s %s, want GET /api/settings", r.Method, r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer "+token {
			t.Errorf("Authorization header = %q, want Bearer %s", got, token)
		}
		_, _ = w.Write([]byte(`{"agentId":"box"}`))
	}))
	defer srv.Close()
	withStatusServerAddr(t, strings.TrimPrefix(srv.URL, "http://"))

	a := newTestApp(t)
	got, err := a.SettingsJSON()
	if err != nil {
		t.Fatalf("SettingsJSON: %v", err)
	}
	if got != `{"agentId":"box"}` {
		t.Errorf("SettingsJSON() = %q", got)
	}
}

func TestSetSettingPostsKeyValueAndReturnsBody(t *testing.T) {
	withTempAgentDir(t)
	if _, err := sessiontoken.Generate(); err != nil {
		t.Fatal(err)
	}

	var gotBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/settings" {
			t.Errorf("method/path = %s %s, want POST /api/settings", r.Method, r.URL.Path)
		}
		if ct := r.Header.Get("Content-Type"); ct != "application/json" {
			t.Errorf("Content-Type = %q, want application/json", ct)
		}
		gotBody, _ = io.ReadAll(r.Body)
		_, _ = w.Write([]byte(`{"agentId":"workstation-7"}`))
	}))
	defer srv.Close()
	withStatusServerAddr(t, strings.TrimPrefix(srv.URL, "http://"))

	a := newTestApp(t)
	got, err := a.SetSetting("agentId", "workstation-7")
	if err != nil {
		t.Fatalf("SetSetting: %v", err)
	}
	if got != `{"agentId":"workstation-7"}` {
		t.Errorf("SetSetting() = %q", got)
	}
	if !strings.Contains(string(gotBody), `"key":"agentId"`) || !strings.Contains(string(gotBody), `"value":"workstation-7"`) {
		t.Errorf("request body = %s, want key/value pair", gotBody)
	}
}

// TestSetSettingPostsNumericValue pins the exact wire path app.js's two
// <select> fields (self-update interval, integration sync interval) use:
// JS Number() -> a Go `any` parameter -> encoding/json's float64 default
// -> re-marshaled into the request body. A regression here (e.g. losing
// precision, or the value round-tripping as a string) would only surface
// on real hardware -- see Hermes review finding on PR #210.
func TestSetSettingPostsNumericValue(t *testing.T) {
	withTempAgentDir(t)
	if _, err := sessiontoken.Generate(); err != nil {
		t.Fatal(err)
	}

	var gotBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotBody, _ = io.ReadAll(r.Body)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	withStatusServerAddr(t, strings.TrimPrefix(srv.URL, "http://"))

	a := newTestApp(t)
	if _, err := a.SetSetting("selfUpdate.checkIntervalHours", float64(24)); err != nil {
		t.Fatalf("SetSetting: %v", err)
	}
	if !strings.Contains(string(gotBody), `"key":"selfUpdate.checkIntervalHours"`) || !strings.Contains(string(gotBody), `"value":24`) {
		t.Errorf("request body = %s, want a bare numeric value (24), not a quoted string", gotBody)
	}
}

func TestSetSettingSurfacesAgentErrorBody(t *testing.T) {
	withTempAgentDir(t)
	if _, err := sessiontoken.Generate(); err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "agentId must not be empty", http.StatusBadRequest)
	}))
	defer srv.Close()
	withStatusServerAddr(t, strings.TrimPrefix(srv.URL, "http://"))

	a := newTestApp(t)
	_, err := a.SetSetting("agentId", "   ")
	if err == nil {
		t.Fatal("SetSetting succeeded against a 400 response, want an error")
	}
	if !strings.Contains(err.Error(), "agentId must not be empty") {
		t.Errorf("error = %q, want it to surface the agent's rejection reason", err)
	}
}

func TestSetIntegrationPathPostsIDAndValue(t *testing.T) {
	withTempAgentDir(t)
	if _, err := sessiontoken.Generate(); err != nil {
		t.Fatal(err)
	}

	var gotBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/settings/integration-path" {
			t.Errorf("method/path = %s %s, want POST /api/settings/integration-path", r.Method, r.URL.Path)
		}
		gotBody, _ = io.ReadAll(r.Body)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	withStatusServerAddr(t, strings.TrimPrefix(srv.URL, "http://"))

	a := newTestApp(t)
	if _, err := a.SetIntegrationPath("luminar", "/data/catalog.db"); err != nil {
		t.Fatalf("SetIntegrationPath: %v", err)
	}
	if !strings.Contains(string(gotBody), `"id":"luminar"`) || !strings.Contains(string(gotBody), `"value":"/data/catalog.db"`) {
		t.Errorf("request body = %s, want id/value pair", gotBody)
	}
}

func TestSetIntegrationRewritesPostsIDAndValue(t *testing.T) {
	withTempAgentDir(t)
	if _, err := sessiontoken.Generate(); err != nil {
		t.Fatal(err)
	}

	var gotBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/settings/integration-rewrites" {
			t.Errorf("method/path = %s %s, want POST /api/settings/integration-rewrites", r.Method, r.URL.Path)
		}
		gotBody, _ = io.ReadAll(r.Body)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	withStatusServerAddr(t, strings.TrimPrefix(srv.URL, "http://"))

	a := newTestApp(t)
	if _, err := a.SetIntegrationRewrites("resolveDb", "D:\\Videos\\:/storage/archive/videos/"); err != nil {
		t.Fatalf("SetIntegrationRewrites: %v", err)
	}
	if !strings.Contains(string(gotBody), `"id":"resolveDb"`) {
		t.Errorf("request body = %s, want id field", gotBody)
	}
}

func TestSetPathMappingsPostsStructuredBody(t *testing.T) {
	withTempAgentDir(t)
	if _, err := sessiontoken.Generate(); err != nil {
		t.Fatal(err)
	}

	var gotBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/settings/path-mappings" {
			t.Errorf("method/path = %s %s, want POST /api/settings/path-mappings", r.Method, r.URL.Path)
		}
		gotBody, _ = io.ReadAll(r.Body)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	withStatusServerAddr(t, strings.TrimPrefix(srv.URL, "http://"))

	a := newTestApp(t)
	mappings := []PathMappingInput{{WorkstationPath: `D:\Photos\Archive`, ContainerPath: "/storage/archive"}}
	if _, err := a.SetPathMappings(mappings); err != nil {
		t.Fatalf("SetPathMappings: %v", err)
	}
	if !strings.Contains(string(gotBody), `"workstationPath":"D:\\Photos\\Archive"`) {
		t.Errorf("request body = %s, want workstationPath field", gotBody)
	}
	if !strings.Contains(string(gotBody), `"containerPath":"/storage/archive"`) {
		t.Errorf("request body = %s, want containerPath field", gotBody)
	}
}

func TestSetArchiveMappingPostsLocalPathAndLocationID(t *testing.T) {
	withTempAgentDir(t)
	if _, err := sessiontoken.Generate(); err != nil {
		t.Fatal(err)
	}

	var gotBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/settings/archive-mapping" {
			t.Errorf("method/path = %s %s, want POST /api/settings/archive-mapping", r.Method, r.URL.Path)
		}
		gotBody, _ = io.ReadAll(r.Body)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	withStatusServerAddr(t, strings.TrimPrefix(srv.URL, "http://"))

	a := newTestApp(t)
	if _, err := a.SetArchiveMapping(`D:\NAS\archive`, 3); err != nil {
		t.Fatalf("SetArchiveMapping: %v", err)
	}
	if want := `{"localPath":"D:\\NAS\\archive","locationId":3}`; string(gotBody) != want {
		t.Errorf("request body = %s, want %s", gotBody, want)
	}
}

func TestSetTier0LocationPostsLocationID(t *testing.T) {
	withTempAgentDir(t)
	if _, err := sessiontoken.Generate(); err != nil {
		t.Fatal(err)
	}

	var gotBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/settings/tier0-location" {
			t.Errorf("method/path = %s %s, want POST /api/settings/tier0-location", r.Method, r.URL.Path)
		}
		gotBody, _ = io.ReadAll(r.Body)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	withStatusServerAddr(t, strings.TrimPrefix(srv.URL, "http://"))

	a := newTestApp(t)
	if _, err := a.SetTier0Location(5); err != nil {
		t.Fatalf("SetTier0Location: %v", err)
	}
	if want := `{"locationId":5}`; string(gotBody) != want {
		t.Errorf("request body = %s, want %s", gotBody, want)
	}
}

// jsFunctionBody returns app.js's source of function name, up to the next
// top-level declaration. body's line endings are normalised to "\n" first:
// a Windows checkout with core.autocrlf has app.js with CRLF endings.
func jsFunctionBody(t *testing.T, body, name string) string {
	t.Helper()
	body = strings.ReplaceAll(body, "\r\n", "\n")
	start := strings.Index(body, "function "+name+"(")
	if start == -1 {
		t.Fatalf("app.js: could not find function %s", name)
	}
	end := strings.Index(body[start:], "\n}\n")
	if end == -1 {
		t.Fatalf("app.js: could not find the end of function %s", name)
	}
	return body[start : start+end]
}

// TestStoragePanelShowsOnlyFreeTextMappingsWithoutServerLocations guards
// issue #407's fallback: with no ServerLocations (an older server, no
// handshake yet), the Storage panel renders the plain archive folder field
// and the free-text mapping editor, uncollapsed (in upload mode it renders
// neither -- both are nasOnly since #405) --
// the location picker and the "Custom mappings" wrapper only appear
// behind useLocationPicker(sv), which needs NAS mode and at least one
// Tier-3 location. There is no JS test harness in this repo (see
// TestIntegrationBlockWritesSyncTimeoutKey's doc comment), so this pins
// the routing in the source.
func TestStoragePanelShowsOnlyFreeTextMappingsWithoutServerLocations(t *testing.T) {
	src := readFrontendJS(t)
	body := strings.ReplaceAll(string(src), "\r\n", "\n")

	use := jsFunctionBody(t, body, "useLocationPicker")
	if !strings.Contains(use, "!sv.UploadStream && serverLocationsOfTier(sv, TIER3).length > 0") {
		t.Errorf("useLocationPicker must require NAS mode and a Tier-3 server location, got:\n%s", use)
	}
	tiers := jsFunctionBody(t, body, "serverLocationsOfTier")
	if !strings.Contains(tiers, "(sv.ServerLocations ?? []).filter((l) => l.Tier === tier)") {
		t.Errorf("serverLocationsOfTier must read sv.ServerLocations (empty when absent), got:\n%s", tiers)
	}

	dispatch := jsFunctionBody(t, body, "renderStorageField")
	for _, must := range []string{
		`if (f.key === "ingest.archiveRoot" && useLocationPicker(sv)) return renderArchiveLocationPicker(f, sv);`,
		`if (f.key === "pathMappings" && useLocationPicker(sv)) return renderCustomMappings(f, sv);`,
		`case "pathMappings":` + "\n      return renderPathMappingField(f, sv);",
	} {
		if !strings.Contains(dispatch, must) {
			t.Errorf("renderStorageField no longer contains %q", must)
		}
	}
	if strings.Count(body, "renderArchiveLocationPicker(") != 2 || strings.Count(body, "renderCustomMappings(") != 2 {
		t.Error("the location picker and the Custom mappings wrapper must only be reached through renderStorageField's useLocationPicker gate")
	}
	// The Tier-0 dropdown hides itself the same way, except in upload mode
	// with a hand-set queue path, where a switch to NAS mode needs it (#405).
	tier0 := jsFunctionBody(t, body, "renderTier0LocationField")
	if !strings.Contains(tier0, "if ((sv.UploadStream && !sv.OfflineQueuePathExplicit) || !locs.length) return null;") {
		t.Error("renderTier0LocationField must render nothing without a Tier-0 location, or in upload mode unless offline.queueDbPath is set by hand")
	}
}

// TestArchiveLocationPickerKeepsMappingEditorsInSync guards the data-loss
// path between the two pathMappings editors: "Custom mappings" saves its
// whole list, so after the picker saves it must take the returned list
// (refreshCustomMappings), and the picker re-derives its selection after
// the editor saves (refreshArchivePicker).
func TestArchiveLocationPickerKeepsMappingEditorsInSync(t *testing.T) {
	src := readFrontendJS(t)
	body := strings.ReplaceAll(string(src), "\r\n", "\n")

	picker := jsFunctionBody(t, body, "renderArchiveLocationPicker")
	for _, must := range []string{
		"app.SetArchiveMapping(input.value, Number(select.value))",
		"if (refreshCustomMappings) refreshCustomMappings(sv2);",
		"String(archiveLocationIDFor(sv) ?? \"custom\")",
	} {
		if !strings.Contains(picker, must) {
			t.Errorf("renderArchiveLocationPicker no longer contains %q", must)
		}
	}
	editor := jsFunctionBody(t, body, "renderPathMappingField")
	for _, must := range []string{"if (refreshArchivePicker) refreshArchivePicker(sv2);", "refreshCustomMappings = (sv2) => {"} {
		if !strings.Contains(editor, must) {
			t.Errorf("renderPathMappingField no longer contains %q", must)
		}
	}
	sel := jsFunctionBody(t, body, "archiveLocationIDFor")
	if !strings.Contains(sel, "normPath(l.RootPath) === normPath(mapping.containerPath)") {
		t.Error("archiveLocationIDFor must pre-select the location whose rootPath equals the archive mapping's containerPath")
	}
}

// TestPathMappingFieldComparesReturnedAgainstPayload guards a self-review
// finding on this PR: renderPathMappingField's commit() must diff the
// server's response against the FILTERED payload it actually sent, not
// against the raw (possibly still-being-typed, unfiltered) entries array.
// Comparing against entries would read a normal in-progress row --
// filtered out of payload because one side is still blank -- as always
// "changed," triggering an unconditional render() that wipes the row the
// operator is mid-typing on every blur. There is no JS test harness in
// this repo (see TestIntegrationBlockWritesSyncTimeoutKey's own doc
// comment for why this source-grep is the only mechanical check
// available); a jsdom-based manual smoke test exercising the actual
// add/edit/save sequence is the real verification for this fix.
func TestPathMappingFieldComparesReturnedAgainstPayload(t *testing.T) {
	src := readFrontendJS(t)
	body := string(src)

	if !strings.Contains(body, "JSON.stringify(returned) !== JSON.stringify(payload)") {
		t.Error("renderPathMappingField's commit() must compare the server response against payload, not against entries -- see this test's own doc comment")
	}
}

func TestTriggerSyncPostsID(t *testing.T) {
	withTempAgentDir(t)
	if _, err := sessiontoken.Generate(); err != nil {
		t.Fatal(err)
	}

	var gotBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/actions/sync" {
			t.Errorf("method/path = %s %s, want POST /api/actions/sync", r.Method, r.URL.Path)
		}
		gotBody, _ = io.ReadAll(r.Body)
		_, _ = w.Write([]byte(`{"Ran":true,"Emitted":3}`))
	}))
	defer srv.Close()
	withStatusServerAddr(t, strings.TrimPrefix(srv.URL, "http://"))

	a := newTestApp(t)
	got, err := a.TriggerSync("luminar")
	if err != nil {
		t.Fatalf("TriggerSync: %v", err)
	}
	if !strings.Contains(string(gotBody), `"id":"luminar"`) {
		t.Errorf("request body = %s, want id field", gotBody)
	}
	if !strings.Contains(got, `"Emitted":3`) {
		t.Errorf("TriggerSync() = %q, want the agent's raw response body passed through", got)
	}
}

func TestTestConnectionPostsToActionRoute(t *testing.T) {
	withTempAgentDir(t)
	if _, err := sessiontoken.Generate(); err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/actions/test-connection" {
			t.Errorf("method/path = %s %s, want POST /api/actions/test-connection", r.Method, r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"ran":true,"ok":true,"version":"1.10.0"}`))
	}))
	defer srv.Close()
	withStatusServerAddr(t, strings.TrimPrefix(srv.URL, "http://"))

	a := newTestApp(t)
	got, err := a.TestConnection()
	if err != nil {
		t.Fatalf("TestConnection: %v", err)
	}
	if !strings.Contains(got, `"version":"1.10.0"`) {
		t.Errorf("TestConnection() = %q, want the agent's raw response body passed through", got)
	}
}

func TestPairPostsToActionRoute(t *testing.T) {
	withTempAgentDir(t)
	if _, err := sessiontoken.Generate(); err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/actions/pair" {
			t.Errorf("method/path = %s %s, want POST /api/actions/pair", r.Method, r.URL.Path)
		}
		body, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(body), `"url":"branchdam://test"`) {
			t.Errorf("request body = %q, want url field", string(body))
		}
		_, _ = w.Write([]byte(`{"ok":true,"server":"http://example.com","agentId":"test-agent"}`))
	}))
	defer srv.Close()
	withStatusServerAddr(t, strings.TrimPrefix(srv.URL, "http://"))

	a := newTestApp(t)
	got, err := a.Pair("branchdam://test")
	if err != nil {
		t.Fatalf("Pair: %v", err)
	}
	if !strings.Contains(got, `"ok":true`) || !strings.Contains(got, `"server":"http://example.com"`) {
		t.Errorf("Pair() = %q, want the agent's raw response body passed through", got)
	}
}

func TestPairDeepLinkMarksSourceAndAcceptsPending(t *testing.T) {
	withTempAgentDir(t)
	if _, err := sessiontoken.Generate(); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(body), `"source":"deeplink"`) {
			t.Errorf("request body = %q, want source deeplink", string(body))
		}
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"ok":true,"pending":true,"server":"http://example.com","agentId":"a"}`))
	}))
	defer srv.Close()
	withStatusServerAddr(t, strings.TrimPrefix(srv.URL, "http://"))

	got, err := newTestApp(t).PairDeepLink("branchdam://test")
	if err != nil {
		t.Fatalf("PairDeepLink: %v", err)
	}
	if !strings.Contains(got, `"pending":true`) {
		t.Errorf("PairDeepLink() = %q, want the 202 body passed through", got)
	}
}

func TestHandleOpenURLShowsDialogWhenTrayUnreachable(t *testing.T) {
	withTempAgentDir(t) // no session token: the tray isn't running
	withStatusServerAddr(t, "127.0.0.1:1")
	var msg string
	orig := messageDialogFunc
	messageDialogFunc = func(_ context.Context, opts wailsruntime.MessageDialogOptions) (string, error) {
		msg = opts.Message
		return "", nil
	}
	t.Cleanup(func() { messageDialogFunc = orig })
	a := newTestApp(t)
	a.ctx = context.Background()

	a.HandleOpenURL("branchdam://?server=https%3A%2F%2Fdam.example.com&key=01234567890123456789012345678901&agent=dev-x")

	if !strings.Contains(msg, "start the tray app first") {
		t.Errorf("dialog message = %q, want a start-the-tray hint", msg)
	}
	if strings.Contains(msg, "01234567890123456789012345678901") {
		t.Error("dialog leaks the API key")
	}
}

func TestCheckForUpdatePostsToActionRoute(t *testing.T) {
	withTempAgentDir(t)
	if _, err := sessiontoken.Generate(); err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/actions/check-update" {
			t.Errorf("method/path = %s %s, want POST /api/actions/check-update", r.Method, r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"ran":true,"status":{"UpdateFound":true,"LatestVersion":"1.12.0"}}`))
	}))
	defer srv.Close()
	withStatusServerAddr(t, strings.TrimPrefix(srv.URL, "http://"))

	a := newTestApp(t)
	got, err := a.CheckForUpdate()
	if err != nil {
		t.Fatalf("CheckForUpdate: %v", err)
	}
	if !strings.Contains(got, `"LatestVersion":"1.12.0"`) {
		t.Errorf("CheckForUpdate() = %q, want the agent's raw response body passed through", got)
	}
}

func TestApplyUpdatePostsToActionRoute(t *testing.T) {
	withTempAgentDir(t)
	if _, err := sessiontoken.Generate(); err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/actions/apply-update" {
			t.Errorf("method/path = %s %s, want POST /api/actions/apply-update", r.Method, r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"started":true,"status":{"Phase":"downloading"}}`))
	}))
	defer srv.Close()
	withStatusServerAddr(t, strings.TrimPrefix(srv.URL, "http://"))

	a := newTestApp(t)
	got, err := a.ApplyUpdate()
	if err != nil {
		t.Fatalf("ApplyUpdate: %v", err)
	}
	if !strings.Contains(got, `"started":true`) {
		t.Errorf("ApplyUpdate() = %q, want started=true response", got)
	}
}

func TestTriggerHookInstallPostsID(t *testing.T) {
	withTempAgentDir(t)
	if _, err := sessiontoken.Generate(); err != nil {
		t.Fatal(err)
	}

	var gotBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/actions/hook-install" {
			t.Errorf("method/path = %s %s, want POST /api/actions/hook-install", r.Method, r.URL.Path)
		}
		gotBody, _ = io.ReadAll(r.Body)
		_, _ = w.Write([]byte(`{"Installed":true}`))
	}))
	defer srv.Close()
	withStatusServerAddr(t, strings.TrimPrefix(srv.URL, "http://"))

	a := newTestApp(t)
	got, err := a.TriggerHookInstall("resolve")
	if err != nil {
		t.Fatalf("TriggerHookInstall: %v", err)
	}
	if !strings.Contains(string(gotBody), `"id":"resolve"`) {
		t.Errorf("request body = %s, want id field", gotBody)
	}
	if !strings.Contains(got, `"Installed":true`) {
		t.Errorf("TriggerHookInstall() = %q, want the agent's raw response body passed through", got)
	}
}

func TestRevealHookPostsIDAndReturnsNilOnSuccess(t *testing.T) {
	withTempAgentDir(t)
	if _, err := sessiontoken.Generate(); err != nil {
		t.Fatal(err)
	}

	var gotBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/actions/hook-reveal" {
			t.Errorf("method/path = %s %s, want POST /api/actions/hook-reveal", r.Method, r.URL.Path)
		}
		gotBody, _ = io.ReadAll(r.Body)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	withStatusServerAddr(t, strings.TrimPrefix(srv.URL, "http://"))

	a := newTestApp(t)
	if err := a.RevealHook("resolve"); err != nil {
		t.Fatalf("RevealHook: %v", err)
	}
	if !strings.Contains(string(gotBody), `"id":"resolve"`) {
		t.Errorf("request body = %s, want id field", gotBody)
	}
}

func TestRevealHookSurfacesAgentErrField(t *testing.T) {
	withTempAgentDir(t)
	if _, err := sessiontoken.Generate(); err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"err":"no Scripts folder found"}`))
	}))
	defer srv.Close()
	withStatusServerAddr(t, strings.TrimPrefix(srv.URL, "http://"))

	a := newTestApp(t)
	err := a.RevealHook("resolve")
	if err == nil || !strings.Contains(err.Error(), "no Scripts folder found") {
		t.Errorf("RevealHook() error = %v, want it to surface the agent's err field", err)
	}
}

func TestPickFilesBeforeStartupErrors(t *testing.T) {
	a := NewApp() // Startup never called -- a.ctx stays nil
	if _, err := a.PickFiles("Pick files"); err == nil {
		t.Fatal("PickFiles succeeded with a nil ctx, want an error")
	}
}

func TestPickDirectoryBeforeStartupErrors(t *testing.T) {
	a := NewApp() // Startup never called -- a.ctx stays nil
	if _, err := a.PickDirectory("Pick a folder"); err == nil {
		t.Fatal("PickDirectory succeeded with a nil ctx, want an error")
	}
}

func TestPickFileBeforeStartupErrors(t *testing.T) {
	a := NewApp() // Startup never called -- a.ctx stays nil
	if _, err := a.PickFile("Pick a file", []string{"*.json"}); err == nil {
		t.Fatal("PickFile succeeded with a nil ctx, want an error")
	}
}

// TestIntegrationBlockWritesSyncTimeoutKey guards frontend/dist/app.js's
// Sync timeout field, the one config value the tray's own per-integration
// submenu (internal/tray/integrationsmenu.go) used to own exclusively and
// that this window's renderIntegrationBlock had to gain before that
// submenu could be deleted without losing functionality.
//
// There is no JS test harness in this repo -- no package.json, no
// bundler -- and frontend/dist/app.js is a committed artifact, not
// generated at build time. This Go-reads-a-non-Go-file guard is the only
// mechanical check available, the same precedent
// internal/selfupdate/release_workflow_contract_test.go sets by parsing
// release-binaries.yml directly rather than trusting a comment. It only
// runs on this package's own windows/darwin-tagged test jobs, never on
// the Linux required check.
func TestIntegrationBlockWritesSyncTimeoutKey(t *testing.T) {
	src := readFrontendJS(t)
	body := string(src)

	if !strings.Contains(body, "Sync timeout") {
		t.Error(`frontend/dist/app.js no longer renders a "Sync timeout" field`)
	}
	// Must match the exact source form the adjacent "Sync every" field
	// uses (a JS template literal), not string concatenation -- both must
	// write to the identical config.yaml key
	// internal/tray/integrationsmenu.go's integrationKey and
	// cmd/branchdam-agent/integrations.go's IntegrationBuilder.ConfigKey
	// independently derive on the agent side.
	if !strings.Contains(body, "`integrations.${iv.ID}.timeoutSecs`") {
		t.Error("frontend/dist/app.js's Sync timeout field doesn't write the `integrations.${iv.ID}.timeoutSecs` key")
	}
	// The UX rethink moved renderIntegrationBlock's loop into the
	// "Integration settings" config section (index.html's own <h2> now
	// supplies that heading) and deleted the bare <h3>Integrations</h3>
	// renderSettingsForm used to prepend -- two identically-worded
	// headings one below the other would have been worse than the
	// duplicate-tray-menu bug this whole rethink started from.
	if strings.Contains(body, `h3.textContent = "Integrations"`) {
		t.Error("frontend/dist/app.js still renders a bare <h3>Integrations</h3> above the integration blocks -- the section <h2> now supplies that heading")
	}
}

// TestIntegrationBlockRendersFriendlyTitle guards issue #221: the Settings
// form's per-integration heading must render iv.Title ("Luminar Neo",
// "DaVinci Resolve"), falling back to the raw iv.ID only when Title is
// empty -- the same iv.Title || iv.ID pattern renderIntegrations/
// renderHooks already use for the live-status side of this same window.
// tray.IntegrationView carries no json: struct tags (see that type's own
// doc comment), so this is the only guard on the fallback itself: a Go
// test asserting the Go struct field is non-empty would prove nothing
// about what the JS actually does with it.
func TestIntegrationBlockRendersFriendlyTitle(t *testing.T) {
	src := readFrontendJS(t)
	body := string(src)

	if !strings.Contains(body, "h3.textContent = iv.Title || iv.ID;") {
		t.Error("frontend/dist/app.js's renderIntegrationBlock no longer renders iv.Title || iv.ID for its <h3> heading")
	}
}

// TestIntegrationBlockHidesDetailWhenDisabled guards the enabled-gating
// added on this PR: Dry run/Catalog path/Path rewrites/Sync interval/Sync
// timeout are all noise for an integration that isn't running, so they're
// wrapped in one .integration-detail element toggled via `hidden` rather
// than rebuilt -- see that element's own doc comment in app.js for why a
// rebuild-in-place would be wrong (it would have to re-derive visibility
// from the checkbox's POST-revert state, which onSaved already handles in
// exactly one place). There is no JS test harness in this repo (see
// TestIntegrationBlockWritesSyncTimeoutKey's own doc comment for why this
// source-grep is the only mechanical check available); a jsdom-based
// manual smoke test exercising the actual enable/disable/reject sequence
// is the real verification for this behavior.
func TestIntegrationBlockHidesDetailWhenDisabled(t *testing.T) {
	src := readFrontendJS(t)
	body := string(src)

	if !strings.Contains(body, `detail.className = "integration-detail"`) {
		t.Error("frontend/dist/app.js's renderIntegrationBlock no longer wraps its detail fields in an .integration-detail element")
	}
	if !strings.Contains(body, "detail.hidden = !iv.Enabled;") {
		t.Error("frontend/dist/app.js's renderIntegrationBlock no longer hides .integration-detail for a disabled integration at initial render")
	}
	if !strings.Contains(body, "detail.hidden = !checked;") {
		t.Error("frontend/dist/app.js's Enabled checkbox no longer toggles .integration-detail's visibility on save")
	}
}

// TestNavItemsAndPanelsCorrespond guards the nav/panel wiring itself: every
// nav button's data-panel must name a panel that actually exists, and every
// panel must be reachable from some nav button -- either failure mode is
// silent in the running window (a dead click, or permanently hidden
// content), so this is checked mechanically instead. Depends on the same
// attribute-order convention index.html documents: "class" before
// "data-panel" on nav buttons, "class" before "id" on panels.
func TestNavItemsAndPanelsCorrespond(t *testing.T) {
	src, err := os.ReadFile("frontend/dist/index.html")
	if err != nil {
		t.Fatal(err)
	}
	body := string(src)

	navRe := regexp.MustCompile(`class="nav-item[^"]*"\s+data-panel="([^"]+)"`)
	panelRe := regexp.MustCompile(`class="panel[^"]*"\s+id="([^"]+)"`)

	navIDs := map[string]int{}
	for _, m := range navRe.FindAllStringSubmatch(body, -1) {
		navIDs[m[1]]++
	}
	panelIDs := map[string]int{}
	for _, m := range panelRe.FindAllStringSubmatch(body, -1) {
		panelIDs[m[1]]++
	}

	if len(navIDs) == 0 {
		t.Fatal("no nav buttons found -- regex or markup drifted")
	}
	if len(panelIDs) == 0 {
		t.Fatal("no panels found -- regex or markup drifted")
	}

	for id, n := range navIDs {
		if n > 1 {
			t.Errorf("nav button targeting %q appears %d times, want 1", id, n)
		}
		if panelIDs[id] == 0 {
			t.Errorf("nav button targets %q, but no panel with that id exists", id)
		}
	}
	for id, n := range panelIDs {
		if n > 1 {
			t.Errorf("panel %q appears %d times, want 1", id, n)
		}
		if navIDs[id] == 0 {
			t.Errorf("panel %q exists but no nav button targets it -- unreachable content", id)
		}
	}
}

// TestExactlyOneDefaultPanel pins the operator's own decision: the window
// always opens on the Overview panel (moved here from Server -- Overview's
// own setup checklist is now where a first-run operator gets steered
// through configuration, one step at a time, rather than landing directly
// on the Server form with no context), with no persistence of the
// last-viewed category across reopens (simpler, and keeps steering a
// first-run operator back to setup rather than wherever they last
// clicked). Exactly one panel/nav-item may start "active", and it must be
// panel-overview -- two active panels would show overlapping content, zero
// would show a blank content pane, and the wrong one would silently
// contradict this decision on every window open.
func TestExactlyOneDefaultPanel(t *testing.T) {
	src, err := os.ReadFile("frontend/dist/index.html")
	if err != nil {
		t.Fatal(err)
	}
	body := string(src)

	if n := strings.Count(body, `class="panel active"`); n != 1 {
		t.Errorf(`got %d occurrences of class="panel active", want exactly 1`, n)
	}
	if n := strings.Count(body, `class="nav-item active"`); n != 1 {
		t.Errorf(`got %d occurrences of class="nav-item active", want exactly 1`, n)
	}

	activePanelRe := regexp.MustCompile(`class="panel active"\s+id="([^"]+)"`)
	m := activePanelRe.FindStringSubmatch(body)
	if m == nil {
		t.Fatal(`no panel matches class="panel active" id="..."`)
	}
	if m[1] != "panel-overview" {
		t.Errorf("default active panel is %q, want %q", m[1], "panel-overview")
	}

	activeNavRe := regexp.MustCompile(`class="nav-item active"\s+data-panel="([^"]+)"`)
	nm := activeNavRe.FindStringSubmatch(body)
	if nm == nil {
		t.Fatal(`no nav button matches class="nav-item active" data-panel="..."`)
	}
	if nm[1] != m[1] {
		t.Errorf("active nav button targets %q, but active panel is %q -- they must agree", nm[1], m[1])
	}
}

// TestInactivePanelsAreHiddenByCSS guards the one CSS rule the whole nav
// depends on: without it, every panel renders simultaneously (back to the
// original one-long-page layout) and clicking a nav item does nothing
// visible -- a silent no-op, not an error, which is why this is pinned
// mechanically rather than left to a human noticing.
func TestInactivePanelsAreHiddenByCSS(t *testing.T) {
	src, err := os.ReadFile("frontend/dist/style.css")
	if err != nil {
		t.Fatal(err)
	}
	body := strings.Join(strings.Fields(string(src)), "")

	if !strings.Contains(body, ".panel{display:none") {
		t.Error(`style.css missing ".panel { display: none }" -- panels are not hidden by default`)
	}
	if !strings.Contains(body, ".panel.active{display:") {
		t.Error(`style.css missing ".panel.active { display: ... }" -- the active panel has no override to become visible`)
	}
}

// TestRenderIntegrationsConsultsEnabledByID guards the live-status half of
// this PR's enabled-gating: a disabled integration's row must not appear
// under Integrations status either, not just in its own settings detail
// block. enabledByID is a module-level Map, not part of the once-only
// settings snapshot, precisely so render(view) -- gated by
// TestStatusPollNeverRebuildsSettingsContainers in app_status_test.go against ever
// touching a "-config" container or calling renderSettingsForm -- can
// still consult it without violating that separation.
func TestRenderIntegrationsConsultsEnabledByID(t *testing.T) {
	src := readFrontendJS(t)
	body := string(src)

	start := strings.Index(body, "function renderIntegrations(status) {")
	if start == -1 {
		t.Fatal("app.js: could not find `function renderIntegrations(status) {`")
	}
	end := strings.Index(body[start:], "\nfunction ")
	if end == -1 {
		t.Fatal("app.js: could not find the end of renderIntegrations")
	}
	fnBody := body[start : start+end]

	if !strings.Contains(fnBody, "enabledByID.get(i.ID) !== false") {
		t.Error("renderIntegrations no longer filters out a disabled integration's live-status row")
	}
	if strings.Contains(fnBody, "-config") {
		t.Error("renderIntegrations must never reference a \"-config\" container -- it runs inside render(view)'s poll-only call graph")
	}
}

// TestSetupBannerContainerIsNotASettingsContainer pins the id convention
// TestStatusPollNeverRebuildsSettingsContainers enforces on app.js's own
// render() body: #setup-banner is rebuilt by every 5s poll (it renders
// Status.missingFields, which can change the moment an operator fixes a
// field), so its id must never end in "-config" -- that suffix is reserved
// for the five containers loadSettings() owns exclusively.
func TestSetupBannerContainerIsNotASettingsContainer(t *testing.T) {
	src, err := os.ReadFile("frontend/dist/index.html")
	if err != nil {
		t.Fatal(err)
	}
	body := string(src)
	if !strings.Contains(body, `id="setup-banner"`) {
		t.Fatal("index.html missing #setup-banner")
	}
	if strings.Contains(body, `id="setup-banner-config"`) {
		t.Error("#setup-banner must not be a \"-config\" container -- it is rebuilt on every status poll, not loaded once by loadSettings()")
	}
}

// TestOverviewIsPollRenderedNotSettings guards the Overview panel's own
// split of the same invariant TestStatusPollNeverRebuildsSettingsContainers
// pins for every other panel: renderOverview reads status+settings (both
// already part of the poll's own StatusJSON response) and must NEVER touch
// a "-config" container or call renderSettingsForm -- an operator's
// mid-typing settings edit must survive a poll tick regardless of which
// panel it landed a checklist "Go to" button on. #overview-setup/
// #overview-health themselves must not end in "-config" for the same
// reason #setup-banner's own dedicated test gives.
func TestOverviewIsPollRenderedNotSettings(t *testing.T) {
	html, err := os.ReadFile("frontend/dist/index.html")
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"overview-setup", "overview-health"} {
		needle := `id="` + id + `"`
		if !strings.Contains(string(html), needle) {
			t.Fatalf("index.html missing %s", needle)
		}
		if strings.Contains(string(html), `id="`+id+`-config"`) {
			t.Errorf("%s must not be a \"-config\" container -- it is rebuilt on every status poll, not loaded once by loadSettings()", id)
		}
	}

	src := readFrontendJS(t)
	body := string(src)

	renderStart := strings.Index(body, "function render(view) {")
	renderEnd := strings.Index(body[renderStart:], "\nfunction showError(")
	if renderStart == -1 || renderEnd == -1 {
		t.Fatal("app.js: could not extract render(view)")
	}
	if !strings.Contains(body[renderStart:renderStart+renderEnd], "renderOverview(") {
		t.Error("render(view) must call renderOverview so the Overview panel refreshes on every status poll")
	}

	start := strings.Index(body, "function renderOverview(status, settings) {")
	if start == -1 {
		t.Fatal("app.js: could not find `function renderOverview(status, settings) {`")
	}
	end := strings.Index(body[start:], "\n// uiVersion")
	if end == -1 {
		t.Fatal("app.js: could not find the end of renderOverview (expected the `// uiVersion` comment to follow it)")
	}
	overviewBody := body[start : start+end]
	for _, bad := range []string{"-config", "renderSettingsForm", "loadSettings"} {
		if strings.Contains(overviewBody, bad) {
			t.Errorf("renderOverview must never reference %q -- it runs inside render(view)'s poll-only call graph", bad)
		}
	}
}

// TestPairingDoesNotUseWindowPrompt guards against reintroducing the
// window.prompt() call this file used to make for "Pair with server":
// Wails v2's macOS WKWebView (WailsContext.m) implements no WKUIDelegate
// runJavaScriptTextInputPanel... method, so window.prompt() silently
// returns null there and the button did nothing on macOS specifically --
// a platform-only failure a Linux/Windows dev session would never catch by
// hand, which is exactly why it's pinned mechanically here instead.
func TestPairingDoesNotUseWindowPrompt(t *testing.T) {
	src := readFrontendJS(t)
	body := string(src)

	if strings.Contains(body, "window.prompt(") {
		t.Error("app.js must not call window.prompt() -- Wails' macOS WKWebView has no JS prompt() delegate, so it silently no-ops there; use the inline pairing-row control instead")
	}
	if !strings.Contains(body, "function renderPairingRow(status) {") {
		t.Error("app.js no longer defines renderPairingRow -- the inline 'Pair with server' control this test guards seems to have been removed")
	}
}

// TestDrainAndPruneOutliveTheShortTimeout: a whole drain/prune pass can
// take far longer than httpTimeout, so those two bindings use passClient.
func TestDrainAndPruneOutliveTheShortTimeout(t *testing.T) {
	a := NewApp()
	if a.passClient == nil || a.passClient.Timeout <= a.client.Timeout {
		t.Fatalf("passClient timeout = %v, want longer than client's %v", a.passClient.Timeout, a.client.Timeout)
	}
	if a.passClient.Timeout <= 2*time.Minute {
		t.Errorf("passClient timeout %v must exceed the agent's own 2m pass bound", a.passClient.Timeout)
	}
}

func TestRetryFailedRowRequiresNodeUUID(t *testing.T) {
	if _, err := NewApp().RetryFailedRow(""); err == nil {
		t.Error("RetryFailedRow(\"\") succeeded; an empty id must never reach the agent (it would not mean \"all\")")
	}
}

// TestIngestRendersQueuedCount guards frontend/dist/app.js showing the
// queued-for-upload count (IngestSummary.Queued, json "queued") in both the
// ingest panel and the dashboard tile -- app.js is a committed artifact with
// no JS test harness, so this is the mechanical check.
func TestIngestRendersQueuedCount(t *testing.T) {
	src := readFrontendJS(t)
	body := string(src)
	for _, want := range []string{"last.queued", "li.queued", "queued for upload"} {
		if !strings.Contains(body, want) {
			t.Errorf("frontend/dist/app.js no longer renders %q", want)
		}
	}
}

// TestPruneEnableRequiresConfirmation pins issue #408's rule for the
// Advanced section: ticking "Prune verified local mirrors" (prune.enabled)
// asks first, through the native dialog, stating the effective
// minAgeHours and that verified local mirrors are deleted -- and a
// cancelled confirmation never reaches SetSetting. The setter itself has
// no confirmation, so this frontend gate is the only one. There is no JS
// test harness in this repo (see TestIntegrationBlockWritesSyncTimeoutKey),
// so this checks the wiring in the source: the descriptor carries the
// confirm hook, renderCheckboxField awaits it before saveSetting and
// returns on a refusal, and confirmPruneEnable asks unconditionally (not
// through confirmDestructive, which tray.confirmDestructive can switch
// off) with the fresh effective hours in the message.
func TestPruneEnableRequiresConfirmation(t *testing.T) {
	src := readFrontendJS(t)
	// A Windows checkout (core.autocrlf) has CRLF line endings; the
	// "\n}\n" function terminator below needs LF.
	body := strings.ReplaceAll(string(src), "\r\n", "\n")

	descRe := regexp.MustCompile(`key: "prune\.enabled",[^}]*?confirm: confirmPruneEnable,`)
	if !descRe.MatchString(body) {
		t.Error(`ADVANCED_GROUPS' prune.enabled descriptor must carry confirm: confirmPruneEnable`)
	}

	start := strings.Index(body, "function renderCheckboxField(")
	if start == -1 {
		t.Fatal("app.js: could not find `function renderCheckboxField(`")
	}
	end := strings.Index(body[start:], "\nfunction ")
	if end == -1 {
		t.Fatal("app.js: could not find the end of renderCheckboxField")
	}
	cb := body[start : start+end]
	confirmIdx := strings.Index(cb, "if (f.confirm && input.checked && !(await f.confirm())) {")
	saveIdx := strings.Index(cb, "await saveSetting(f.key, input.checked, status)")
	if confirmIdx == -1 || saveIdx == -1 || confirmIdx > saveIdx {
		t.Fatal("renderCheckboxField must await f.confirm() for a newly ticked box before saveSetting")
	}
	refusal := cb[confirmIdx:saveIdx]
	if !strings.Contains(refusal, "input.checked = previous;") || !strings.Contains(refusal, "return;") {
		t.Error("a refused confirmation must revert the checkbox and return without saving")
	}

	start = strings.Index(body, "async function confirmPruneEnable(")
	if start == -1 {
		t.Fatal("app.js: could not find `async function confirmPruneEnable(`")
	}
	end = strings.Index(body[start:], "\n}\n")
	if end == -1 {
		t.Fatal("app.js: could not find the end of confirmPruneEnable")
	}
	fn := body[start : start+end]
	waitIdx := strings.Index(fn, "await Promise.allSettled([...pendingSaves]);")
	readIdx := strings.Index(fn, "app.SettingsJSON()")
	if waitIdx == -1 || readIdx == -1 || waitIdx > readIdx {
		t.Error("confirmPruneEnable must wait for in-flight saves (pendingSaves) before reading minAgeHours")
	}
	for _, want := range []string{"app.SettingsJSON()", "sv.PruneMinAgeHoursEffective", "app.ConfirmAction(", "${hours} hours", "verified local mirrors", "return false;"} {
		if !strings.Contains(fn, want) {
			t.Errorf("confirmPruneEnable must contain %q", want)
		}
	}
	if strings.Contains(fn, "confirmDestructive(") || strings.Contains(fn, "ConfirmDestructive") {
		t.Error("confirmPruneEnable must ask regardless of tray.confirmDestructive")
	}
}

// TestTextListTrimsBeforeSeen pins renderTextListField's rule that seen
// holds exactly what is saved: commit() trims values before recording them
// as seen, and a row's change handler stores the trimmed input. Otherwise
// a row typed as " CARD " is saved trimmed, read back as "CARD", missing
// from seen, and re-added by mergeUnseen as a duplicate. Like
// TestPruneEnableRequiresConfirmation this checks the source wiring, since
// there is no JS test harness in this repo.
func TestTextListTrimsBeforeSeen(t *testing.T) {
	src := readFrontendJS(t)
	body := strings.ReplaceAll(string(src), "\r\n", "\n")

	start := strings.Index(body, "function renderTextListField(")
	if start == -1 {
		t.Fatal("app.js: could not find `function renderTextListField(`")
	}
	end := strings.Index(body[start:], "\n}\n")
	if end == -1 {
		t.Fatal("app.js: could not find the end of renderTextListField")
	}
	fn := body[start : start+end]

	cStart := strings.Index(fn, "function commit() {")
	if cStart == -1 {
		t.Fatal("renderTextListField: could not find `function commit() {`")
	}
	cEnd := strings.Index(fn[cStart:], "\n  }\n")
	if cEnd == -1 {
		t.Fatal("renderTextListField: could not find the end of commit()")
	}
	commit := fn[cStart : cStart+cEnd]
	trimIdx := strings.Index(commit, "values = values.map((v) => v.trim());")
	seenIdx := strings.Index(commit, "for (const v of values) seen.add(v);")
	if trimIdx == -1 || seenIdx == -1 || trimIdx > seenIdx {
		t.Error("commit() must trim values before adding them to seen")
	}

	if !strings.Contains(fn, "values[i] = input.value.trim();") {
		t.Error("a row's change handler must store the trimmed input value")
	}
}

// TestStorageArchiveMethodRadio pins issue #405's Storage panel by string
// scan (no JS runtime in this test suite): the Archive method radio writes
// ingest.uploadStream with both labels, exactly the archive folder and
// path mappings are NAS-only and skipped in upload mode, and the old
// archive-folder note that read like a server setting is gone.
func TestStorageArchiveMethodRadio(t *testing.T) {
	src := readFrontendJS(t)
	body := string(src)

	for _, want := range []string{
		`"Upload to server (recommended)"`,
		`"Copy to a mounted NAS folder"`,
		`saveSetting("ingest.uploadStream", value, status,`,
		`if (f.nasOnly && sv.UploadStream) continue;`,
		`"Mounted NAS folder that receives the archive copy. Only used in NAS mode."`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("app.js missing %s", want)
		}
	}
	if strings.Contains(body, "config.yaml's ingest.uploadStream") {
		t.Error("app.js still carries the old archive-folder note pointing at config.yaml's ingest.uploadStream")
	}

	start := strings.Index(body, "const STORAGE_NAMING_FIELDS = [")
	end := strings.Index(body[start:], "\n];")
	if start < 0 || end < 0 {
		t.Fatal("STORAGE_NAMING_FIELDS not found")
	}
	var nasOnly []string
	for _, entry := range strings.Split(body[start:start+end], "\n  {")[1:] {
		if !strings.Contains(entry, "nasOnly: true") {
			continue
		}
		k := strings.Index(entry, `key: "`)
		if k < 0 {
			t.Fatalf("nasOnly entry without a key: %s", entry)
		}
		rest := entry[k+len(`key: "`):]
		nasOnly = append(nasOnly, rest[:strings.Index(rest, `"`)])
	}
	if want := []string{"ingest.archiveRoot", "pathMappings"}; strings.Join(nasOnly, ",") != strings.Join(want, ",") {
		t.Errorf("nasOnly fields = %v, want %v", nasOnly, want)
	}
}

func TestChooseImportModeResponses(t *testing.T) {
	orig := messageDialogFunc
	t.Cleanup(func() { messageDialogFunc = orig })

	var got wailsruntime.MessageDialogOptions
	for _, tc := range []struct{ ret, want string }{
		{importCopyLabel, ImportModeCopy},
		{importInPlaceLabel, ImportModeInPlace},
		{"Yes", ImportModeCopy},
		{"No", ImportModeInPlace},
		{"", ImportModeCopy},
	} {
		messageDialogFunc = func(_ context.Context, o wailsruntime.MessageDialogOptions) (string, error) {
			got = o
			return tc.ret, nil
		}
		mode, err := newTestApp(t).ChooseImportMode("/Users/me/Shoot")
		if err != nil || mode != tc.want {
			t.Errorf("dialog %q: ChooseImportMode = %q, %v; want %q", tc.ret, mode, err, tc.want)
		}
	}
	if got.Type != wailsruntime.QuestionDialog || got.DefaultButton != importCopyLabel || len(got.Buttons) != 2 {
		t.Errorf("dialog options = %+v, want a question defaulting to the copy", got)
	}
	// Windows shows only Yes/No, so the message itself must say what each does.
	for _, want := range []string{"Shoot", "Yes: " + importCopyLabel, "No: " + importInPlaceLabel} {
		if !strings.Contains(got.Message, want) {
			t.Errorf("dialog message %q lacks %q", got.Message, want)
		}
	}
}

func TestAgentRequestWithBoundsResponseSize(t *testing.T) {
	for _, tc := range []struct {
		name    string
		size    int
		wantErr bool
	}{
		{"exactly the limit", maxAgentResponseBytes, false},
		{"over the limit", maxAgentResponseBytes + 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withTempAgentDir(t)
			if _, err := sessiontoken.Generate(); err != nil {
				t.Fatal(err)
			}

			// A JSON string of exactly tc.size bytes, quotes included.
			body := `"` + strings.Repeat("a", tc.size-2) + `"`
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, body)
			}))
			defer srv.Close()
			withStatusServerAddr(t, strings.TrimPrefix(srv.URL, "http://"))

			a := newTestApp(t)
			got, err := a.agentRequestWith(a.client, http.MethodGet, "/api/status", nil)
			if tc.wantErr {
				if err == nil || !strings.Contains(err.Error(), "response is too large") {
					t.Fatalf("err = %v, want a response-too-large error", err)
				}
				if got != nil {
					t.Errorf("got %d bytes alongside the error, want none", len(got))
				}
				return
			}
			if err != nil {
				t.Fatalf("agentRequestWith: %v", err)
			}
			if len(got) != tc.size {
				t.Errorf("got %d bytes, want %d", len(got), tc.size)
			}
		})
	}
}
