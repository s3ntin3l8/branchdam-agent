package main

import (
	"context"
	"log/slog"
	"strings"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
	"github.com/s3ntin3l8/branchdam-agent/internal/config"
	"github.com/s3ntin3l8/branchdam-agent/internal/ingest"
	runtimeState "github.com/s3ntin3l8/branchdam-agent/internal/runtime"
	"github.com/s3ntin3l8/branchdam-agent/internal/tray"
)

// templateServerKey is the server identity a stored naming template is
// bound to, so one server's template is never applied to another.
func templateServerKey(baseURL string) string {
	return strings.TrimRight(strings.TrimSpace(baseURL), "/")
}

// rememberNamingTemplate records what a successful handshake with baseURL
// said in runtime.json. An empty template clears the stored one: the
// server is authoritative. Failures are logged and never block.
func rememberNamingTemplate(baseURL, template string) {
	path, err := runtimeState.Path()
	if err != nil {
		slog.Warn("could not store the server's naming template", "err", err)
		return
	}
	server := templateServerKey(baseURL)
	if template == "" {
		server = ""
	}

	runtimeStateWriteMu.Lock()
	defer runtimeStateWriteMu.Unlock()
	st, err := runtimeState.Load(path)
	if err != nil {
		// Never overwrite a state file that could not be read.
		slog.Warn("could not store the server's naming template", "err", err)
		return
	}
	if st.NamingTemplate == template && st.NamingTemplateServer == server {
		return
	}
	st.NamingTemplate, st.NamingTemplateServer = template, server
	if err := runtimeState.Save(path, st); err != nil {
		slog.Warn("could not store the server's naming template", "err", err)
	}
}

// storedNamingTemplate returns the last template baseURL's handshake sent,
// or "" when there is none for that server.
func storedNamingTemplate(baseURL string) string {
	path, err := runtimeState.Path()
	if err != nil {
		return ""
	}
	st, err := runtimeState.Load(path)
	if err != nil {
		slog.Warn("could not read the stored naming template", "err", err)
		return ""
	}
	if st.NamingTemplateServer != templateServerKey(baseURL) {
		return ""
	}
	return st.NamingTemplate
}

// syncNamingTemplate applies the outcome of a startup, reload or headless
// ingest handshake to cfg: a successful one is remembered and, if it named
// a template, used; a failed one falls back to the server's last template.
func syncNamingTemplate(cfg *config.Config, hs *branchdam.HandshakeResponse, err error, warnPrefix string) {
	if err != nil {
		slog.Warn("could not sync naming template from server handshake"+warnPrefix+"; using the server's last template, or the config value", "err", err)
		if stored := storedNamingTemplate(cfg.Server.BaseURL); stored != "" {
			cfg.Ingest.PathTemplate = stored
		}
		return
	}
	rememberNamingTemplate(cfg.Server.BaseURL, hs.NamingTemplate)
	if hs.NamingTemplate != "" {
		cfg.Ingest.PathTemplate = hs.NamingTemplate
	}
}

// SetServerClient records the client runTrayCmd built the startup engine
// with, so applyServerTemplate can build its replacement. reload keeps it
// current.
func (s *configSettings) SetServerClient(client *branchdam.Client) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.client = client
}

// applyServerTemplate takes the naming template from a drain handshake
// with baseURL and, if it changed, swaps in an engine that uses it.
// Runner.ReconfigureWithModes holds the swap back while an ingest runs.
func (s *configSettings) applyServerTemplate(baseURL, template string) {
	s.saveMu.Lock()
	defer s.saveMu.Unlock()

	s.mu.Lock()
	cfg, client, queueStore := s.cfg, s.client, s.queueStore
	s.mu.Unlock()
	// A drain that started before a reload can still carry the previous
	// server's answer.
	if templateServerKey(baseURL) != templateServerKey(cfg.Server.BaseURL) {
		return
	}
	rememberNamingTemplate(baseURL, template)
	// An empty template means the config file's value applies, which only
	// a reload reads back.
	if template == "" || template == cfg.Ingest.PathTemplate || client == nil {
		return
	}
	cfg.Ingest.PathTemplate = template
	s.mu.Lock()
	s.cfg = cfg
	s.mu.Unlock()

	engine := ingest.NewEngine(client, cfg.AgentID, cfg.Ingest, cfg.PathMappings)
	if queueStore != nil {
		engine.Queue = queueStore
		engine.Tier0ContainerRoot = cfg.Offline.Tier0ContainerRoot
	}
	slog.Info("server naming template changed", "template", template)
	s.runner.ReconfigureWithModes(engine, cfg.Ingest.CardRoots, cfg.Ingest.LocalEditRoot, archiveModes(cfg, client))
}

// templateSink is applyServerTemplate bound to the server a drainer's
// client talks to.
func (s *configSettings) templateSink(baseURL string) func(string) {
	return func(template string) { s.applyServerTemplate(baseURL, template) }
}

// archiveModes is the archive-mode half of a Runner reconfiguration.
func archiveModes(cfg config.Config, client *branchdam.Client) tray.ArchiveModes {
	uploadStream := cfg.Ingest.EffectiveUploadStream()
	return tray.ArchiveModes{
		Root: cfg.Ingest.ArchiveRoot,
		Prober: func(pctx context.Context, root string) (bool, ingest.HoldReason) {
			return probeArchive(pctx, root, client, uploadStream)
		},
		UploadMode:      uploadStream,
		OfflineFallback: offlineFallback(cfg),
	}
}
