package main

import (
	"context"
	"errors"
	"path/filepath"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
	"github.com/s3ntin3l8/branchdam-agent/internal/config"
	"github.com/s3ntin3l8/branchdam-agent/internal/exiftool"
	"github.com/s3ntin3l8/branchdam-agent/internal/ingest"
	"github.com/s3ntin3l8/branchdam-agent/internal/nodeindex"
	"github.com/s3ntin3l8/branchdam-agent/internal/tray"
	"github.com/s3ntin3l8/branchdam-agent/internal/xmpsync"
)

// xmpRefused outlives settings reloads, which rebuild the syncer.
var xmpRefused = &xmpsync.Latch{}

// xmpStateFile sits beside config.yaml in the per-user config directory.
const xmpStateFile = "xmp-sidecars.json"

var xmpStatePath = func() string {
	p, err := config.DefaultPath()
	if err != nil {
		return ""
	}
	return filepath.Join(filepath.Dir(p), xmpStateFile)
}

// xmpBuilder registers the XMP sidecar sync (internal/xmpsync).
var xmpBuilder = IntegrationBuilder{
	ID:     tray.IntegrationXMP,
	Title:  "XMP sidecars",
	NoPath: true,
	Current: func(cfg config.Config) config.CatalogSyncConfig {
		x := cfg.Integrations.XMP
		return config.CatalogSyncConfig{
			Enabled:             x.Enabled,
			DryRun:              x.DryRun,
			SyncIntervalMinutes: x.SyncIntervalMinutes,
			TimeoutSecs:         x.TimeoutSecs,
		}
	},
	Apply: func(cfg *config.Config, c config.CatalogSyncConfig) {
		cfg.Integrations.XMP = config.XMPSyncConfig{
			Enabled:             c.Enabled,
			DryRun:              c.DryRun,
			SyncIntervalMinutes: c.SyncIntervalMinutes,
			TimeoutSecs:         c.TimeoutSecs,
		}
	},
	Ready: func(cfg config.Config) bool {
		return cfg.Integrations.XMP.Enabled && cfg.Ingest.LocalEditRoot != "" && serverConfigured(cfg)
	},
	New: func(cfg config.Config, client *branchdam.Client) tray.IntegrationSyncer {
		x := cfg.Integrations.XMP
		return &xmpSyncer{
			client:        client,
			agentID:       cfg.AgentID,
			server:        cfg.Server.BaseURL,
			root:          cfg.Ingest.LocalEditRoot,
			exiftoolPath:  cfg.Ingest.ExiftoolPath,
			queueDBPath:   cfg.QueueDBPath(),
			nodeIndexPath: cfg.Integrations.NodeIndexPath,
			statePath:     xmpStatePath(),
			dryRun:        x.DryRun,
			timeout:       time.Duration(x.TimeoutSecsOrDefault()) * time.Second,
		}
	},
	Interval: func(cfg config.Config) time.Duration {
		return time.Duration(cfg.Integrations.XMP.SyncIntervalMinutesOrDefault()) * time.Minute
	},
	// Above the longest timeout the Settings form offers.
	PassTimeout: 15 * time.Minute,
}

// xmpSyncer implements tray.IntegrationSyncer over internal/xmpsync.
type xmpSyncer struct {
	client        *branchdam.Client
	agentID       string
	server        string
	root          string
	exiftoolPath  string
	queueDBPath   string
	nodeIndexPath string
	statePath     string
	dryRun        bool
	timeout       time.Duration
	hashes        nodeindex.HashCache
}

func (s *xmpSyncer) Sync(ctx context.Context) (tray.SyncSummary, error) {
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	summary := tray.SyncSummary{DryRun: s.dryRun, AnnotationsOnly: true}

	path, _ := ingest.ResolveExiftool(s.exiftoolPath)
	if path == "" {
		return summary, errors.New("xmp-sync: exiftool not found")
	}
	pool := exiftool.NewPool(path)
	defer pool.Close()

	var checker nodeindex.ContentChecker
	if s.client != nil {
		checker = s.client
	}
	index, _, content, closeResolver, err := buildNodeResolver(ctx, s.queueDBPath, s.nodeIndexPath, checker, nodeindex.WithHashCache(&s.hashes))
	if err != nil {
		return summary, err
	}
	defer closeResolver()
	contentResolver, _ := content.(xmpsync.ContentResolver)

	syncer := &xmpsync.Syncer{
		Root:      s.root,
		AgentID:   s.agentID,
		Server:    s.server,
		StatePath: s.statePath,
		Reader:    xmpsync.ExiftoolReader{Pool: pool},
		Index:     index,
		Content:   contentResolver,
		Poster:    s.client,
		Latch:     xmpRefused,
		DryRun:    s.dryRun,
	}
	stats, err := syncer.Sync(ctx)
	summary.AnnotationsSent = stats.Sent
	summary.AnnotationsRated = stats.Rated
	summary.AnnotationsPicks = stats.Picks
	summary.AnnotationsRejects = stats.Rejects
	summary.AnnotationsEdited = stats.Edited
	summary.AnnotationsUnresolved = stats.Unknown
	summary.AnnotationsSkipped = stats.Skipped
	summary.Errors = stats.Unreadable
	summary.Removed = stats.Removed
	return summary, err
}
