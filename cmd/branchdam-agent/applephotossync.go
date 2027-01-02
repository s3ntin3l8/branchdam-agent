package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/applephotos"
	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
	"github.com/s3ntin3l8/branchdam-agent/internal/config"
	"github.com/s3ntin3l8/branchdam-agent/internal/nodeindex"
)

// defaultPhotosLibrary returns ~/Pictures/Photos Library.photoslibrary, or ""
// when the home directory is unknown.
func defaultPhotosLibrary() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, "Pictures", "Photos Library.photoslibrary")
}

// runApplePhotosSyncCmd implements `branchdam-agent applephotos-sync` (issue
// #46): read an Apple Photos library read-only and link each edited photo's
// full-size render to its original as a DERIVED_FROM edge, and (issue #397,
// -live-photos, default on) each Live Photo's video half to its still,
// resolving both ends by content (BLAKE3 + check-content). See
// internal/applephotos and docs/apple-photos-library.md.
func runApplePhotosSyncCmd(args []string) int {
	return runApplePhotosSync(args, os.Stdout)
}

func runApplePhotosSync(args []string, stdout io.Writer) int {
	const name = "branchdam-agent applephotos-sync"
	fs := flag.NewFlagSet("applephotos-sync", flag.ContinueOnError)
	configPath := fs.String("config", "", "path to branchdam-agent config file (default: ./config.yaml if present, else the per-user config directory)")
	libraryPath := fs.String("library", defaultPhotosLibrary(), "path to the Photos library bundle")
	dryRun := fs.Bool("dry-run", false, "hash and resolve both ends through check-content and count, but emit no edges (still needs server config)")
	livePhotos := fs.Bool("live-photos", true, "also link each Live Photo's video half to its still (-live-photos=false skips the pairing)")
	dumpSchema := fs.Bool("dump-schema", false, "print the tables and columns the queries use with their presence, and exit")
	timeout := fs.Duration("timeout", 30*time.Minute, "overall command timeout (hashing full-size files takes a while)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *libraryPath == "" {
		fmt.Fprintf(os.Stderr, "%s: -library is required (the home directory is unknown, so there is no default)\n", name)
		return 2
	}

	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()

	if *dumpSchema {
		presence, err := applephotos.DumpSchema(ctx, *libraryPath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "%s: %v\n", name, err)
			return 1
		}
		missing := 0
		for _, p := range presence {
			state := "present"
			if !p.Present {
				state = "MISSING"
				missing++
			}
			if _, err := fmt.Fprintf(stdout, "%s.%s\t%s\n", p.Table, p.Column, state); err != nil {
				fmt.Fprintf(os.Stderr, "%s: write schema dump: %v\n", name, err)
				return 1
			}
		}
		_, _ = fmt.Fprintf(stdout, "schema mapping %s: %d of %d required column(s) missing\n",
			applephotos.SchemaMappingVersion, missing, len(presence))
		return 0
	}

	// Open the library first: a missing Full Disk Access grant is the most
	// likely first-run failure, and its error (ErrNoFullDiskAccess) carries
	// the instruction to fix it.
	lib, err := applephotos.Open(ctx, *libraryPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", name, err)
		return 1
	}
	defer func() { _ = lib.Close() }()

	// Resolving an end is a check-content call, so even -dry-run needs the
	// server: unlike luminar-sync, there is no offline dry run.
	resolvedPath, err := config.ResolvePath(*configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: resolve config path: %v\n", name, err)
		return 1
	}
	cfg, err := config.Load(resolvedPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: load config %q: %v\n", name, resolvedPath, err)
		return 1
	}
	// Validate checks the whole config; only server.apiKey matters here.
	for _, p := range cfg.Validate() {
		fmt.Fprintf(os.Stderr, "%s: warning: config problem: %s\n", name, p)
	}
	if cfg.Server.APIKey == "" {
		fmt.Fprintf(os.Stderr, "%s: server.apiKey is empty in config (check-content needs the server, even with -dry-run)\n", name)
		return 2
	}

	client := branchdam.New(cfg.Server.BaseURL, cfg.Server.APIKey)
	syncer := &applephotos.Syncer{
		Library:    lib,
		Checker:    client,
		Client:     client,
		AgentID:    cfg.AgentID,
		DryRun:     *dryRun,
		LivePhotos: *livePhotos,
		// An edited Live Photo's original is also its still: read it once.
		Hashes: &nodeindex.HashCache{},
	}
	stats, err := syncer.Sync(ctx)
	prefix := "applephotos-sync"
	if *dryRun {
		prefix += " (dry run)"
	}
	_, _ = fmt.Fprintf(stdout,
		"%s: %d edited asset(s): %d emitted, %d original missing or not local, %d render missing, %d render ambiguous, %d original unresolved, %d render unresolved, %d error(s)\n",
		prefix, stats.EditedAssets, stats.Emitted, stats.OriginalMissing, stats.RenderMissing,
		stats.RenderAmbiguous, stats.OriginalUnresolved, stats.RenderUnresolved, stats.Errors)
	if *livePhotos {
		_, _ = fmt.Fprintf(stdout,
			"%s: %d live photo(s): %d emitted, %d still missing or not local, %d video missing or not local, %d video row not exactly one, %d still unresolved, %d video unresolved, %d error(s)\n",
			prefix, stats.LivePhotos, stats.LiveEmitted, stats.LiveStillMissing, stats.LiveVideoMissing,
			stats.LiveVideoRowCount, stats.LiveStillUnresolved, stats.LiveVideoUnresolved, stats.LiveErrors)
	} else {
		_, _ = fmt.Fprintf(stdout, "%s: live photo pairing skipped (-live-photos=false)\n", prefix)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", name, err)
		return 1
	}
	if stats.Errors > 0 || stats.LiveErrors > 0 {
		return 1
	}
	return 0
}
