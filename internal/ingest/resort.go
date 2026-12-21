package ingest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
	"github.com/s3ntin3l8/branchdam-agent/internal/hashing"
)

// Re-sort: a manual, two-step move of the local edit copies under
// Ingest.LocalEditRoot to the path the server now holds each file at.
//
// In upload mode a copy takes its folder from the server's relativePath once,
// at upload time. When the naming template changes, or the server re-paths
// its archive, the local layout drifts. The agent cannot repair that from
// queue.db (a normal online upload leaves no row), so the plan identifies
// each file by content: BLAKE3 through check-content, which answers the
// node's lifecycleState and current relativePath.
//
//   - PlanResort is read-only: it walks a root, hashes, asks the server and
//     returns the plan. Any failed lookup ends it with an error, never a
//     guess, so no plan is produced.
//   - ApplyResort moves the planned files. The plan file is treated as
//     untrusted input: every path is re-checked to stay inside LocalEditRoot,
//     every source is re-stat'ed against the plan, and nothing is ever
//     overwritten or copied (a rename across volumes is reported, not done).
//
// The core is UI-free (invariant 13); internal/tray and the resort
// subcommand drive it.

// Plan item statuses. ResortMove is the only status ApplyResort acts on.
const (
	ResortMove            = "move"
	ResortNotOnServer     = "not-on-server"
	ResortTrashedOnServer = "trashed-on-server"
	ResortAlreadyInPlace  = "already-in-place"
	ResortUnsafePath      = "unsafe-path"
	ResortTargetExists    = "target-exists"
	ResortDuplicate       = "duplicate"
)

// Apply outcomes (ResortUnsafePath and ResortTargetExists are reused).
const (
	ResortMoved       = "moved"
	ResortChanged     = "changed"
	ResortCrossDevice = "cross-device"
	ResortFailed      = "failed"
)

// resortPlanVersion is the plan file's format version.
const resortPlanVersion = 1

// resortCheckTimeout bounds one check-content call when the caller sets none.
const resortCheckTimeout = 30 * time.Second

// ErrResortRootOutside is returned when the walked root does not resolve to
// a directory inside Ingest.LocalEditRoot (after symlinks).
var ErrResortRootOutside = errors.New("resort: the folder is not inside the local edit root")

// errResortCrossDevice marks a move that would cross volumes.
var errResortCrossDevice = errors.New("resort: source and target are on different volumes")

// ResortItem is one file of a plan or a result.
type ResortItem struct {
	From   string    `json:"from"`
	To     string    `json:"to"`
	Status string    `json:"status"`
	Reason string    `json:"reason"`
	Size   int64     `json:"size"`
	MTime  time.Time `json:"mtime"`
	Blake3 string    `json:"blake3"`
}

// ResortPlan is the read-only outcome of PlanResort. Paths are symlink-
// resolved.
type ResortPlan struct {
	Version       int            `json:"version"`
	CreatedAt     time.Time      `json:"createdAt"`
	LocalEditRoot string         `json:"localEditRoot"`
	Root          string         `json:"root"`
	Counts        map[string]int `json:"counts"`
	Items         []ResortItem   `json:"items"`
}

// ResortResult is the outcome of ApplyResort.
type ResortResult struct {
	Version   int            `json:"version"`
	PlanPath  string         `json:"planPath"`
	AppliedAt time.Time      `json:"appliedAt"`
	Counts    map[string]int `json:"counts"`
	Items     []ResortItem   `json:"items"`
}

// ResortQueue is the slice of queue.db re-sort needs. It may be nil (no
// queue); cmd/branchdam-agent adapts *queue.Store.
type ResortQueue interface {
	// HeldUpload reports whether path is the local copy of an upload that
	// has not finished (pending, failed or trashed on the server): such a
	// file is waiting on the agent and must not move.
	HeldUpload(ctx context.Context, path string) (bool, error)
	// Relocate points every queue row whose local_path is from at to. The
	// local-copy sweep reads a missing local_path as "the operator deleted
	// the copy", so rows are updated BEFORE the file moves.
	Relocate(ctx context.Context, from, to string) error
	// Hold hides the rows whose local_path is path from the deleted-copy
	// sweep (used while a file is renamed without hard links, when a row
	// briefly names a path with no file); Release undoes it.
	Hold(ctx context.Context, path string) error
	Release(ctx context.Context, path string) error
}

// ResortPlanOptions configures PlanResort.
type ResortPlanOptions struct {
	// LocalEditRoot is Ingest.LocalEditRoot as configured (queue rows hold
	// paths under this spelling).
	LocalEditRoot string
	// Root is the folder to walk; empty means LocalEditRoot.
	Root string
	// Checker is the branchDAM client (check-content).
	Checker interface {
		CheckContent(ctx context.Context, q branchdam.ContentCheckQuery) (branchdam.ContentCheckResult, error)
	}
	Queue ResortQueue
	// Timeout bounds each check-content call (30s when <= 0).
	Timeout time.Duration
	Now     func() time.Time
}

// ResolveResortRoot resolves localEditRoot and root (empty root means
// localEditRoot) through symlinks and requires root to be an existing
// directory inside localEditRoot (or equal to it).
func ResolveResortRoot(localEditRoot, root string) (resolvedEditRoot, resolvedRoot string, err error) {
	if strings.TrimSpace(localEditRoot) == "" {
		return "", "", errors.New("resort: ingest.localEditRoot is not set")
	}
	resolvedEditRoot, err = resolveDir(localEditRoot)
	if err != nil {
		return "", "", fmt.Errorf("resort: local edit root %q: %w", localEditRoot, err)
	}
	if strings.TrimSpace(root) == "" {
		return resolvedEditRoot, resolvedEditRoot, nil
	}
	resolvedRoot, err = resolveDir(root)
	if err != nil {
		return "", "", fmt.Errorf("resort: folder %q: %w", root, err)
	}
	if !resortWithin(resolvedEditRoot, resolvedRoot, true) {
		return "", "", fmt.Errorf("%w: %s", ErrResortRootOutside, root)
	}
	return resolvedEditRoot, resolvedRoot, nil
}

func resolveDir(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", errors.New("not a directory")
	}
	return resolved, nil
}

// resortWithin reports whether p lies inside root (equal counts only when
// allowEqual). Both must already be clean, absolute paths.
func resortWithin(root, p string, allowEqual bool) bool {
	rel, err := filepath.Rel(root, p)
	if err != nil {
		return false
	}
	if rel == "." {
		return allowEqual
	}
	return filepath.IsLocal(rel)
}

// resortSkipName reports whether a walked name is never re-sorted: hidden
// files (which includes the agent's own ".<name>.branchdam-agent-tmp"
// temporaries) and OS metadata. Editing-app caches (.on1, *.lrdata,
// CaptureOne) are not skipped here; re-sorting an archive that already
// holds them is separate from the ingest skip (issue #545).
func resortSkipName(name string) bool {
	return strings.HasPrefix(name, ".") || strings.HasSuffix(name, agentTempSuffix) || strings.EqualFold(name, "Thumbs.db")
}

// PlanResort walks the root and returns what a re-sort would do. It never
// modifies a file. Any lookup failure ends it with an error: the plan is
// only worth acting on when every answer is known.
func PlanResort(ctx context.Context, opts ResortPlanOptions) (*ResortPlan, error) {
	if opts.Checker == nil {
		return nil, errors.New("resort: no server client")
	}
	editRoot, root, err := ResolveResortRoot(opts.LocalEditRoot, opts.Root)
	if err != nil {
		return nil, err
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = resortCheckTimeout
	}

	plan := &ResortPlan{Version: resortPlanVersion, CreatedAt: now().UTC(), LocalEditRoot: editRoot, Root: root, Items: []ResortItem{}}
	plannedTargets := map[string]string{}

	walkErr := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if cerr := ctx.Err(); cerr != nil {
			return cerr
		}
		if err != nil {
			if p == root {
				return err
			}
			slog.Warn("resort: skipping an unreadable entry", "path", p, "err", err)
			if d != nil && d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if p != root && resortSkipName(d.Name()) {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if d.IsDir() || !d.Type().IsRegular() {
			return nil // directories are walked; symlinks and specials are never followed.
		}
		info, ierr := d.Info()
		if ierr != nil {
			slog.Warn("resort: skipping a file that cannot be stat'ed", "path", p, "err", ierr)
			return nil
		}
		item, ierr := planResortFile(ctx, opts, editRoot, timeout, p, info, plannedTargets)
		if ierr != nil {
			return ierr
		}
		if item != nil {
			plan.Items = append(plan.Items, *item)
		}
		return nil
	})
	if walkErr != nil {
		return nil, walkErr
	}
	sort.SliceStable(plan.Items, func(i, j int) bool { return plan.Items[i].From < plan.Items[j].From })
	plan.Counts = countResort(plan.Items)
	return plan, nil
}

func countResort(items []ResortItem) map[string]int {
	counts := map[string]int{}
	for _, it := range items {
		counts[it.Status]++
	}
	return counts
}

// planResortFile decides one file. A nil item means the file is not part of
// the plan at all (a held upload). A non-nil error ends the whole plan.
func planResortFile(ctx context.Context, opts ResortPlanOptions, editRoot string, timeout time.Duration, p string, info fs.FileInfo, plannedTargets map[string]string) (*ResortItem, error) {
	if opts.Queue != nil {
		for _, q := range resortQueueForms(opts.LocalEditRoot, editRoot, p) {
			held, err := opts.Queue.HeldUpload(ctx, q)
			if err != nil {
				return nil, fmt.Errorf("resort: queue lookup for %s: %w", p, err)
			}
			if held {
				return nil, nil
			}
		}
	}
	hash, err := hashResortFile(ctx, p)
	if err != nil {
		return nil, fmt.Errorf("resort: hash %s: %w", p, err)
	}
	item := ResortItem{From: p, Size: info.Size(), MTime: info.ModTime().UTC(), Blake3: hash}

	cCtx, cancel := context.WithTimeout(ctx, timeout)
	res, err := opts.Checker.CheckContent(cCtx, branchdam.ContentCheckQuery{FullHash: hash})
	cancel()
	if err != nil {
		// Deliberately stricter than ingest's dedupState: a transport error,
		// 401/403, 404/501 and 429 all end the plan, and so does any other
		// failure -- the plan acts on what the server says, so an unknown
		// answer is never guessed.
		return nil, fmt.Errorf("resort: check-content for %s: %w", p, err)
	}

	switch {
	case res.Trashed, res.Found && strings.EqualFold(res.LifecycleState, "TRASHED"):
		item.Status, item.Reason = ResortTrashedOnServer, "the server has this content in its trash"
		return &item, nil
	case !res.Found:
		item.Status, item.Reason = ResortNotOnServer, "the server has no node with this content"
		return &item, nil
	case res.LifecycleState == "" || !isLiveLifecycleState(res.LifecycleState):
		item.Status = ResortNotOnServer
		item.Reason = fmt.Sprintf("the server's node is in state %q, not ACTIVE or HIDDEN", res.LifecycleState)
		return &item, nil
	}

	rel, err := safeRelativePath(res.RelativePath)
	if err != nil {
		item.Status, item.Reason = ResortUnsafePath, err.Error()
		return &item, nil
	}
	target := filepath.Join(editRoot, rel)
	item.To = target
	if reason := resortTargetParentsProblem(editRoot, target); reason != "" {
		item.Status, item.Reason = ResortUnsafePath, reason
		return &item, nil
	}
	if target == p {
		item.Status, item.Reason = ResortAlreadyInPlace, "already at the server's path"
		return &item, nil
	}

	tInfo, err := os.Lstat(target)
	switch {
	case err == nil:
		if os.SameFile(info, tInfo) {
			item.Status, item.Reason = ResortAlreadyInPlace, "already at the server's path"
			return &item, nil
		}
		if tInfo.Mode().IsRegular() && tInfo.Size() == info.Size() {
			if th, herr := hashResortFile(ctx, target); herr == nil && strings.EqualFold(th, hash) {
				item.Status, item.Reason = ResortDuplicate, "an identical file already sits at the server's path; neither is touched"
				return &item, nil
			} else if herr != nil && ctx.Err() != nil {
				return nil, ctx.Err()
			}
		}
		item.Status, item.Reason = ResortTargetExists, "a different file already sits at the server's path"
		return &item, nil
	case !errors.Is(err, fs.ErrNotExist):
		return nil, fmt.Errorf("resort: stat %s: %w", target, err)
	}

	if first, taken := plannedTargets[target]; taken {
		item.Status, item.Reason = ResortDuplicate, "the same content is already planned to move to "+target+" from "+first
		return &item, nil
	}
	plannedTargets[target] = p
	item.Status, item.Reason = ResortMove, "the server holds this file at "+filepath.ToSlash(rel)
	return &item, nil
}

// resortQueueForms returns the spellings under which queue.db may hold p:
// the resolved one the walk uses, and the configured-root one ingest
// recorded.
func resortQueueForms(configuredRoot, resolvedRoot, p string) []string {
	forms := []string{p}
	rel, err := filepath.Rel(resolvedRoot, p)
	if err != nil || !filepath.IsLocal(rel) || strings.TrimSpace(configuredRoot) == "" {
		return forms
	}
	if alt := filepath.Join(configuredRoot, rel); alt != p {
		forms = append(forms, alt)
	}
	return forms
}

func hashResortFile(ctx context.Context, p string) (string, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	return hashing.FullHash(&resortCtxReader{ctx: ctx, f: f})
}

type resortCtxReader struct {
	ctx context.Context
	f   *os.File
}

func (r *resortCtxReader) Read(b []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.f.Read(b)
}

// resortTargetParentsProblem walks the directories from editRoot down to
// target's parent without following links: any existing component that is
// not a plain directory (a symlink, a junction, a file) makes the target
// unsafe, since creating or renaming into it could land outside the root.
// Components that do not exist yet are fine (apply creates them).
func resortTargetParentsProblem(editRoot, target string) string {
	rel, err := filepath.Rel(editRoot, filepath.Dir(target))
	if err != nil || (rel != "." && !filepath.IsLocal(rel)) {
		return "the server's path leaves the local edit root"
	}
	if rel == "." {
		return ""
	}
	cur := editRoot
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		cur = filepath.Join(cur, part)
		info, err := os.Lstat(cur)
		if errors.Is(err, fs.ErrNotExist) {
			return ""
		}
		if err != nil {
			return fmt.Sprintf("cannot inspect %s: %v", cur, err)
		}
		if !info.IsDir() || info.Mode()&(fs.ModeSymlink|fs.ModeIrregular) != 0 {
			return fmt.Sprintf("%s is not a plain directory (a link or a file), so the target could leave the local edit root", cur)
		}
	}
	return ""
}

// WriteResortPlan writes plan as resort-plan-<timestamp>.json in dir
// (0700, created if missing) and returns its path. The write is atomic and
// never replaces an existing plan.
func WriteResortPlan(dir string, plan *ResortPlan) (string, error) {
	stamp := plan.CreatedAt.UTC().Format("20060102T150405Z")
	return writeResortJSON(dir, "resort-plan-"+stamp, plan)
}

// resortResultBase is where ApplyResortFile writes the result of planPath:
// resort-result-<timestamp>.json beside it.
func resortResultBase(planPath string) string {
	base := strings.TrimSuffix(filepath.Base(planPath), ".json")
	if rest, ok := strings.CutPrefix(base, "resort-plan-"); ok {
		return "resort-result-" + rest
	}
	return base + "-result"
}

func writeResortJSON(dir, base string, v any) (string, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("resort: create %s: %w", dir, err)
	}
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return "", err
	}
	data = append(data, '\n')
	tmp, err := os.CreateTemp(dir, "."+base+"-*.tmp")
	if err != nil {
		return "", fmt.Errorf("resort: write %s: %w", base, err)
	}
	tmpName := tmp.Name()
	cleanup := func() { _ = tmp.Close(); _ = os.Remove(tmpName) }
	if _, err := tmp.Write(data); err != nil {
		cleanup()
		return "", fmt.Errorf("resort: write %s: %w", base, err)
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return "", fmt.Errorf("resort: sync %s: %w", base, err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return "", fmt.Errorf("resort: close %s: %w", base, err)
	}
	for n := 1; n < 1000; n++ {
		name := base + ".json"
		if n > 1 {
			name = fmt.Sprintf("%s-%d.json", base, n)
		}
		final := filepath.Join(dir, name)
		// A hard link fails if final exists, so a plan is never replaced.
		if err := os.Link(tmpName, final); err == nil {
			_ = os.Remove(tmpName)
			return final, nil
		} else if errors.Is(err, fs.ErrExist) {
			continue
		} else if _, serr := os.Lstat(final); serr == nil {
			continue
		} else if rerr := renameNoClobber(tmpName, final); rerr == nil {
			return final, nil
		}
		break
	}
	_ = os.Remove(tmpName)
	return "", fmt.Errorf("resort: could not create %s in %s", base, dir)
}

// ReadResortPlan reads a plan file written by WriteResortPlan.
func ReadResortPlan(path string) (*ResortPlan, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("resort: read plan: %w", err)
	}
	var plan ResortPlan
	if err := json.Unmarshal(data, &plan); err != nil {
		return nil, fmt.Errorf("resort: parse plan %s: %w", path, err)
	}
	if plan.Version != resortPlanVersion {
		return nil, fmt.Errorf("resort: plan %s has version %d; this agent reads version %d", path, plan.Version, resortPlanVersion)
	}
	return &plan, nil
}

// ResortApplyOptions configures ApplyResort.
type ResortApplyOptions struct {
	// LocalEditRoot is the CURRENT Ingest.LocalEditRoot; a plan made for a
	// different root is refused.
	LocalEditRoot string
	Queue         ResortQueue
	Now           func() time.Time
}

// ApplyResortFile applies the plan at planPath and writes the result beside
// it (also after a cancelled or partly failed run). It returns the result
// path.
func ApplyResortFile(ctx context.Context, planPath string, opts ResortApplyOptions) (*ResortResult, string, error) {
	plan, err := ReadResortPlan(planPath)
	if err != nil {
		return nil, "", err
	}
	res, applyErr := ApplyResort(ctx, plan, opts)
	if res == nil {
		return nil, "", applyErr
	}
	res.PlanPath = planPath
	resultPath, werr := writeResortJSON(filepath.Dir(planPath), resortResultBase(planPath), res)
	if werr != nil {
		return res, "", errors.Join(applyErr, werr)
	}
	return res, resultPath, applyErr
}

// ApplyResort moves the plan's ResortMove items. Each source is re-checked
// against the plan first (size and mtime), the target directories are
// created without following links, and the move never overwrites. Files
// are never copied. Directories left empty inside the plan's root are
// removed at the end, never the local edit root itself. A cancelled ctx
// stops after the file in flight and returns the partial result with the
// context's error.
func ApplyResort(ctx context.Context, plan *ResortPlan, opts ResortApplyOptions) (*ResortResult, error) {
	editRoot, err := resolveDir(opts.LocalEditRoot)
	if err != nil {
		return nil, fmt.Errorf("resort: local edit root %q: %w", opts.LocalEditRoot, err)
	}
	if plan.LocalEditRoot != editRoot {
		return nil, fmt.Errorf("resort: the plan was made for local edit root %q, but it is now %q", plan.LocalEditRoot, editRoot)
	}
	root, err := resolveDir(plan.Root)
	if err != nil || root != plan.Root || !resortWithin(editRoot, root, true) {
		return nil, fmt.Errorf("resort: the plan's folder %q is not inside the local edit root", plan.Root)
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	res := &ResortResult{Version: resortPlanVersion, AppliedAt: now().UTC(), Items: []ResortItem{}}

	var movedDirs []string
	var runErr error
	for _, it := range plan.Items {
		if it.Status != ResortMove {
			continue
		}
		if err := ctx.Err(); err != nil {
			runErr = err
			break
		}
		out := it
		out.Status, out.Reason = applyResortItem(ctx, opts.LocalEditRoot, editRoot, root, opts.Queue, it)
		if out.Status == ResortMoved {
			movedDirs = append(movedDirs, filepath.Dir(it.From))
		}
		res.Items = append(res.Items, out)
	}
	removeEmptyResortDirs(editRoot, root, movedDirs)
	res.Counts = countResort(res.Items)
	return res, runErr
}

// applyResortItem moves one planned file and returns its outcome.
func applyResortItem(ctx context.Context, configuredRoot, editRoot, root string, q ResortQueue, it ResortItem) (status, reason string) {
	from, to := it.From, it.To
	if !filepath.IsAbs(from) || !filepath.IsAbs(to) || filepath.Clean(from) != from || filepath.Clean(to) != to {
		return ResortUnsafePath, "the plan holds a path that is not absolute and clean"
	}
	if !resortWithin(root, from, false) {
		return ResortUnsafePath, "the source is not inside the plan's folder"
	}
	toRel, err := filepath.Rel(editRoot, to)
	if err != nil || !filepath.IsLocal(toRel) {
		return ResortUnsafePath, "the target is not inside the local edit root"
	}
	if _, err := safeRelativePath(filepath.ToSlash(toRel)); err != nil {
		return ResortUnsafePath, err.Error()
	}
	// The source's directory must still resolve inside the root: a folder
	// swapped for a link since the plan must not redirect the move.
	if dir, err := filepath.EvalSymlinks(filepath.Dir(from)); err != nil || !resortWithin(root, dir, true) {
		return ResortUnsafePath, "the source's folder no longer resolves inside the plan's folder"
	}

	info, err := os.Lstat(from)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return ResortChanged, "the source no longer exists"
	case err != nil:
		return ResortFailed, "cannot stat the source: " + err.Error()
	case !info.Mode().IsRegular():
		return ResortChanged, "the source is no longer a regular file"
	case info.Size() != it.Size || !info.ModTime().Equal(it.MTime):
		return ResortChanged, "the file's size or modification time differs from the plan"
	}

	if q != nil {
		// An upload deferred after the plan was made is waiting on this file.
		for _, f := range resortQueueForms(configuredRoot, editRoot, from) {
			held, err := q.HeldUpload(ctx, f)
			if err != nil {
				return ResortFailed, "queue lookup failed: " + err.Error()
			}
			if held {
				return ResortChanged, "an upload of this file is now waiting in the queue"
			}
		}
	}
	if reason := resortTargetParentsProblem(editRoot, to); reason != "" {
		return ResortUnsafePath, reason
	}
	if _, err := os.Lstat(to); err == nil {
		return ResortTargetExists, "something already sits at the target"
	} else if !errors.Is(err, fs.ErrNotExist) {
		return ResortFailed, "cannot stat the target: " + err.Error()
	}
	if err := ensureResortDirs(editRoot, filepath.Dir(to)); err != nil {
		return ResortUnsafePath, err.Error()
	}

	// A queue row must never point at a path with no file: the deleted-copy
	// sweep reads that as the operator deleting the copy and reports it to
	// the server. So the file is linked to its new name first (both names
	// exist), the rows are then pointed at the new one, and only then is the
	// old name removed. On a filesystem without hard links the order falls
	// back to rows first (rolled back on failure), with the rows held out of
	// the sweep (Hold/Release) while they name a path with no file.
	if err := resortLinkRelocateUnlink(ctx, q, configuredRoot, editRoot, from, to); err != nil {
		switch {
		case errors.Is(err, fs.ErrExist):
			return ResortTargetExists, "something already sits at the target"
		case errors.Is(err, errResortCrossDevice):
			return ResortCrossDevice, "the target is on a different volume; nothing was copied"
		}
		return ResortFailed, err.Error()
	}
	return ResortMoved, "moved"
}

// relocateResortRows moves the queue rows of from to to, under both
// spellings of the edit root (the resolved one and the configured one ingest
// recorded).
func relocateResortRows(ctx context.Context, q ResortQueue, configuredRoot, editRoot, from, to string) error {
	fromForms := resortQueueForms(configuredRoot, editRoot, from)
	toForms := resortQueueForms(configuredRoot, editRoot, to)
	done := 0
	for i := 0; i < len(fromForms) && i < len(toForms); i++ {
		if err := q.Relocate(ctx, fromForms[i], toForms[i]); err != nil {
			// Undo the spellings already moved, so rows never disagree.
			for j := 0; j < done; j++ {
				_ = q.Relocate(context.WithoutCancel(ctx), toForms[j], fromForms[j])
			}
			return err
		}
		done++
	}
	return nil
}

// ensureResortDirs creates dir (inside editRoot) one component at a time,
// refusing any existing component that is not a plain directory. MkdirAll
// follows links, so it is not used.
func ensureResortDirs(editRoot, dir string) error {
	rel, err := filepath.Rel(editRoot, dir)
	if err != nil || (rel != "." && !filepath.IsLocal(rel)) {
		return errors.New("the target folder is not inside the local edit root")
	}
	if rel == "." {
		return nil
	}
	cur := editRoot
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		cur = filepath.Join(cur, part)
		info, err := os.Lstat(cur)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			if err := os.Mkdir(cur, 0o755); err != nil && !errors.Is(err, fs.ErrExist) {
				return fmt.Errorf("create %s: %w", cur, err)
			}
			if info, err = os.Lstat(cur); err != nil {
				return fmt.Errorf("create %s: %w", cur, err)
			}
		case err != nil:
			return fmt.Errorf("inspect %s: %w", cur, err)
		}
		if !info.IsDir() || info.Mode()&(fs.ModeSymlink|fs.ModeIrregular) != 0 {
			return fmt.Errorf("%s is not a plain directory", cur)
		}
	}
	return nil
}

// resortLink is os.Link, a variable so a test can stand in for a volume
// without hard links.
var resortLink = os.Link

// resortLinkRelocateUnlink moves src to dst without ever replacing dst and
// without copying, and keeps q's rows pointing at a name that exists. A hard
// link is exclusive in the kernel (it fails if dst exists). Where the
// filesystem has no hard links (exFAT, some network shares) it falls back to
// rows-first plus a stat-then-rename, which can only lose to another process
// creating dst in between. A target on another volume is errResortCrossDevice.
func resortLinkRelocateUnlink(ctx context.Context, q ResortQueue, configuredRoot, editRoot, src, dst string) error {
	// Rollbacks must complete even when ctx is already cancelled.
	undoCtx := context.WithoutCancel(ctx)
	relocate := func(c context.Context, from, to string) error {
		if q == nil {
			return nil
		}
		return relocateResortRows(c, q, configuredRoot, editRoot, from, to)
	}

	if _, err := os.Lstat(dst); err == nil {
		return fmt.Errorf("resort: %s: %w", dst, fs.ErrExist)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	err := resortLink(src, dst)
	switch {
	case err == nil:
		if rerr := relocate(ctx, src, dst); rerr != nil {
			_ = os.Remove(dst)
			return fmt.Errorf("queue update failed, file not moved: %w", rerr)
		}
		if rerr := os.Remove(src); rerr != nil {
			if uerr := relocate(undoCtx, dst, src); uerr != nil {
				slog.Warn("resort: could not restore the queue path after a failed move", "path", src, "err", uerr)
			}
			_ = os.Remove(dst)
			return fmt.Errorf("resort: remove %s after linking: %w", src, rerr)
		}
	case errors.Is(err, fs.ErrExist):
		return fmt.Errorf("resort: %s: %w", dst, fs.ErrExist)
	case isCrossDevice(err):
		return errResortCrossDevice
	default:
		slog.Debug("resort: hard link unavailable, renaming instead", "src", src, "err", err)
		release := func(path string) {
			if q == nil {
				return
			}
			for _, form := range resortQueueForms(configuredRoot, editRoot, path) {
				if herr := q.Release(undoCtx, form); herr != nil {
					slog.Warn("resort: queue release failed", "path", form, "err", herr)
				}
			}
		}
		if q != nil {
			// Hide the rows from the deleted-copy sweep while they name a
			// path with no file. If that fails, do not move the file.
			for _, form := range resortQueueForms(configuredRoot, editRoot, src) {
				if herr := q.Hold(ctx, form); herr != nil {
					release(src)
					return fmt.Errorf("queue hold failed, file not moved: %w", herr)
				}
			}
		}
		if rerr := relocate(ctx, src, dst); rerr != nil {
			release(src)
			return fmt.Errorf("queue update failed, file not moved: %w", rerr)
		}
		if rerr := renameNoClobber(src, dst); rerr != nil {
			if uerr := relocate(undoCtx, dst, src); uerr != nil {
				slog.Warn("resort: could not restore the queue path after a failed move", "path", src, "err", uerr)
			}
			release(src)
			release(dst)
			switch {
			case isCrossDevice(rerr):
				return errResortCrossDevice
			case errors.Is(rerr, errDestinationExists):
				return fmt.Errorf("resort: %s: %w", dst, fs.ErrExist)
			}
			return rerr
		}
		release(dst)
	}
	for _, dir := range []string{filepath.Dir(dst), filepath.Dir(src)} {
		if err := syncParentDirFn(dir); err != nil {
			slog.Warn("resort: dir fsync after move failed", "dir", dir, "err", err)
		}
	}
	return nil
}

// removeEmptyResortDirs removes the directories the moves emptied, from the
// deepest up, only inside root and never editRoot itself. os.Remove refuses
// a non-empty directory, so nothing with content is ever deleted.
func removeEmptyResortDirs(editRoot, root string, dirs []string) {
	sorted := append([]string(nil), dirs...)
	sort.Slice(sorted, func(i, j int) bool { return len(sorted[i]) > len(sorted[j]) })
	for _, d := range sorted {
		for d != editRoot && resortWithin(root, d, true) {
			info, err := os.Lstat(d)
			if err != nil || !info.IsDir() || info.Mode()&(fs.ModeSymlink|fs.ModeIrregular) != 0 {
				break
			}
			if err := os.Remove(d); err != nil {
				break
			}
			d = filepath.Dir(d)
		}
	}
}
