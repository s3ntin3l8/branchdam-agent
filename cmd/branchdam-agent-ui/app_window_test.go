//go:build windows || darwin

package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"

	wailsruntime "github.com/wailsapp/wails/v2/pkg/runtime"

	"github.com/s3ntin3l8/branchdam-agent/internal/sessiontoken"
)

func TestConfirmApplyUpdateUsesNativeQuestionDialog(t *testing.T) {
	orig := messageDialogFunc
	t.Cleanup(func() { messageDialogFunc = orig })
	var got wailsruntime.MessageDialogOptions
	messageDialogFunc = func(_ context.Context, options wailsruntime.MessageDialogOptions) (string, error) {
		got = options
		return "Install and restart", nil
	}

	a := newTestApp(t)
	confirmed, err := a.ConfirmApplyUpdate("1.14.1")
	if err != nil {
		t.Fatalf("ConfirmApplyUpdate: %v", err)
	}
	if !confirmed {
		t.Fatal("confirmed = false, want true for the install button")
	}
	if got.Type != wailsruntime.QuestionDialog || got.Title != "Confirm install and restart" {
		t.Errorf("dialog type/title = %q/%q, want question/confirm title", got.Type, got.Title)
	}
	if got.Message == "" || !strings.Contains(got.Message, "1.14.1") {
		t.Errorf("dialog message = %q, want release version", got.Message)
	}
	if !strings.Contains(strings.Join(got.Buttons, ","), "Install and restart") {
		t.Errorf("dialog buttons = %v, want install action", got.Buttons)
	}
}

func TestConfirmApplyUpdateResponses(t *testing.T) {
	orig := messageDialogFunc
	t.Cleanup(func() { messageDialogFunc = orig })

	tests := []struct {
		name      string
		dialogRet string
		dialogErr error
		want      bool
		wantErr   bool
	}{
		{name: "macOS custom button", dialogRet: "Install and restart", want: true},
		{name: "Windows MB_YESNO Yes", dialogRet: "Yes", want: true},
		{name: "Windows MB_YESNO uppercase", dialogRet: "YES", want: true},
		{name: "Windows MB_YESNO whitespace", dialogRet: " yes ", want: true},
		{name: "Win32 MB_OK", dialogRet: "Ok", want: true},
		{name: "macOS Cancel", dialogRet: "Cancel", want: false},
		{name: "Windows MB_YESNO No", dialogRet: "No", want: false},
		{name: "Empty response", dialogRet: "", want: false},
		{name: "Dialog error", dialogErr: errors.New("dialog failed"), wantErr: true},
	}

	a := newTestApp(t)
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			messageDialogFunc = func(_ context.Context, _ wailsruntime.MessageDialogOptions) (string, error) {
				return tc.dialogRet, tc.dialogErr
			}
			got, err := a.ConfirmApplyUpdate("1.16.1")
			if (err != nil) != tc.wantErr {
				t.Fatalf("ConfirmApplyUpdate err = %v, wantErr %v", err, tc.wantErr)
			}
			if got != tc.want {
				t.Errorf("ConfirmApplyUpdate = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestCategoryPanelsGroupSettingsWithTheirStatus is the nav-pane-era
// successor to the tray/window UX rethink's original
// TestSettingsSectionsPrecedeLiveSections: that test's premise -- one global
// "every config section before every live-status section" ordering -- died
// the moment settings and status paired up per category (the operator's own
// request: "setting and status should go together for their corresponding
// sections"). The underlying concern it existed for survives in a form that
// fits the new structure instead: within EACH panel, that panel's own
// settings subsection must still precede its own live-status subsection(s),
// so configuring a category is always the first thing an operator sees
// inside it, never buried below status that can't populate until
// configuration is done.
func TestCategoryPanelsGroupSettingsWithTheirStatus(t *testing.T) {
	src, err := os.ReadFile("frontend/dist/index.html")
	if err != nil {
		t.Fatal(err)
	}
	body := string(src)

	// panel-overview is deliberately excluded: it has no "-config" settings
	// container of its own (renderOverview reads status+settings directly,
	// never renderSettingsForm -- see TestOverviewIsPollRenderedNotSettings),
	// so it doesn't fit this test's settings-then-status premise at all. It
	// sits before panel-server in index.html, which doesn't disturb the span
	// computation below since each category's span still runs from its own
	// panel's start to the NEXT category's start (or </main> for the last).
	categories := []struct {
		panel  string
		config string
		live   []string
	}{
		{"panel-server", "settings-server-config", []string{"server-body"}},
		{"panel-storage", "settings-storage-config", []string{"ingest-body", "queue-body"}},
		{"panel-integrations", "settings-integrations-config", []string{"integrations-body", "hooks-body"}},
		{"panel-behavior", "settings-behavior-config", nil},
		{"panel-selfupdate", "settings-selfupdate-config", []string{"selfupdate-body"}},
		{"panel-advanced", "settings-advanced-config", nil},
	}

	mainEnd := strings.Index(body, "</main>")
	if mainEnd == -1 {
		t.Fatal(`index.html missing "</main>" -- can't bound the last panel's span`)
	}

	// uniqueIndex is strings.Index plus a uniqueness check: a bare
	// strings.Index only ever finds the FIRST occurrence, silently matching
	// what getElementById itself would resolve to if an id were
	// accidentally duplicated elsewhere in the file -- the same
	// silent-wrong-behavior class every other test in this file exists to
	// catch, not a hardening this one gets to skip (Hermes review finding
	// on this PR).
	uniqueIndex := func(id string) int {
		needle := `id="` + id + `"`
		if n := strings.Count(body, needle); n != 1 {
			t.Fatalf("index.html has %d occurrences of %s, want exactly 1", n, needle)
		}
		return strings.Index(body, needle)
	}

	for i, c := range categories {
		start := uniqueIndex(c.panel)
		end := mainEnd
		if i+1 < len(categories) {
			end = uniqueIndex(categories[i+1].panel)
		}
		if start >= end {
			t.Fatalf("panel %q's span is empty or inverted (start=%d, end=%d)", c.panel, start, end)
		}

		configIdx := uniqueIndex(c.config)
		if configIdx < start || configIdx >= end {
			t.Errorf("config container %q (byte %d) is outside panel %q's span [%d, %d)", c.config, configIdx, c.panel, start, end)
		}

		for _, liveID := range c.live {
			liveIdx := uniqueIndex(liveID)
			if liveIdx < start || liveIdx >= end {
				t.Errorf("live-status container %q (byte %d) is outside panel %q's span [%d, %d)", liveID, liveIdx, c.panel, start, end)
			}
			if liveIdx < configIdx {
				t.Errorf("live-status container %q (byte %d) precedes its own panel's config container %q (byte %d) -- settings must come first within a panel", liveID, liveIdx, c.config, configIdx)
			}
		}
	}
}

// TestCategorySwitchingNeverRerenders is showCategory's own sibling to
// TestStatusPollNeverRebuildsSettingsContainers: switching categories must
// only toggle CSS visibility, never re-render a panel's contents. If
// showCategory (or initNav) ever called renderSettingsForm,
// renderIntegrationBlock, or rebuilt a container via innerHTML, an
// operator's mid-typing settings edit could be silently wiped out by
// clicking a nav item -- the same failure class the poll-clobber test
// exists to catch, reintroduced through a second door. Mirrors that test's
// own extraction mechanism exactly, including failing loudly (not
// vacuously) if either anchor goes missing.
func TestCategorySwitchingNeverRerenders(t *testing.T) {
	src := readFrontendJS(t)
	body := string(src)

	start := strings.Index(body, "function showCategory(")
	if start == -1 {
		t.Fatal("app.js: could not find `function showCategory(`")
	}
	end := strings.Index(body[start:], "\nfunction initNav(")
	if end == -1 {
		t.Fatal("app.js: could not find the end of showCategory (expected `function initNav(` to follow it)")
	}
	navBody := body[start : start+end]

	for _, bad := range []string{"-config", "renderSettingsForm", "renderIntegrationBlock", "innerHTML"} {
		if strings.Contains(navBody, bad) {
			t.Errorf("showCategory must never reference %q -- category switching must only toggle CSS visibility, never re-render a panel", bad)
		}
	}
}

// TestWindowActionBindingsHitTheirRoutes pins every window action binding
// added for ingest/drain/prune/pause/rollback/cancel and the failed-rows
// list to its loopback route, method and body, and checks the raw agent
// response comes back unchanged.
func TestWindowActionBindingsHitTheirRoutes(t *testing.T) {
	withTempAgentDir(t)
	if _, err := sessiontoken.Generate(); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name       string
		call       func(a *App) (string, error)
		wantMethod string
		wantPath   string
		wantBody   string
	}{
		{"ingest now", func(a *App) (string, error) { return a.StartIngest("") }, http.MethodPost, "/api/actions/ingest-start", `{"cardPath":""}`},
		{"import folder", func(a *App) (string, error) { return a.StartIngest("/Users/me/Shoot") }, http.MethodPost, "/api/actions/ingest-start", `{"cardPath":"/Users/me/Shoot","pickedInWindow":true}`},
		{"import folder in place", func(a *App) (string, error) { return a.StartIngestInPlace("/Users/me/Shoot") }, http.MethodPost, "/api/actions/ingest-start", `{"cardPath":"/Users/me/Shoot","inPlace":true,"pickedInWindow":true}`},
		{"cancel ingest", (*App).CancelIngest, http.MethodPost, "/api/actions/cancel-ingest", ""},
		{"drain", (*App).TriggerDrain, http.MethodPost, "/api/actions/drain", ""},
		{"prune", (*App).TriggerPrune, http.MethodPost, "/api/actions/prune", ""},
		{"pause", func(a *App) (string, error) { return a.SetPaused(true) }, http.MethodPost, "/api/actions/pause", `{"paused":true}`},
		{"resume", func(a *App) (string, error) { return a.SetPaused(false) }, http.MethodPost, "/api/actions/pause", `{"paused":false}`},
		{"rollback", (*App).RollbackUpdate, http.MethodPost, "/api/actions/rollback-update", ""},
		{"failed rows", (*App).FailedQueueJSON, http.MethodGet, "/api/queue/failed", ""},
		{"retry row", func(a *App) (string, error) { return a.RetryFailedRow("n1") }, http.MethodPost, "/api/actions/queue-retry", `{"nodeUuid":"n1"}`},
		{"trash deleted copies", func(a *App) (string, error) { return a.AnswerDeletedCopies([]string{"r1"}, true) }, http.MethodPost, "/api/actions/deleted-copies-answer", `{"trash":true,"rowIds":["r1"]}`},
		{"keep deleted copies", func(a *App) (string, error) { return a.AnswerDeletedCopies([]string{"r1"}, false) }, http.MethodPost, "/api/actions/deleted-copies-answer", `{"trash":false,"rowIds":["r1"]}`},
		{"review deleted copies", func(a *App) (string, error) { return a.ReviewDeletedCopies([]string{"r1"}) }, http.MethodPost, "/api/actions/deleted-copies-answer", `{"trash":false,"review":true,"rowIds":["r1"]}`},
		{"release plan", func(a *App) (string, error) { return a.ReleasePlan([]string{"/e/d"}) }, http.MethodPost, "/api/actions/release-plan", `{"paths":["/e/d"]}`},
		{"release apply", func(a *App) (string, error) { return a.ReleaseApply("p1") }, http.MethodPost, "/api/actions/release-apply", `{"planId":"p1"}`},
		{"retry all", (*App).RetryAllFailed, http.MethodPost, "/api/actions/queue-retry", `{"all":true}`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != tc.wantMethod || r.URL.Path != tc.wantPath {
					t.Errorf("method/path = %s %s, want %s %s", r.Method, r.URL.Path, tc.wantMethod, tc.wantPath)
				}
				if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
					t.Error("request carried no session token")
				}
				body, _ := io.ReadAll(r.Body)
				if string(body) != tc.wantBody {
					t.Errorf("body = %q, want %q", body, tc.wantBody)
				}
				_, _ = w.Write([]byte(`{"marker":"agent-response"}`))
			}))
			defer srv.Close()
			withStatusServerAddr(t, strings.TrimPrefix(srv.URL, "http://"))

			got, err := tc.call(newTestApp(t))
			if err != nil {
				t.Fatalf("call: %v", err)
			}
			if !strings.Contains(got, "agent-response") {
				t.Errorf("returned %q, want the agent's raw body", got)
			}
		})
	}
}

func TestConfirmActionResponses(t *testing.T) {
	orig := messageDialogFunc
	t.Cleanup(func() { messageDialogFunc = orig })

	var got wailsruntime.MessageDialogOptions
	for _, tc := range []struct {
		ret  string
		want bool
	}{
		{"Prune", true}, {"Yes", true}, {"Ok", true}, {"Cancel", false}, {"No", false}, {"", false},
	} {
		messageDialogFunc = func(_ context.Context, o wailsruntime.MessageDialogOptions) (string, error) {
			got = o
			return tc.ret, nil
		}
		ok, err := newTestApp(t).ConfirmAction("Confirm prune", "Delete verified local files?", "Prune")
		if err != nil || ok != tc.want {
			t.Errorf("dialog %q: ConfirmAction = %v, %v; want %v", tc.ret, ok, err, tc.want)
		}
	}
	if got.Type != wailsruntime.QuestionDialog || got.Title != "Confirm prune" || got.CancelButton != "Cancel" {
		t.Errorf("dialog options = %+v, want a question dialog with a Cancel button", got)
	}
}

// TestWindowWiresTrayActions pins that app.js actually calls every window
// action binding (a binding nothing calls is a button that silently went
// missing), routes the destructive ones through the native confirmation
// gate, and never re-implements the tray's pause or ingest logic itself.
func TestWindowWiresTrayActions(t *testing.T) {
	src := readFrontendJS(t)
	body := string(src)
	for _, call := range []string{
		"app.StartIngest(", "app.CancelIngest()", "app.TriggerDrain()", "app.TriggerPrune()",
		"app.SetPaused(", "app.RollbackUpdate()", "app.FailedQueueJSON()", "app.RetryFailedRow(",
		"app.RetryAllFailed()", "app.ConfirmAction(", "app.AnswerDeletedCopies(",
	} {
		if !strings.Contains(body, call) {
			t.Errorf("app.js never calls %s", call)
		}
	}
	for _, title := range []string{`"Confirm drain queue"`, `"Confirm prune"`, `"Confirm roll back"`} {
		if !strings.Contains(body, "confirmDestructive(settings, "+title) {
			t.Errorf("app.js does not gate %s behind confirmDestructive", title)
		}
	}
	bareConfirm := regexp.MustCompile(`(^|[^.\w])confirm\(`)
	for i, line := range strings.Split(body, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "//") {
			continue
		}
		if bareConfirm.MatchString(line) {
			t.Errorf("app.js:%d calls browser confirm() -- unreliable in Wails' macOS WKWebView; use app.ConfirmAction", i+1)
		}
	}
}

// TestWindowRendersDeletedCopies pins that app.js reads the deletedCopies
// status field and its per-copy keys, and offers both answer buttons --
// a renamed JSON field would otherwise leave the list silently empty.
func TestWindowRendersDeletedCopies(t *testing.T) {
	src := readFrontendJS(t)
	body := string(src)
	for _, want := range []string{
		"status.deletedCopies", "c.fileName", "c.localPath", "c.nodeUuid",
		"copies.map((c) => c.rowId)", "app.AnswerDeletedCopies(ids, true)", "app.ReviewDeletedCopies(ids)", "status.deletedCopiesReview", `"Hide and review"`, `"Trash on server"`, `"Keep on server"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("frontend/dist/app.js no longer contains %q", want)
		}
	}
}
