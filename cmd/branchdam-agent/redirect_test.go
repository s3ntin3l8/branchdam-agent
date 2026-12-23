package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
	"github.com/s3ntin3l8/branchdam-agent/internal/config"
)

// TestRedirectIsNamedByProbeAndPreflight: the message reaches the two places
// an operator checks the server from, not only the log.
func TestRedirectIsNamedByProbeAndPreflight(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", "https://dam.example.test/api/v1/agent/hello")
		w.WriteHeader(http.StatusMovedPermanently)
	}))
	defer srv.Close()
	client := branchdam.New(srv.URL, "0123456789abcdef0123456789abcdef") // pragma: allowlist secret

	want := []string{"https://dam.example.test", "server.baseUrl"}
	_, err := (&helloProbe{client: client}).Probe(context.Background())
	if err == nil {
		t.Fatal("Probe() error = nil")
	}
	messages := map[string]string{"probe": err.Error()}

	var cfg config.Config
	cfg.Server.BaseURL = srv.URL
	cfg.Server.APIKey = "0123456789abcdef0123456789abcdef" // pragma: allowlist secret
	cfg.AgentID = "agent-1"
	checks, ok := runPreflightChecks(context.Background(), cfg, client,
		func(string) (string, string) { return "/usr/bin/exiftool", "path" },
		func(string) (string, error) { return "13.00", nil })
	if ok {
		t.Error("preflight passed against a redirecting server")
	}
	for _, c := range checks {
		messages["preflight"] += c.Detail + "\n"
	}

	for where, msg := range messages {
		for _, w := range want {
			if !strings.Contains(msg, w) {
				t.Errorf("%s message = %q, want it to contain %q", where, msg, w)
			}
		}
	}
}
