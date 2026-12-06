package main

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/s3ntin3l8/branchdam-agent/internal/config"
	"github.com/s3ntin3l8/branchdam-agent/internal/queue"
)

// openQueueDB opens (creating if needed) the queue.db at path, the value
// of config.Config.QueueDBPath. Its directory is created first (0700, like
// the runtime state directory): with the default path, a fresh install's
// config directory may not exist yet.
func openQueueDB(path string) (*queue.Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("create queue db directory: %w", err)
	}
	return queue.Open(path)
}

// tier0Problem is the tray's start and settings-reload check for
// offline.tier0ContainerRoot. Only NAS mode's offline ingest
// (IngestCardOffline) needs it, so it is required only when NAS mode
// (ingest.uploadStream: false) has an explicitly set offline.queueDbPath
// -- the condition this check always had. The default queue path does not
// make it required: a NAS install with the default queue keeps its online
// ingest (registrations still go through queue.db) and, as before the
// default existed, gets no offline fallback (offlineFallback). Upload mode
// never needs it: its outage path is the queued upload.
func tier0Problem(cfg config.Config) error {
	if !cfg.Ingest.EffectiveUploadStream() && cfg.QueueDBPathExplicit() && cfg.Offline.Tier0ContainerRoot == "" {
		return fmt.Errorf("offline.tier0ContainerRoot must be set in config when offline.queueDbPath is set (NAS mode, ingest.uploadStream: false)")
	}
	return nil
}

// offlineFallback reports whether the tray may fall back to NAS mode's
// offline ingest (IngestCardOffline) when the archive is unreachable: NAS
// mode, a Tier-0 root, and a queue. Upload mode never does -- it queues
// the upload instead.
func offlineFallback(cfg config.Config) bool {
	return !cfg.Ingest.EffectiveUploadStream() && cfg.Offline.Tier0ContainerRoot != "" && cfg.QueueDBPath() != ""
}
