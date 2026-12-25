package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
	"github.com/s3ntin3l8/branchdam-agent/internal/config"
	"github.com/s3ntin3l8/branchdam-agent/internal/eject"
	"github.com/s3ntin3l8/branchdam-agent/internal/ingest"
	"github.com/s3ntin3l8/branchdam-agent/internal/tray"
)

// runIngestCmd implements `branchdam-agent ingest --card <path> --config
// <path>`: the headless entry point issue #2 requires so the ingest core is
// testable in CI without a UI, and the same code path a later tray PR
// drives. One-shot: ingest --card takes an already-resolved card directory
// (a mounted volume, or a fixture directory in a test) and processes it
// once, then exits -- polling for card insertion/removal
// (internal/ingest.Detector) is separate, real, tested library code this
// subcommand does not yet drive automatically (that wiring belongs to the
// tray, per issue #2's stated scope).
func runIngestCmd(args []string) int {
	fs := flag.NewFlagSet("ingest", flag.ContinueOnError)
	configPath := fs.String("config", "", "path to config file (default: ./config.yaml if present, else the per-user config directory)")
	cardPath := fs.String("card", "", "path to the card's root directory (a mounted volume, or a fixture directory)")
	timeout := fs.Duration("timeout", 0, "overall time limit for the whole ingest run, e.g. 2h (0 or less = no limit)")
	offline := fs.Bool("offline", false, "offline mode (issue #4): write the local copy only, queue the archive copy and EVENT_NODE_CREATED in queue.db for a later `queue-drain` -- see offline.* in config and docs/offline-queue.md")
	upload := fs.Bool("upload", false, "direct HTTP streaming upload to POST /api/v1/agent/upload instead of local archiveRoot dual-write")
	inPlace := fs.Bool("in-place", false, "upload the files from where they are, without a local copy: nothing is written under ingest.localEditRoot and nothing is queued, so files that cannot be sent now are reported not uploaded -- run the import again. Upload mode only: refused with -offline or in NAS mode")
	allowedExts := fs.String("allowed-extensions", "", "comma-separated allowlist of file extensions (issue #159, override of ingest.allowedExtensions in config.yaml). Case-insensitive, leading dot optional on each entry. Empty = no override.")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *cardPath == "" {
		fmt.Fprintln(os.Stderr, "branchdam-agent ingest: -card is required")
		return 2
	}
	if *inPlace && *offline {
		fmt.Fprintln(os.Stderr, "branchdam-agent ingest: -in-place cannot be combined with -offline: in place uploads straight to the server and queues nothing")
		return 2
	}

	resolvedPath, err := config.ResolvePath(*configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "branchdam-agent ingest: resolve config path: %v\n", err)
		return 1
	}
	cfg, err := config.Load(resolvedPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "branchdam-agent ingest: load config %q: %v\n", resolvedPath, err)
		return 1
	}
	if *upload {
		cfg.Ingest.UploadStream = new(true)
	}
	if *allowedExts != "" {
		// Override config's allowlist for this invocation only. Normalized
		// the same way internal/ingest/filter.go normalizes it at
		// comparison time (lowercase + TrimPrefix ".") so what an
		// operator types on the CLI matches what's compared against a
		// file's extNoDot. Empty-string entries (e.g. a trailing comma)
		// are dropped rather than treated as a literal "" extension,
		// which the filter would otherwise interpret as "this empty
		// string is on the list" via its `if ext == ""` short-circuit
		// (the safer default -- see filter.go's doc comment on why
		// ext=="" is never filtered).
		raw := strings.Split(*allowedExts, ",")
		exts := make([]string, 0, len(raw))
		for _, e := range raw {
			e = strings.TrimSpace(strings.TrimPrefix(strings.ToLower(e), "."))
			if e != "" {
				exts = append(exts, e)
			}
		}
		cfg.Ingest.AllowedExtensions = exts
	}
	if *inPlace && !cfg.Ingest.EffectiveUploadStream() {
		fmt.Fprintln(os.Stderr, "branchdam-agent ingest: -in-place needs upload mode (ingest.uploadStream: true, or -upload); NAS mode is in effect")
		return 2
	}
	if cfg.Server.APIKey == "" {
		fmt.Fprintln(os.Stderr, "branchdam-agent ingest: server.apiKey is empty in config")
		return 1
	}
	if cfg.Ingest.LocalEditRoot == "" {
		fmt.Fprintln(os.Stderr, "branchdam-agent ingest: ingest.localEditRoot must be set in config")
		return 1
	}
	if !cfg.Ingest.EffectiveUploadStream() && cfg.Ingest.ArchiveRoot == "" {
		fmt.Fprintln(os.Stderr, "branchdam-agent ingest: ingest.archiveRoot must be set in config in NAS mode (ingest.uploadStream: false) unless -upload is given")
		return 1
	}

	client := newServerClient(cfg, resolvedPath)
	engine := ingest.NewEngine(client, cfg.AgentID, cfg.Ingest, cfg.PathMappings)
	// This process exits right after this command returns -- a pooled
	// exiftool subprocess left running would just be orphaned, not reaped
	// by a finalizer that never gets a chance to run (see
	// internal/exiftool's package doc for why sync.Pool eviction alone
	// can't be relied on for that).
	defer engine.Exiftool.Close()

	ctx, cancel := ingestContext(*timeout)
	defer cancel()
	// Deferred so every exit below names the flag, whether the limit
	// surfaced as a run error or as per-file failures in the report.
	defer func() { reportIngestTimeout(os.Stderr, ctx, *timeout) }()

	// Synchronize naming template from server handshake if available
	if hs, err := client.Handshake(ctx, branchdam.HandshakeRequest{AgentID: cfg.AgentID}); err == nil && hs.NamingTemplate != "" {
		cfg.Ingest.PathTemplate = hs.NamingTemplate
		engine.Ingest.PathTemplate = hs.NamingTemplate
	}

	if *offline {
		return runIngestOffline(ctx, engine, cfg, *cardPath)
	}

	// With a queue configured, online ingest records each file's
	// registration in queue.db before POSTing it, so one the server
	// doesn't accept is retried by `queue-drain` (or the tray's drain
	// timer) instead of leaving a copied-but-unregistered file.
	if cfg.QueueDBPath() != "" {
		store, err := openQueueDB(cfg.QueueDBPath())
		if err != nil {
			fmt.Fprintf(os.Stderr, "branchdam-agent ingest: open queue db %q: %v\n", cfg.QueueDBPath(), err)
			return 1
		}
		defer func() { _ = store.Close() }()
		engine.Queue = store
	}

	start := time.Now()
	if *inPlace {
		ctx = ingest.WithInPlace(ctx)
	}
	result, err := engine.IngestCard(ctx, *cardPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "branchdam-agent ingest: %v\n", err)
		return 1
	}

	if *inPlace {
		// Nothing was copied off the folder, so there is no "safe to eject"
		// and no auto-eject.
		if !printInPlaceReport(os.Stdout, *cardPath, result, time.Since(start)) {
			return 1
		}
		return 0
	}

	ok := printIngestReport(os.Stdout, *cardPath, result, time.Since(start))
	if !ok {
		return 1
	}
	maybeAutoEject(os.Stderr, "branchdam-agent ingest", cfg, *cardPath, eject.IsMountPoint, eject.Eject)
	return 0
}

// ingestContext is the context for one `ingest` run. A timeout of 0 or less
// sets no overall limit: how long a card takes depends on its size and the
// link, and each server request has its own limits.
func ingestContext(timeout time.Duration) (context.Context, context.CancelFunc) {
	if timeout <= 0 {
		return context.WithCancel(context.Background())
	}
	return context.WithTimeout(context.Background(), timeout)
}

// reportIngestTimeout says so on w when the -timeout limit expired, since
// the errors it causes only mention a context deadline.
func reportIngestTimeout(w io.Writer, ctx context.Context, timeout time.Duration) {
	if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return
	}
	_, _ = fmt.Fprintf(w, "branchdam-agent ingest: the -timeout limit of %s expired before the run finished; run it again with a larger -timeout, or without one (no limit)\n", timeout)
}

// maybeAutoEject ejects cardPath after a clean headless ingest, but only
// when ingest.autoEject is on and cardPath is exactly a card volume root:
// an immediate child of an ingest.cardRoots entry that holds neither the
// archive nor the local edit root -- the same structural check the tray
// applies (tray.IsCardVolumeRoot). `ingest -card` takes any path, so
// without it `-card /Volumes/NAS` would unmount the archive share.
// cardPath must also be a mount point (isMountPoint; an error counts as
// "not one"), so a plain folder under a cardRoots entry never takes the
// disk holding it offline.
func maybeAutoEject(w io.Writer, prefix string, cfg config.Config, cardPath string, isMountPoint func(string) (bool, error), ejectFn func(string) error) {
	if !cfg.Ingest.AutoEject {
		return
	}
	if !tray.IsCardVolumeRoot(cardPath, cfg.Ingest.CardRoots, cfg.Ingest.ArchiveRoot, cfg.Ingest.LocalEditRoot, cfg.Ingest.EditInboxFolder) {
		_, _ = fmt.Fprintf(w, "%s: auto-eject skipped: %s is not a card volume under ingest.cardRoots (or it holds the archive or local edit root)\n", prefix, cardPath)
		return
	}
	if mounted, err := isMountPoint(cardPath); err != nil {
		_, _ = fmt.Fprintf(w, "%s: auto-eject skipped: cannot tell whether %s is a mount point: %v\n", prefix, cardPath, err)
		return
	} else if !mounted {
		_, _ = fmt.Fprintf(w, "%s: auto-eject skipped: %s is not a mount point\n", prefix, cardPath)
		return
	}
	if err := ejectFn(cardPath); err != nil {
		_, _ = fmt.Fprintf(w, "%s: auto-eject failed: %v\n", prefix, err)
	}
}

// runIngestOffline is `ingest -offline`'s body: open queue.db, wire it and
// Tier0ContainerRoot into the Engine, and run IngestCardOffline instead of
// IngestCard. Unlike the online path, a per-file Err here is the only
// failure mode that matters at ingest time -- everything else (submission,
// archive copy, rebase) is queued for `queue-drain` to finish later.
func runIngestOffline(ctx context.Context, engine *ingest.Engine, cfg config.Config, cardPath string) int {
	if cfg.QueueDBPath() == "" {
		fmt.Fprintln(os.Stderr, "branchdam-agent ingest -offline: the queue is off (offline.queueEnabled: false) -- it must be on")
		return 1
	}
	if cfg.Offline.Tier0ContainerRoot == "" {
		fmt.Fprintln(os.Stderr, "branchdam-agent ingest -offline: offline.tier0ContainerRoot must be set in config")
		return 1
	}
	if cfg.Ingest.ArchiveRoot == "" {
		fmt.Fprintln(os.Stderr, "branchdam-agent ingest -offline: ingest.archiveRoot must be set in config")
		return 1
	}
	if len(cfg.PathMappings) == 0 {
		fmt.Fprintln(os.Stderr, "branchdam-agent ingest -offline: pathMappings must be set in config")
		return 1
	}

	store, err := openQueueDB(cfg.QueueDBPath())
	if err != nil {
		fmt.Fprintf(os.Stderr, "branchdam-agent ingest -offline: open queue db %q: %v\n", cfg.QueueDBPath(), err)
		return 1
	}
	defer func() { _ = store.Close() }()

	engine.Queue = store
	engine.Tier0ContainerRoot = cfg.Offline.Tier0ContainerRoot

	start := time.Now()
	result, err := engine.IngestCardOffline(ctx, cardPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "branchdam-agent ingest -offline: %v\n", err)
		return 1
	}

	exitCode := printOfflineIngestReport(os.Stdout, cardPath, result, time.Since(start))
	if exitCode == 0 {
		maybeAutoEject(os.Stderr, "branchdam-agent ingest -offline", cfg, cardPath, eject.IsMountPoint, eject.Eject)
	}
	return exitCode
}

// printOfflineIngestReport mirrors printIngestReport's shape, adapted to
// OfflineFileResult's fields: there is no EventID to print (see that type's
// doc comment), and "safe to eject" only ever gates on the local copy
// verifying -- the archive copy and rebase are `queue-drain`'s job, not
// this command's.
func printOfflineIngestReport(w io.Writer, cardPath string, result ingest.OfflineCardResult, elapsed time.Duration) int {
	_, _ = fmt.Fprintln(w, "branchdam-agent ingest -offline")
	_, _ = fmt.Fprintln(w, "===============================")
	_, _ = fmt.Fprintf(w, "card: %s\n\n", cardPath)

	ok := true
	hasQueueRows := false
	queued, resumed, skipped, failed := 0, 0, 0, 0
	for _, f := range result.Files {
		hasQueueRows = hasQueueRows || f.Queued
		source := ingestReportSource(f.SourcePath, f.Duplicate)
		switch f.Outcome() {
		case ingest.OfflineOutcomeFailed:
			failed++
			ok = false
			if f.Err != nil {
				_, _ = fmt.Fprintf(w, "[FAIL] %s: %v\n", source, f.Err)
			} else {
				_, _ = fmt.Fprintf(w, "[FAIL] %s: neither copied nor resumed from a previous run\n", source)
			}
		case ingest.OfflineOutcomeResumed:
			resumed++
			_, _ = fmt.Fprintf(w, "[RESUMED] %s -> %s (nodeUuid=%s, already queued by a previous run with the same size and mtime)\n",
				source, f.LocalPath, f.NodeUUID)
		case ingest.OfflineOutcomeSkipped:
			skipped++
			_, _ = fmt.Fprintf(w, "[SKIP] %s: %s\n", source, f.SkipReason)
		case ingest.OfflineOutcomeQueued:
			queued++
			inline := "not yet submitted"
			if f.SubmittedInline {
				inline = "submitted"
			}
			_, _ = fmt.Fprintf(w, "[QUEUED] %s -> %s (nodeUuid=%s, EVENT_NODE_CREATED %s, localVerify=%s)\n",
				source, f.LocalPath, f.NodeUUID, inline, f.LocalVerify.Method)
		}
	}

	_, _ = fmt.Fprintln(w)
	_, _ = fmt.Fprintf(w, "%d queued, %d resumed, %d skipped, %d failed (%s)\n", queued, resumed, skipped, failed, elapsed.Round(time.Millisecond))
	if ok && hasQueueRows {
		_, _ = fmt.Fprintln(w, "safe to eject -- archive copy and server rebase are pending; run `branchdam-agent queue-drain` on reconnect")
	} else if ok {
		_, _ = fmt.Fprintln(w, "safe to eject")
	} else {
		_, _ = fmt.Fprintln(w, "NOT safe to eject -- one or more files failed")
	}
	if !ok {
		return 1
	}
	return 0
}

// printInPlaceReport is printIngestReport for `ingest -in-place`: files are
// uploaded from where they sit, so there is no local copy to name, nothing is
// queued, and "safe to eject" does not apply. A file not uploaded (held back
// by a metered link or an unreachable server) makes the run not OK: run it
// again, and only the files the server does not hold yet are sent.
func printInPlaceReport(w io.Writer, folder string, result ingest.CardResult, elapsed time.Duration) bool {
	_, _ = fmt.Fprintln(w, "branchdam-agent ingest -in-place")
	_, _ = fmt.Fprintln(w, "================================")
	_, _ = fmt.Fprintf(w, "folder: %s\n\n", folder)

	ok := true
	uploaded, known, failed, notUploaded := 0, 0, 0, 0
	for _, f := range result.Files {
		source := ingestReportSource(f.SourcePath, f.Duplicate)
		switch {
		case f.Err != nil:
			failed++
			ok = false
			_, _ = fmt.Fprintf(w, "[FAIL] %s: %v\n", source, f.Err)
		case f.Deferred:
			notUploaded++
			ok = false
			_, _ = fmt.Fprintf(w, "[NOT UPLOADED] %s: %s\n", source, f.SkipReason)
		case f.Skipped:
			known++
			_, _ = fmt.Fprintf(w, "[SKIP] %s: %s\n", source, f.SkipReason)
		default:
			uploaded++
			_, _ = fmt.Fprintf(w, "[OK]   %s -> %s (nodeUuid=%s)\n", source, f.ArchivePath, f.NodeUUID)
		}
	}
	_, _ = fmt.Fprintln(w)
	_, _ = fmt.Fprintf(w, "%d uploaded, %d already on the server or skipped, %d not uploaded, %d failed (%s)\n", uploaded, known, notUploaded, failed, elapsed.Round(time.Millisecond))
	if notUploaded > 0 {
		_, _ = fmt.Fprintln(w, "files not uploaded were not queued -- run the same import again later; only files the server does not hold yet are sent")
	}
	if failed > 0 {
		_, _ = fmt.Fprintln(w, "one or more files failed -- run the import again once the cause is fixed")
	}
	return ok
}

// printIngestReport writes a per-file summary and returns whether every
// file that should have been submitted succeeded (a sidecar's deliberate
// skip does not count as a failure).
func printIngestReport(w io.Writer, cardPath string, result ingest.CardResult, elapsed time.Duration) bool {
	_, _ = fmt.Fprintln(w, "branchdam-agent ingest")
	_, _ = fmt.Fprintln(w, "======================")
	_, _ = fmt.Fprintf(w, "card: %s\n\n", cardPath)

	ok := true
	submitted, skipped, failed, deferred := 0, 0, 0, 0
	for _, f := range result.Files {
		source := ingestReportSource(f.SourcePath, f.Duplicate)
		switch {
		case f.Err != nil:
			failed++
			ok = false
			_, _ = fmt.Fprintf(w, "[FAIL] %s: %v\n", source, f.Err)
		case f.Deferred:
			deferred++
			ok = false
			_, _ = fmt.Fprintf(w, "[DEFERRED] %s: %s\n", source, f.SkipReason)
		case f.Skipped:
			skipped++
			_, _ = fmt.Fprintf(w, "[SKIP] %s: %s\n", source, f.SkipReason)
		default:
			submitted++
			gps := ""
			if f.GPSSource != "" {
				gps = fmt.Sprintf(", gps=%s", f.GPSSource)
			}
			if f.UploadQueueID != "" {
				// A metered-deferred upload recorded in queue.db: nothing
				// reached the server yet, so there is no archive path or
				// event -- the local copy is what waits for queue-drain.
				_, _ = fmt.Fprintf(w, "[OK]   %s -> %s (upload queued for queue-drain, localVerify=%s%s)\n",
					source, f.LocalPath, f.LocalVerify.Method, gps)
				continue
			}
			eventID := f.EventID
			if f.Queued {
				eventID = "pending (queued for queue-drain)"
			}
			_, _ = fmt.Fprintf(w, "[OK]   %s -> %s (eventId=%s, archiveVerify=%s, localVerify=%s%s)\n",
				source, f.ArchivePath, eventID, f.ArchiveVerify.Method, f.LocalVerify.Method, gps)
		}
	}

	_, _ = fmt.Fprintln(w)
	_, _ = fmt.Fprintf(w, "%d submitted, %d skipped, %d deferred, %d failed (%s)\n", submitted, skipped, deferred, failed, elapsed.Round(time.Millisecond))
	switch {
	case ok:
		_, _ = fmt.Fprintln(w, "safe to eject")
	case failed > 0:
		_, _ = fmt.Fprintln(w, "NOT safe to eject -- one or more files failed")
	default:
		_, _ = fmt.Fprintln(w, "NOT safe to eject -- uploads deferred on a metered connection; re-run on an unmetered connection")
	}
	return ok
}

func ingestReportSource(path string, duplicate bool) string {
	if duplicate {
		return path + " [duplicate filename]"
	}
	return path
}
