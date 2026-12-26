package main

import (
	"testing"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
	"github.com/s3ntin3l8/branchdam-agent/internal/config"
	"github.com/s3ntin3l8/branchdam-agent/internal/tray"
)

func TestBuildIntegrationDepsXMPReadiness(t *testing.T) {
	client := branchdam.New("http://localhost:8080", "0123456789abcdef0123456789abcdef") // pragma: allowlist secret
	ready := config.Config{
		Server:  config.ServerConfig{BaseURL: "http://localhost:8080", APIKey: "0123456789abcdef0123456789abcdef"}, // pragma: allowlist secret
		AgentID: "agent",
		Ingest:  config.IngestConfig{LocalEditRoot: t.TempDir()},
	}
	ready.Integrations.XMP.Enabled = true

	off := ready
	off.Integrations.XMP.Enabled = false
	noRoot := ready
	noRoot.Ingest.LocalEditRoot = ""

	for name, tc := range map[string]struct {
		cfg  config.Config
		want bool
	}{"ready": {ready, true}, "switched off": {off, false}, "no local edit root": {noRoot, false}} {
		deps, _ := buildIntegrationDeps(tc.cfg, client)
		if _, got := deps[tray.IntegrationXMP]; got != tc.want {
			t.Errorf("%s: registered = %v, want %v", name, got, tc.want)
		}
	}
}

func TestXMPHasNoCatalogPath(t *testing.T) {
	var cfg config.Config
	for _, key := range []string{"integrations.xmp.catalogPath", "integrations.xmp.databaseUrl"} {
		if applyIntegrationStringChange(&cfg, key, "/x") {
			t.Errorf("%s was accepted; config.yaml has no such key", key)
		}
	}
}
