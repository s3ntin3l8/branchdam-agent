package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
	"github.com/s3ntin3l8/branchdam-agent/internal/config"
	"github.com/s3ntin3l8/branchdam-agent/internal/ingest"
	"github.com/s3ntin3l8/branchdam-agent/internal/queue"
	"github.com/s3ntin3l8/branchdam-agent/internal/tray"
)

// resortQueue adapts queue.db to ingest.ResortQueue. A nil store is the
// "queue is off" case: there is nothing to hold back and no row to move.
type resortQueue struct{ store *queue.Store }

func (q resortQueue) HeldUpload(ctx context.Context, path string) (bool, error) {
	_, ok, err := q.store.UnfinishedUploadByLocalPath(ctx, path)
	return ok, err
}

func (q resortQueue) Relocate(ctx context.Context, from, to string) error {
	_, err := q.store.RelocateLocalPath(ctx, from, to)
	return err
}

func (q resortQueue) Hold(ctx context.Context, path string) error {
	return q.store.HoldLocalCopy(ctx, path)
}

func (q resortQueue) Release(ctx context.Context, path string) error {
	return q.store.ReleaseLocalCopy(ctx, path)
}

// resortQueueFor opens queue.db for a re-sort, or returns (nil, nil, nil)
// when the queue is off. The caller closes the store.
func resortQueueFor(cfg config.Config) (ingest.ResortQueue, *queue.Store, error) {
	path := cfg.QueueDBPath()
	if path == "" {
		return nil, nil, nil
	}
	store, err := openQueueDB(path)
	if err != nil {
		return nil, nil, fmt.Errorf("open queue db %q: %w", path, err)
	}
	return resortQueue{store: store}, store, nil
}

// runResortCmd implements `branchdam-agent resort -root <dir>` (plan) and
// `branchdam-agent resort -apply <plan.json>`: the manual, two-step re-sort
// of the local edit copies to the server's current paths. See
// internal/ingest/resort.go.
func runResortCmd(args []string) int {
	flagSet := flag.NewFlagSet("resort", flag.ContinueOnError)
	configPath := flagSet.String("config", "", "path to config file (default: ./config.yaml if present, else the per-user config directory)")
	root := flagSet.String("root", "", "plan: the folder to re-sort; ingest.localEditRoot itself or a folder inside it")
	apply := flagSet.String("apply", "", "apply: the resort-plan-*.json written by a plan run")
	timeout := flagSet.Duration("timeout", 6*time.Hour, "overall run timeout")
	if err := flagSet.Parse(args); err != nil {
		return 2
	}
	if (*root == "") == (*apply == "") {
		fmt.Fprintln(os.Stderr, "branchdam-agent resort: give exactly one of -root <dir> (plan) or -apply <plan.json>")
		return 2
	}

	resolvedPath, err := config.ResolvePath(*configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "branchdam-agent resort: resolve config path: %v\n", err)
		return 1
	}
	cfg, err := config.Load(resolvedPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "branchdam-agent resort: load config %q: %v\n", resolvedPath, err)
		return 1
	}
	if cfg.Ingest.LocalEditRoot == "" {
		fmt.Fprintln(os.Stderr, "branchdam-agent resort: ingest.localEditRoot must be set in config")
		return 1
	}

	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()

	if *apply != "" {
		return runResortApply(ctx, os.Stdout, cfg, *apply)
	}
	return runResortPlan(ctx, os.Stdout, cfg, filepath.Dir(resolvedPath), *root)
}

func runResortPlan(ctx context.Context, w io.Writer, cfg config.Config, configDir, root string) int {
	if _, _, err := ingest.ResolveResortRoot(cfg.Ingest.LocalEditRoot, root); err != nil {
		fmt.Fprintf(os.Stderr, "branchdam-agent resort: %v\n", err)
		if errors.Is(err, ingest.ErrResortRootOutside) {
			return 2
		}
		return 1
	}
	if cfg.Server.APIKey == "" {
		fmt.Fprintln(os.Stderr, "branchdam-agent resort: server.apiKey is empty in config")
		return 1
	}
	q, store, err := resortQueueFor(cfg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "branchdam-agent resort: %v\n", err)
		return 1
	}
	if store != nil {
		defer func() { _ = store.Close() }()
	}

	plan, err := ingest.PlanResort(ctx, ingest.ResortPlanOptions{
		LocalEditRoot: cfg.Ingest.LocalEditRoot,
		Root:          root,
		Checker:       branchdam.New(cfg.Server.BaseURL, cfg.Server.APIKey),
		Queue:         q,
		Timeout:       resortCheckTimeout(cfg),
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "branchdam-agent resort: plan failed, no plan written: %v\n", err)
		return 1
	}
	planPath, err := ingest.WriteResortPlan(configDir, plan)
	if err != nil {
		fmt.Fprintf(os.Stderr, "branchdam-agent resort: %v\n", err)
		return 1
	}
	printResortCounts(w, "plan", plan.Counts)
	_, _ = fmt.Fprintf(w, "plan: %s\napply it with: branchdam-agent resort -apply %s\n", planPath, planPath)
	_, _ = fmt.Fprintln(w, "note: moving local copies breaks editors (Luminar, Resolve, ...) that point at the old paths")
	return 0
}

func runResortApply(ctx context.Context, w io.Writer, cfg config.Config, planPath string) int {
	q, store, err := resortQueueFor(cfg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "branchdam-agent resort: %v\n", err)
		return 1
	}
	if store != nil {
		defer func() { _ = store.Close() }()
	}
	res, resultPath, err := ingest.ApplyResortFile(ctx, planPath, ingest.ResortApplyOptions{LocalEditRoot: cfg.Ingest.LocalEditRoot, Queue: q})
	if res != nil {
		printResortCounts(w, "apply", res.Counts)
		if resultPath != "" {
			_, _ = fmt.Fprintf(w, "result: %s\n", resultPath)
		}
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "branchdam-agent resort: %v\n", err)
		return 1
	}
	if res.Counts[ingest.ResortFailed] > 0 {
		return 1
	}
	return 0
}

// resortCheckTimeout is the per-request check-content bound: the pre-flight
// timeout of ingest, 30s by default.
func resortCheckTimeout(cfg config.Config) time.Duration {
	if s := cfg.Ingest.PreflightTimeoutSecs; s > 0 {
		return time.Duration(s) * time.Second
	}
	return 0
}

func printResortCounts(w io.Writer, what string, counts map[string]int) {
	keys := make([]string, 0, len(counts))
	for k := range counts {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if len(keys) == 0 {
		_, _ = fmt.Fprintf(w, "%s: no files\n", what)
	}
	for _, k := range keys {
		_, _ = fmt.Fprintf(w, "%s: %-18s %d\n", what, k, counts[k])
	}
}

// trayResorter is tray.Resorter over internal/ingest's re-sort. The config
// is read at each call, so a settings reload (a new edit root, a new key)
// applies to the next re-sort. Plan files go to the config directory.
type trayResorter struct {
	settings *configSettings
	// store is the tray's open queue.db (nil when the queue is off).
	store *queue.Store
	pick  func(ctx context.Context, title, start string) (string, error)
}

func (t *trayResorter) queue() ingest.ResortQueue {
	if t.store == nil {
		return nil
	}
	return resortQueue{store: t.store}
}

func (t *trayResorter) PickRoot(ctx context.Context) (string, error) {
	cfg := t.settings.currentConfig()
	editRoot, _, err := ingest.ResolveResortRoot(cfg.Ingest.LocalEditRoot, "")
	if err != nil {
		return "", err
	}
	root, err := t.pick(ctx, "Re-sort scratch to match server: choose a folder", editRoot)
	if err != nil {
		return "", err
	}
	return root, nil
}

func (t *trayResorter) Plan(ctx context.Context, root string) (tray.ResortPlanInfo, error) {
	cfg := t.settings.currentConfig()
	if cfg.Server.APIKey == "" {
		return tray.ResortPlanInfo{}, errors.New("server.apiKey is empty in config")
	}
	plan, err := ingest.PlanResort(ctx, ingest.ResortPlanOptions{
		LocalEditRoot: cfg.Ingest.LocalEditRoot,
		Root:          root,
		Checker:       branchdam.New(cfg.Server.BaseURL, cfg.Server.APIKey),
		Queue:         t.queue(),
		Timeout:       resortCheckTimeout(cfg),
	})
	if err != nil {
		return tray.ResortPlanInfo{}, err
	}
	planPath, err := ingest.WriteResortPlan(filepath.Dir(t.settings.path), plan)
	if err != nil {
		return tray.ResortPlanInfo{}, err
	}
	return tray.ResortPlanInfo{PlanPath: planPath, Counts: plan.Counts}, nil
}

func (t *trayResorter) Apply(ctx context.Context, planPath string) (tray.ResortApplyInfo, error) {
	cfg := t.settings.currentConfig()
	res, resultPath, err := ingest.ApplyResortFile(ctx, planPath, ingest.ResortApplyOptions{LocalEditRoot: cfg.Ingest.LocalEditRoot, Queue: t.queue()})
	info := tray.ResortApplyInfo{ResultPath: resultPath}
	if res != nil {
		info.Counts = res.Counts
	}
	return info, err
}

// revealFile shows path in Finder or Explorer (the folder, on Linux).
func revealFile(path string) error {
	switch runtime.GOOS {
	case "darwin":
		return exec.Command("open", "-R", path).Start()
	case "windows":
		return exec.Command("explorer", "/select,"+path).Start()
	default:
		return exec.Command("xdg-open", filepath.Dir(path)).Start()
	}
}
