package main

import (
	"strings"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
	"github.com/s3ntin3l8/branchdam-agent/internal/config"
	"github.com/s3ntin3l8/branchdam-agent/internal/editinbox"
	"github.com/s3ntin3l8/branchdam-agent/internal/queue"
	"github.com/s3ntin3l8/branchdam-agent/internal/tray"
)

// registerEditInbox points the watcher and the tray at cfg. Called at
// startup and after every settings reload. w is nil in tests that build no
// tray.
func registerEditInbox(runner *tray.Runner, w *editinbox.Watcher, client *branchdam.Client, cfg config.Config, store *queue.Store) {
	if w == nil {
		return
	}
	wc := editinbox.Config{Dir: cfg.Ingest.EditInboxFolder, AgentID: cfg.AgentID, Problem: cfg.EditInboxProblem}
	// Typed nils must not reach the watcher's interfaces.
	if store != nil {
		wc.Store = store
	}
	pageURL := ""
	if serverConfigured(cfg) {
		wc.Client = client
		pageURL = strings.TrimRight(cfg.Server.BaseURL, "/") + "/inbox"
	}
	w.Configure(wc)
	runner.SetEditInbox(w, wc.Dir, pageURL, openWithDefaultApp)
}
