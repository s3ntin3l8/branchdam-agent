package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/s3ntin3l8/branchdam-agent/internal/config"
	"github.com/s3ntin3l8/branchdam-agent/internal/tray"
)

const resolveTestPassword = "Zq9@:/?#%41 x" // pragma: allowlist secret

// resolveSettingsFixture is a settingsTestFixture whose config holds a comment and,
// when databaseURL is not empty, that Resolve database.
func resolveSettingsFixture(t *testing.T, databaseURL string) (*configSettings, string) {
	t.Helper()
	path, _, runner := settingsTestFixture(t)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	text := "# keep: top comment\n" + string(data) + "integrations:\n  resolvedb:\n    enabled: false # keep: inline comment\n"
	if databaseURL != "" {
		text += "    databaseUrl: " + yamlQuote(databaseURL) + "\n"
	}
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	return newConfigSettings(path, cfg, runner), path
}

// serveSettings runs the real status server over s and returns a requester.
func serveSettings(t *testing.T, s *configSettings) func(method, route, token, body string) (int, string) {
	t.Helper()
	srv := tray.NewStatusServer("127.0.0.1:0", func() tray.Status { return tray.Status{} }, s.Snapshot, "test")
	srv.Settings = s
	srv.Token = "tok"
	ln, err := srv.Listen()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx, ln) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Serve: %v", err)
		}
	})
	return func(method, route, token, body string) (int, string) {
		t.Helper()
		req, err := http.NewRequest(method, "http://"+ln.Addr().String()+route, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = res.Body.Close() }()
		out, err := io.ReadAll(res.Body)
		if err != nil {
			t.Fatal(err)
		}
		return res.StatusCode, string(out)
	}
}

func resolveForm(t *testing.T, in tray.ResolveServerInput) string {
	t.Helper()
	b, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func savedResolveURL(t *testing.T, path string) *url.URL {
	t.Helper()
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(cfg.Integrations.ResolveDB.DatabaseURL)
	if err != nil {
		t.Fatalf("saved databaseUrl does not parse: %v", err)
	}
	return u
}

func assertNoPassword(t *testing.T, what, text string) {
	t.Helper()
	// The prefix survives every escaping of the whole value.
	if strings.Contains(text, "Zq9") {
		t.Errorf("%s holds the password: %s", what, text)
	}
}

func TestResolveServerRouteRoundTripsAndHidesPassword(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })

	s, path := resolveSettingsFixture(t, "")
	call := serveSettings(t, s)
	form := tray.ResolveServerInput{
		Host: "db.example.test", Port: "5433", Database: "edit suite",
		User: "col@rist", Password: resolveTestPassword,
	}

	code, body := call(http.MethodPost, "/api/settings/resolve-server", "tok", resolveForm(t, form))
	if code != http.StatusOK {
		t.Fatalf("POST = %d %s", code, body)
	}
	assertNoPassword(t, "POST response", body)

	u := savedResolveURL(t, path)
	password, _ := u.User.Password()
	if u.Scheme != "postgres" || u.Hostname() != form.Host || u.Port() != form.Port ||
		u.Path != "/"+form.Database || u.User.Username() != form.User || password != form.Password || // pragma: allowlist secret
		u.Query().Get("sslmode") != "disable" {
		t.Errorf("saved URL parses to host=%q port=%q path=%q user=%q sslmode=%q (password matches: %v)",
			u.Hostname(), u.Port(), u.Path, u.User.Username(), u.Query().Get("sslmode"), password == form.Password) // pragma: allowlist secret
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, comment := range []string{"# keep: top comment", "# keep: inline comment"} {
		if !strings.Contains(string(data), comment) {
			t.Errorf("config lost %q", comment)
		}
	}

	for _, route := range []string{"/api/settings", "/api/status", "/status.json", "/"} {
		code, body := call(http.MethodGet, route, "tok", "")
		if code != http.StatusOK {
			t.Fatalf("GET %s = %d", route, code)
		}
		assertNoPassword(t, "GET "+route, body)
		hasFields := strings.Contains(body, "db.example.test") || strings.Contains(body, "col@rist") ||
			strings.Contains(body, "edit suite") || strings.Contains(body, `"ResolveServer"`)
		if hasFields != (route == "/api/settings") {
			t.Errorf("GET %s: server fields present = %v: %s", route, hasFields, body)
		}
		if route == "/api/settings" && !strings.Contains(body, `"PasswordStored":true`) {
			t.Errorf("GET %s lacks PasswordStored: %s", route, body)
		}
	}

	// Rejected saves and a body that is not JSON must not quote it either.
	form.Host, form.Password = "other.example.test", "" // pragma: allowlist secret
	for _, reqBody := range []string{resolveForm(t, form), `{"password":"` + resolveTestPassword, `{"port":` + resolveTestPassword} {
		code, body := call(http.MethodPost, "/api/settings/resolve-server", "tok", reqBody)
		if code != http.StatusBadRequest {
			t.Errorf("POST bad = %d %s", code, body)
		}
		assertNoPassword(t, "error response", body)
	}
	assertNoPassword(t, "log", logs.String())
}

func TestResolveServerRouteNeedsToken(t *testing.T) {
	s, path := resolveSettingsFixture(t, "")
	call := serveSettings(t, s)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, token := range []string{"", "wrong"} {
		code, _ := call(http.MethodPost, "/api/settings/resolve-server", token,
			resolveForm(t, tray.ResolveServerInput{Host: "h", Database: "d"}))
		if code != http.StatusUnauthorized {
			t.Errorf("token %q: status = %d, want 401", token, code)
		}
	}
	if after, _ := os.ReadFile(path); !bytes.Equal(before, after) {
		t.Error("config changed by an unauthorised request")
	}
}

func TestSetResolveServerRefusesToMoveStoredPassword(t *testing.T) {
	stored := "postgres://colorist:" + url.QueryEscape("Zq9secret") + "@db.example.test:5432/edit" // pragma: allowlist secret
	base := tray.ResolveServerInput{Host: "db.example.test", Port: "5432", Database: "edit", User: "colorist"}
	for name, change := range map[string]func(*tray.ResolveServerInput){
		"host":         func(in *tray.ResolveServerInput) { in.Host = "evil.example.test" },
		"port":         func(in *tray.ResolveServerInput) { in.Port = "6000" },
		"user":         func(in *tray.ResolveServerInput) { in.User = "other" },
		"user cleared": func(in *tray.ResolveServerInput) { in.User = "" },
	} {
		t.Run(name, func(t *testing.T) {
			s, path := resolveSettingsFixture(t, stored)
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			in := base
			change(&in)
			err = s.SetResolveServer(in)
			if err == nil || !strings.Contains(err.Error(), "password") {
				t.Fatalf("err = %v, want a request for the password", err)
			}
			assertNoPassword(t, "error", err.Error())
			if after, _ := os.ReadFile(path); !bytes.Equal(before, after) {
				t.Error("config changed by a refused save")
			}
		})
	}
}

func TestBuildResolveServerURL(t *testing.T) {
	in := func(host, db, user, password string) tray.ResolveServerInput {
		return tray.ResolveServerInput{Host: host, Database: db, User: user, Password: password}
	}
	tlsIn := in("h", "d", "", "")
	tlsIn.UseTLS = true

	for name, tc := range map[string]struct {
		raw  string
		in   tray.ResolveServerInput
		want string
	}{
		"new, default login": {"", in("h", "d", "", ""), "postgres://h:5432/d?sslmode=disable"},
		"new with login":     {"", in("h", "d", "u", "p"), "postgres://u:p@h:5432/d?sslmode=disable"}, // pragma: allowlist secret
		"new with TLS":       {"", tlsIn, "postgres://h:5432/d?sslmode=require"},
		"keeps password on database change": {
			"postgres://u:p@h:5432/old", in("h", "new", "u", ""), "postgres://u:p@h:5432/new?sslmode=disable", // pragma: allowlist secret
		},
		"no password stays without one": {
			"postgres://u@h:5432/old?sslmode=disable", in("h", "new", "u", ""), "postgres://u@h:5432/new?sslmode=disable",
		},
		"keeps verify-full and other parameters": {
			"postgresql://h:5432/d?connect_timeout=5&sslmode=verify-full", tlsIn,
			"postgresql://h:5432/d?connect_timeout=5&sslmode=verify-full",
		},
		"keeps a URL without a port that way": {
			"postgres://h/d?sslmode=disable", in("h", "e", "", ""), "postgres://h/e?sslmode=disable",
		},
		"moves query login into the userinfo": {
			"postgres://h:5432/?dbname=old&password=p&user=u", in("h", "d", "u", ""), "postgres://u:p@h:5432/d?sslmode=disable", // pragma: allowlist secret
		},
		"@ in the database name": {"", in("h", "a@b", "", ""), "postgres://h:5432/a%40b?sslmode=disable"},
		"IPv6":                   {"", in("[::1]", "d", "", ""), "postgres://[::1]:5432/d?sslmode=disable"},
		"unix socket":            {"", in("/run/pg", "d", "", ""), "postgres://:5432/d?host=%2Frun%2Fpg&sslmode=disable"},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := buildResolveServerURL(tc.raw, tc.in)
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}

	withPort := func(p string) tray.ResolveServerInput { x := in("h", "d", "", ""); x.Port = p; return x }
	for name, bad := range map[string]tray.ResolveServerInput{
		"no host":               in("", "d", "", ""),
		"no database":           in("h", "", "", ""),
		"port in host":          in("h:5432", "d", "", ""),
		"URL as host":           in("postgres://h", "d", "", ""),
		"two hosts":             in("a,b", "d", "", ""),
		"placeholder host":      in("${H}", "d", "", ""),
		"port not a number":     withPort("x"),
		"port out of range":     withPort("70000"),
		"password without user": in("h", "d", "", "p"),
	} {
		t.Run(name, func(t *testing.T) {
			if got, err := buildResolveServerURL("", bad); err == nil {
				t.Errorf("accepted as %q", got)
			}
		})
	}
}

func TestSetResolveServerLeavesConfigFileValuesAlone(t *testing.T) {
	t.Setenv("TEST_RESOLVE_URL", "postgres://u:Zq9env@h/d") // pragma: allowlist secret
	t.Setenv("TEST_RESOLVE_PW", "Zq9env")                   // pragma: allowlist secret
	for name, stored := range map[string]string{
		"file URL":             "file:/srv/resolve/Project.db",
		"whole placeholder":    "${TEST_RESOLVE_URL}",
		"placeholder password": "postgres://u:${TEST_RESOLVE_PW}@h/d", // pragma: allowlist secret
		"service":              "postgres:///d?service=studio",
		"hostaddr":             "postgres://h/d?hostaddr=10.0.0.1",
		"several hosts":        "postgres://h/d?host=a,b",
		"two hosts":            "postgres://u:Zq9two@zhost/d?host=ahost",             // pragma: allowlist secret
		"two ports":            "postgres://u:Zq9two@h:6000/d?port=5432",             // pragma: allowlist secret
		"two logins":           "postgres://zu:Zq9two@h/d?user=au&password=Zq9other", // pragma: allowlist secret
		"two databases":        "postgres://h/?dbname=a&database=b",
		"unescaped slash":      "postgres://colorist:/Zq9slash@db/edit", // pragma: allowlist secret
		"unescaped question":   "postgres://colorist:12?Zq9@db/edit",    // pragma: allowlist secret
	} {
		t.Run(name, func(t *testing.T) {
			s, path := resolveSettingsFixture(t, stored)
			iv, _ := s.Snapshot().Integration(tray.IntegrationResolveDB)
			rs := iv.ResolveServer
			if rs == nil || !rs.ConfigFileOnly || rs.Host != "" || rs.User != "" || rs.PasswordStored || !iv.CatalogPathSet {
				t.Fatalf("view = %+v", rs)
			}
			shown, err := json.Marshal(s.Snapshot())
			if err != nil {
				t.Fatal(err)
			}
			assertNoPassword(t, "settings view", string(shown))
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := s.SetResolveServer(tray.ResolveServerInput{Host: "h", Database: "d"}); err == nil {
				t.Fatal("save replaced a config-file value")
			}
			if after, _ := os.ReadFile(path); !bytes.Equal(before, after) {
				t.Error("config changed by a refused save")
			}

			// "Remove server", then the form is offered again.
			if err := s.SetIntegrationPath(tray.IntegrationResolveDB, ""); err != nil {
				t.Fatalf("remove: %v", err)
			}
			iv, _ = s.Snapshot().Integration(tray.IntegrationResolveDB)
			if iv.ResolveServer.ConfigFileOnly || iv.CatalogPathSet || !iv.ResolveServer.DetectServer || !iv.ResolveServer.IncludeLocal {
				t.Errorf("after remove: %+v", iv.ResolveServer)
			}
		})
	}
}

func TestResolveSourceCheckboxes(t *testing.T) {
	s, path := resolveSettingsFixture(t, "")
	view := func() tray.ResolveServerView {
		iv, _ := s.Snapshot().Integration(tray.IntegrationResolveDB)
		return *iv.ResolveServer
	}
	if v := view(); !v.DetectServer || !v.IncludeLocal || v.Port != "5432" || v.UseTLS {
		t.Errorf("unset view = %+v", v)
	}
	if err := s.SetResolveServer(tray.ResolveServerInput{Host: "h", Database: "d"}); err != nil {
		t.Fatal(err)
	}
	// A server turns detection off, and local projects by default.
	if v := view(); v.DetectServer || v.IncludeLocal || v.Host != "h" || v.Database != "d" {
		t.Errorf("view with a server = %+v", v)
	}
	for _, key := range []string{"integrations.resolvedb.detectServer", "integrations.resolvedb.includeLocal"} {
		if err := s.SetBool(key, true); err != nil {
			t.Fatalf("SetBool(%s): %v", key, err)
		}
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	r := cfg.Integrations.ResolveDB
	if r.DetectServer == nil || !*r.DetectServer || r.IncludeLocal == nil || !*r.IncludeLocal {
		t.Errorf("saved detectServer=%v includeLocal=%v", r.DetectServer, r.IncludeLocal)
	}
	if !view().IncludeLocal {
		t.Error("includeLocal=true is not shown with a server set")
	}
}
