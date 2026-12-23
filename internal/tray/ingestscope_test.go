package tray

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// ingestScope is a tray with one detected card and one configured import
// folder, plus the folders around them.
type ingestScope struct {
	a                             *spyActions
	mux                           *http.ServeMux
	card, configured, sub, beside string
	outside                       string
}

func newIngestScope(t *testing.T) ingestScope {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	mk := func(parts ...string) string {
		p := filepath.Join(append([]string{base}, parts...)...)
		if err := os.MkdirAll(p, 0o700); err != nil {
			t.Fatal(err)
		}
		return p
	}
	sc := ingestScope{
		card:       mk("media", "CARD"),
		configured: mk("imports"),
		sub:        mk("imports", "2026", "shoot"),
		beside:     mk("imports-private"),
		outside:    mk("documents"),
	}
	sc.a = &spyActions{
		nowVolumes: []string{sc.card},
		watchDirs:  []string{filepath.Join(base, "media")},
		ingested:   make(chan string, 1),
	}
	settings := &spySettings{snapshot: SettingsView{AutoImportPaths: []string{"EOS_DIGITAL", sc.configured}}}
	s := &StatusServer{Addr: "127.0.0.1:38080", Token: "tok", Actions: sc.a, Settings: settings}
	sc.mux = http.NewServeMux()
	s.registerAPIRoutes(sc.mux)
	return sc
}

// post sends body exactly as a client would write it.
func (sc ingestScope) post(t *testing.T, body map[string]any) (int, ingestStartResult) {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	sc.mux.ServeHTTP(rec, newAuthedRequest(http.MethodPost, "/api/actions/ingest-start", raw))
	var got ingestStartResult
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode %q: %v", rec.Body.String(), err)
	}
	return rec.Code, got
}

func (sc ingestScope) wantStarted(t *testing.T, body map[string]any, want string) {
	t.Helper()
	code, got := sc.post(t, body)
	if code != http.StatusAccepted || !got.Started {
		t.Fatalf("ingest-start(%v) = %d %+v, want 202 started", body, code, got)
	}
	if p := receivePaths(t, sc.a.ingested, 1); p[0] != want {
		t.Errorf("ingested %v, want [%s]", p, want)
	}
}

func (sc ingestScope) wantRefused(t *testing.T, path string) {
	t.Helper()
	code, got := sc.post(t, map[string]any{"cardPath": path})
	if code != http.StatusOK || got.Started {
		t.Fatalf("ingest-start(%s) = %d %+v, want a refusal", path, code, got)
	}
	for _, want := range []string{sc.card, sc.configured, "Import from folder"} {
		if !strings.Contains(got.Err, want) {
			t.Errorf("refusal %q does not mention %q", got.Err, want)
		}
	}
	if len(sc.a.ingested) != 0 {
		t.Errorf("ingested %s after a refusal", <-sc.a.ingested)
	}
}

func symlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
}

func TestIngestStartUnmarkedAllowsDetectedCardAndConfiguredFolders(t *testing.T) {
	for name, pick := range map[string]func(ingestScope) string{
		"detected card":          func(sc ingestScope) string { return sc.card },
		"configured folder":      func(sc ingestScope) string { return sc.configured },
		"below configured":       func(sc ingestScope) string { return sc.sub },
		"trailing separator too": func(sc ingestScope) string { return sc.sub + string(filepath.Separator) },
	} {
		t.Run(name, func(t *testing.T) {
			sc := newIngestScope(t)
			path := pick(sc)
			sc.wantStarted(t, map[string]any{"cardPath": path}, filepath.Clean(path))
		})
	}
}

func TestIngestStartUnmarkedRefusesOtherFolders(t *testing.T) {
	sc := newIngestScope(t)
	sc.wantRefused(t, sc.outside)
	sc.wantRefused(t, sc.beside) // shares the configured folder's name as a prefix
	sc.wantRefused(t, filepath.Dir(sc.configured))

	// Only the volume itself counts as a detected card.
	inCard := filepath.Join(sc.card, "DCIM")
	if err := os.Mkdir(inCard, 0o700); err != nil {
		t.Fatal(err)
	}
	sc.wantRefused(t, inCard)

	// A false or misspelled marker is no marker.
	if _, got := sc.post(t, map[string]any{"cardPath": sc.outside, "pickedInWindow": false}); got.Started {
		t.Errorf("pickedInWindow=false started an ingest: %+v", got)
	}
}

func TestIngestStartUnmarkedResolvesSymlinks(t *testing.T) {
	sc := newIngestScope(t)
	out := filepath.Join(sc.configured, "out")
	symlink(t, sc.outside, out)
	sc.wantRefused(t, out)

	deeper := filepath.Join(sc.outside, "deeper")
	if err := os.Mkdir(deeper, 0o700); err != nil {
		t.Fatal(err)
	}
	sc.wantRefused(t, filepath.Join(out, "deeper"))

	// A link that leads into an allowed folder imports the folder it names.
	in := filepath.Join(sc.outside, "in")
	symlink(t, sc.sub, in)
	sc.wantStarted(t, map[string]any{"cardPath": in}, sc.sub)
}

func TestIngestStartFromWindowImportsAnyFolder(t *testing.T) {
	sc := newIngestScope(t)
	sc.wantStarted(t, map[string]any{"cardPath": sc.outside, "pickedInWindow": true}, sc.outside)
}

// TestAtOrBelowStopsAtLink covers the stop the endpoint cannot reach where
// EvalSymlinks resolves every link: a link left below the folder, as a
// Windows junction is, ends the walk.
func TestAtOrBelowStopsAtLink(t *testing.T) {
	folder, outside := t.TempDir(), t.TempDir()
	out := filepath.Join(folder, "out")
	symlink(t, outside, out)
	if atOrBelow(out, folder) {
		t.Errorf("atOrBelow(%s, %s) = true for a link leading out", out, folder)
	}
}
