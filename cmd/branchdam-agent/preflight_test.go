package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
	"github.com/s3ntin3l8/branchdam-agent/internal/config"
	"github.com/s3ntin3l8/branchdam-agent/internal/mcpserver"
)

type fakeHelloCaller struct {
	resp *branchdam.HelloResponse
	err  error
}

func (f *fakeHelloCaller) Hello(_ context.Context) (*branchdam.HelloResponse, error) {
	return f.resp, f.err
}

func fakeLookPathFound(_ string) (string, string)   { return "/usr/bin/exiftool", "path" }
func fakeLookPathMissing(_ string) (string, string) { return "", "" }
func fakeRunVersionOK(_ string) (string, error)     { return "13.10", nil }

func baseCfg() config.Config {
	return config.Config{
		Server: config.ServerConfig{
			BaseURL: "https://localhost:8080",
			APIKey:  "0123456789abcdef0123456789abcdef",
		},
	}
}

// TestRunPreflightChecksHappyPath is the regression test for the exact bug
// the plan flags as the likeliest silent failure: preflight must surface a
// non-empty server VERSION string, not just ok=true. A client that
// accidentally read HandshakeResponse's "serverVersion" field name against
// hello's actual "version" field would decode an empty string here and this
// test would catch it.
func TestRunPreflightChecksHappyPath(t *testing.T) {
	client := &fakeHelloCaller{resp: &branchdam.HelloResponse{OK: true, Version: "0.42.0"}}
	checks, ok := runPreflightChecks(context.Background(), baseCfg(), client, fakeLookPathFound, fakeRunVersionOK)
	if !ok {
		t.Fatalf("expected overall ok=true, checks: %v", checks)
	}
	found := false
	for _, c := range checks {
		if c.Status == "OK" && strings.Contains(c.Detail, "version 0.42.0") {
			found = true
		}
	}
	if !found {
		t.Errorf("expected a check reporting server version 0.42.0, got: %v", checks)
	}
}

func TestRunPreflightChecksEmptyVersionIsFailure(t *testing.T) {
	// A 2xx response with OK=true but an empty Version must fail preflight
	// loudly rather than silently reporting success -- this is exactly what
	// would happen if HelloResponse and HandshakeResponse's field names
	// were ever accidentally unified.
	client := &fakeHelloCaller{resp: &branchdam.HelloResponse{OK: true, Version: ""}}
	checks, ok := runPreflightChecks(context.Background(), baseCfg(), client, fakeLookPathFound, fakeRunVersionOK)
	if ok {
		t.Fatalf("expected overall ok=false for an empty version, checks: %v", checks)
	}
	found := false
	for _, c := range checks {
		if c.Status == "FAIL" && strings.Contains(c.Detail, "empty version") {
			found = true
		}
	}
	if !found {
		t.Errorf("expected a FAIL check mentioning empty version, got: %v", checks)
	}
}

func TestRunPreflightChecksServerUnreachable(t *testing.T) {
	client := &fakeHelloCaller{err: errors.New("dial tcp: connection refused")}
	checks, ok := runPreflightChecks(context.Background(), baseCfg(), client, fakeLookPathFound, fakeRunVersionOK)
	if ok {
		t.Fatalf("expected overall ok=false, checks: %v", checks)
	}
	if checks[0].Status != "FAIL" {
		t.Errorf("expected first check to FAIL, got %v", checks[0])
	}
}

func TestRunPreflightChecksMissingAPIKey(t *testing.T) {
	cfg := baseCfg()
	cfg.Server.APIKey = ""
	checks, ok := runPreflightChecks(context.Background(), cfg, nil, fakeLookPathFound, fakeRunVersionOK)
	if ok {
		t.Fatalf("expected overall ok=false for missing API key, checks: %v", checks)
	}
	if !strings.Contains(checks[0].Detail, "apiKey is empty") {
		t.Errorf("expected apiKey-empty message, got %v", checks[0])
	}
}

// TestRunPreflightChecksUnexpandedAPIKeyPlaceholder is the regression test
// for the silent footgun config.Validate exists to catch: an unset ${VAR}
// in server.apiKey passes a naive `!= ""` check (it's the literal
// placeholder string, not empty) and would otherwise surface only as a
// confusing 503 from the server. preflight must report it as its own FAIL,
// not just fail check 1 with a dial/auth error that looks server-side.
func TestRunPreflightChecksUnexpandedAPIKeyPlaceholder(t *testing.T) {
	cfg := baseCfg()
	cfg.Server.APIKey = "${TEST_UNSET_VAR_XYZ}"
	client := &fakeHelloCaller{err: errors.New("dial tcp: connection refused")}
	checks, ok := runPreflightChecks(context.Background(), cfg, client, fakeLookPathFound, fakeRunVersionOK)
	if ok {
		t.Fatalf("expected overall ok=false, checks: %v", checks)
	}
	found := false
	for _, c := range checks {
		if c.Status == "FAIL" && strings.Contains(c.Detail, "server.apiKey") && strings.Contains(c.Detail, "unexpanded placeholder") {
			found = true
		}
	}
	if !found {
		t.Errorf("expected a FAIL check naming server.apiKey's unexpanded placeholder, got: %v", checks)
	}
}

func TestRunPreflightChecksUnknownKeyIsWarnNotFail(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	body := `server:
  baseUrl: https://localhost:8080
  apiKey: 0123456789abcdef0123456789abcdef
ingest:
  pauseUploadsOnMetered: true
`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	client := &fakeHelloCaller{resp: &branchdam.HelloResponse{OK: true, Version: "0.42.0"}}

	checks, ok := runPreflightChecks(context.Background(), cfg, client, fakeLookPathFound, fakeRunVersionOK)
	if !ok {
		t.Fatalf("an unknown key must not fail preflight overall, checks: %v", checks)
	}
	found := false
	for _, c := range checks {
		if c.Status == "WARN" && strings.Contains(c.Detail, "pauseUploadsOnMetered") {
			found = true
		}
	}
	if !found {
		t.Errorf("expected a WARN check naming the misspelled key, got: %v", checks)
	}
}

func TestRunPreflightChecksExiftoolMissingIsWarnNotFail(t *testing.T) {
	client := &fakeHelloCaller{resp: &branchdam.HelloResponse{OK: true, Version: "0.42.0"}}
	checks, ok := runPreflightChecks(context.Background(), baseCfg(), client, fakeLookPathMissing, fakeRunVersionOK)
	if !ok {
		t.Fatalf("a missing exiftool must not fail preflight overall, checks: %v", checks)
	}
	found := false
	for _, c := range checks {
		if c.Status == "WARN" && strings.Contains(c.Detail, "exiftool not found") {
			found = true
		}
	}
	if !found {
		t.Errorf("expected a WARN check about missing exiftool, got: %v", checks)
	}
}

func TestRunPreflightChecksUsesDefaultExiftoolDiscovery(t *testing.T) {
	const homebrewPath = "/opt/homebrew/bin/exiftool"
	lookPath := func(configuredPath string) (string, string) {
		if configuredPath != "" {
			t.Fatalf("configured exiftool path = %q, want empty for default discovery", configuredPath)
		}
		return homebrewPath, "path"
	}
	runVersion := func(path string) (string, error) {
		if path != homebrewPath {
			t.Fatalf("exiftool version check ran on %q, want %q", path, homebrewPath)
		}
		return "13.10", nil
	}
	client := &fakeHelloCaller{resp: &branchdam.HelloResponse{OK: true, Version: "0.42.0"}}
	checks, ok := runPreflightChecks(context.Background(), baseCfg(), client, lookPath, runVersion)
	for _, c := range checks {
		if ok && c.Status == "OK" && strings.Contains(c.Detail, "exiftool 13.10 found at "+homebrewPath+" (path)") {
			return
		}
	}
	t.Fatalf("expected preflight to report the resolved Homebrew exiftool, got %v", checks)
}

// TestRunPreflightChecksUsesConfiguredExiftoolPath proves the exiftool
// check looks up cfg.Ingest.ExiftoolPath, not a hardcoded "exiftool" --
// matching internal/ingest.NewExiftoolAt's own resolution, so preflight
// reports on the exact binary a real ingest run would pool.
func TestRunPreflightChecksUsesConfiguredExiftoolPath(t *testing.T) {
	cfg := baseCfg()
	cfg.Ingest.ExiftoolPath = "/opt/exiftool/exiftool-13"

	var lookedUp []string
	lookPath := func(file string) (string, string) {
		lookedUp = append(lookedUp, file)
		return "/opt/exiftool/exiftool-13", "configured"
	}

	client := &fakeHelloCaller{resp: &branchdam.HelloResponse{OK: true, Version: "0.42.0"}}
	if _, ok := runPreflightChecks(context.Background(), cfg, client, lookPath, fakeRunVersionOK); !ok {
		t.Fatal("expected ok=true")
	}
	if len(lookedUp) != 1 || lookedUp[0] != cfg.Ingest.ExiftoolPath {
		t.Errorf("lookPath calls = %v, want exactly one call with %q", lookedUp, cfg.Ingest.ExiftoolPath)
	}
}

func TestRunPreflightChecksPathMappingsPrinted(t *testing.T) {
	cfg := baseCfg()
	cfg.PathMappings = []config.PathMapping{
		{WorkstationPath: `D:\Photos`, ContainerPath: "/storage/archive"},
	}
	client := &fakeHelloCaller{resp: &branchdam.HelloResponse{OK: true, Version: "0.42.0"}}
	checks, ok := runPreflightChecks(context.Background(), cfg, client, fakeLookPathFound, fakeRunVersionOK)
	if !ok {
		t.Fatalf("expected ok=true, checks: %v", checks)
	}
	found := false
	for _, c := range checks {
		if strings.Contains(c.Detail, `D:\Photos`) && strings.Contains(c.Detail, "/storage/archive") {
			found = true
		}
	}
	if !found {
		t.Errorf("expected a check printing the configured path mapping, got: %v", checks)
	}
}

func TestPrintPreflightReportFormat(t *testing.T) {
	var buf bytes.Buffer
	checks := []mcpserver.CheckResult{
		{Status: "OK", Detail: "server reachable at http://localhost:8080, version 0.42.0"},
		{Status: "WARN", Detail: "exiftool not found on PATH"},
	}
	printPreflightReport(&buf, "config.yaml", checks, true, 42*time.Millisecond)
	out := buf.String()
	if !strings.Contains(out, "version 0.42.0") {
		t.Errorf("report missing server version, got:\n%s", out)
	}
	if !strings.Contains(out, "preflight passed") {
		t.Errorf("report missing pass banner, got:\n%s", out)
	}
	if !strings.Contains(out, "config.yaml") {
		t.Errorf("report missing config path, got:\n%s", out)
	}
}

func TestPrintPreflightReportFailure(t *testing.T) {
	var buf bytes.Buffer
	checks := []mcpserver.CheckResult{{Status: "FAIL", Detail: "POST http://localhost:8080/api/v1/agent/hello: connection refused"}}
	printPreflightReport(&buf, "config.yaml", checks, false, time.Millisecond)
	if !strings.Contains(buf.String(), "preflight FAILED") {
		t.Errorf("report missing failure banner, got:\n%s", buf.String())
	}
}

func TestCheckResultTextPadding(t *testing.T) {
	if got := (mcpserver.CheckResult{Status: "OK", Detail: "server reachable"}).String(); got != "[OK  ] server reachable" {
		t.Fatalf("OK line = %q", got)
	}
	if got := (mcpserver.CheckResult{Status: "WARN", Detail: "x"}).String(); got != "[WARN] x" {
		t.Fatalf("WARN line = %q", got)
	}
	if got := (mcpserver.CheckResult{Status: "FAIL", Detail: "x"}).String(); got != "[FAIL] x" {
		t.Fatalf("FAIL line = %q", got)
	}
}

func TestRunPreflightChecksReportsBundledExiftool(t *testing.T) {
	const bundled = "/Applications/branchdam-agent.app/Contents/Resources/exiftool/exiftool"
	lookPath := func(string) (string, string) { return bundled, "bundled" }
	client := &fakeHelloCaller{resp: &branchdam.HelloResponse{OK: true, Version: "0.42.0"}}
	checks, ok := runPreflightChecks(context.Background(), baseCfg(), client, lookPath, fakeRunVersionOK)
	if !ok {
		t.Fatalf("expected ok=true, got %v", checks)
	}
	for _, c := range checks {
		if c.Status == "OK" && strings.Contains(c.Detail, "found at "+bundled+" (bundled)") {
			return
		}
	}
	t.Fatalf("expected an OK exiftool check naming (bundled), got %v", checks)
}
