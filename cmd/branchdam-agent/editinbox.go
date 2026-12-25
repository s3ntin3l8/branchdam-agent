package main

import (
	"fmt"
	"os"
	"path/filepath"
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
	wc := editinbox.Config{Dir: cfg.Ingest.EditInboxFolder, AgentID: cfg.AgentID, Problem: cfg.EditInboxProblem()}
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

// checkInboxDrive refuses an edit inbox folder on a removable drive that
// holds a DCIM folder: a camera card on Windows, where cards mount under no
// ingest.cardRoots folder (config.Config.EditInboxProblem covers those).
func checkInboxDrive(dir string) error {
	if dir == "" {
		return nil
	}
	root := filepath.VolumeName(dir) + string(filepath.Separator)
	if !isRemovableDriveRoot(root) {
		return nil
	}
	if st, err := os.Stat(filepath.Join(root, "DCIM")); err == nil && st.IsDir() {
		return fmt.Errorf("ingest.editInboxFolder must not be on a camera card")
	}
	return nil
}
