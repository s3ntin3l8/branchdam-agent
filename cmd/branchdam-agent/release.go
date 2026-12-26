package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
	"github.com/s3ntin3l8/branchdam-agent/internal/config"
	"github.com/s3ntin3l8/branchdam-agent/internal/queue"
	"github.com/s3ntin3l8/branchdam-agent/internal/release"
	"github.com/s3ntin3l8/branchdam-agent/internal/xmpsync"
)

// releaseStore opens queue.db for a release. A queue that is switched off
// still gets its rows marked when the file is there: turned on again, it
// must not report released files as deleted. nil means there is no queue.db.
func releaseStore(cfg config.Config) (*queue.Store, error) {
	path := cfg.QueueDBPath()
	if path == "" {
		if path = strings.TrimSpace(cfg.Offline.QueueDBPath); path == "" {
			def, err := config.DefaultQueueDBPath()
			if err != nil {
				return nil, nil
			}
			path = def
		}
		if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
	}
	store, err := openQueueDB(path)
	if err != nil {
		return nil, fmt.Errorf("open queue db %q: %w", path, err)
	}
	return store, nil
}

func releaseOptions(cfg config.Config, store *queue.Store, xmpState string) (release.Options, error) {
	if cfg.Server.APIKey == "" {
		return release.Options{}, errors.New("server.apiKey is empty in config")
	}
	if cfg.Ingest.LocalEditRoot == "" {
		return release.Options{}, errors.New("ingest.localEditRoot must be set in config")
	}
	return release.Options{
		EditRoot:    cfg.Ingest.LocalEditRoot,
		ArchiveRoot: cfg.Ingest.ArchiveRoot,
		Protected:   []string{cfg.Ingest.EditInboxFolder},
		Server:      branchdam.New(cfg.Server.BaseURL, cfg.Server.APIKey),
		Store:       store,
		Sidecars: xmpsync.Ledger{
			StatePath: xmpState,
			Key:       xmpsync.CatalogKey(cfg.AgentID, cfg.Ingest.LocalEditRoot),
			Server:    cfg.Server.BaseURL,
		},
		Timeout: resortCheckTimeout(cfg),
	}, nil
}

// runReleaseCmd implements `branchdam-agent release [-dry-run] [-yes]
// <folder or file>...`: it frees space by removing local edit copies the
// server holds. See internal/release.
func runReleaseCmd(args []string) int {
	flagSet := flag.NewFlagSet("release", flag.ContinueOnError)
	configPath := flagSet.String("config", "", "path to config file (default: ./config.yaml if present, else the per-user config directory)")
	dryRun := flagSet.Bool("dry-run", false, "show what would be released without removing anything")
	yes := flagSet.Bool("yes", false, "do not ask before releasing")
	if err := flagSet.Parse(args); err != nil {
		return 2
	}
	if flagSet.NArg() == 0 {
		fmt.Fprintln(os.Stderr, "branchdam-agent release: give at least one folder or file under ingest.localEditRoot")
		return 2
	}
	fail := func(err error) int {
		fmt.Fprintf(os.Stderr, "branchdam-agent release: %v\n", err)
		return 1
	}
	resolvedPath, err := config.ResolvePath(*configPath)
	if err != nil {
		return fail(fmt.Errorf("resolve config path: %w", err))
	}
	cfg, err := config.Load(resolvedPath)
	if err != nil {
		return fail(fmt.Errorf("load config %q: %w", resolvedPath, err))
	}
	store, err := releaseStore(cfg)
	if err != nil {
		return fail(err)
	}
	if store != nil {
		defer func() { _ = store.Close() }()
	}
	xmpConfigPath = resolvedPath
	opts, err := releaseOptions(cfg, store, xmpStatePath())
	if err != nil {
		return fail(err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return runRelease(ctx, os.Stdin, os.Stdout, opts, flagSet.Args(), *dryRun, *yes)
}

func runRelease(ctx context.Context, in io.Reader, w io.Writer, opts release.Options, selection []string, dryRun, yes bool) int {
	plan, err := release.Plan(ctx, opts, selection)
	if err != nil {
		fmt.Fprintf(os.Stderr, "branchdam-agent release: %v\n", err)
		return 1
	}
	for _, it := range plan.Items {
		final := ""
		if it.Final {
			final = ", deleted for good"
		}
		_, _ = fmt.Fprintf(w, "release %s (%d bytes%s)\n", it.Path, it.Size+it.SidecarBytes, final)
		for _, s := range it.Sidecars {
			_, _ = fmt.Fprintf(w, "  with %s\n", s)
		}
	}
	printKept(w, plan)
	_, _ = fmt.Fprintf(w, "%d files to release (%d bytes), %d kept\n", len(plan.Items), plan.Bytes, len(plan.Kept))
	if dryRun || len(plan.Items) == 0 {
		return 0
	}
	if plan.FinalCount > 0 {
		_, _ = fmt.Fprintf(w, "WARNING: there is no system trash for %d of these files. Deleting them is final.\n", plan.FinalCount)
	}
	if plan.TrashNote != "" {
		_, _ = fmt.Fprintln(w, "note: "+plan.TrashNote)
	}
	if !yes {
		_, _ = fmt.Fprint(w, "Release them? [y/N] ")
		answer, _ := bufio.NewReader(in).ReadString('\n')
		if a := strings.ToLower(strings.TrimSpace(answer)); a != "y" && a != "yes" {
			_, _ = fmt.Fprintln(w, "nothing released")
			return 0
		}
	}
	done, err := release.Apply(ctx, opts, plan)
	if done != nil {
		printKept(w, done)
		for _, it := range done.Items {
			if it.Warning != "" {
				_, _ = fmt.Fprintf(w, "warning %s: %s\n", it.Path, it.Warning)
			}
		}
		_, _ = fmt.Fprintf(w, "released %d files (%d bytes)\n", len(done.Items), done.Bytes)
		if len(done.Items) > done.FinalCount {
			_, _ = fmt.Fprintln(w, "files in the system trash still use space until it is emptied")
		}
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "branchdam-agent release: %v\n", err)
		return 1
	}
	return 0
}

func printKept(w io.Writer, rep *release.Report) {
	for _, k := range rep.Kept {
		_, _ = fmt.Fprintf(w, "keep    %s: %s\n", k.Path, k.Reason)
	}
}
