// Package release removes local edit copies the server already holds, to
// free space. It is not a delete: the server's archive and Immich are never
// told, and every queue.db row of a released file is marked as the agent's
// own removal BEFORE the file goes, so internal/localdelete never reports it.
//
// Plan shows what would go and what stays; Apply checks every file again,
// hash included, right before removing it.
package release

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
	"github.com/s3ntin3l8/branchdam-agent/internal/hashing"
	"github.com/s3ntin3l8/branchdam-agent/internal/ostrash"
	"github.com/s3ntin3l8/branchdam-agent/internal/queue"
)

// windowsTrashNote covers what CanTrash cannot see on a fixed drive.
const windowsTrashNote = "Windows deletes a file for good instead if the Recycle Bin is switched off for the drive or the file is too large for it."

// requestTimeout bounds each server request when Options.Timeout is 0.
const requestTimeout = 30 * time.Second

// Server is the slice of *branchdam.Client release asks.
type Server interface {
	CheckContent(ctx context.Context, q branchdam.ContentCheckQuery) (branchdam.ContentCheckResult, error)
	NodeStatus(ctx context.Context, req branchdam.NodeStatusRequest) (*branchdam.NodeStatusResponse, error)
}

// SidecarLedger is what the XMP sidecar sync knows (xmpsync.Ledger).
type SidecarLedger interface {
	Sent(rel string, size int64, mtime time.Time) (node string, ok bool)
	Keep(rel string) error
}

// Options is what Plan and Apply work with.
type Options struct {
	EditRoot    string // ingest.localEditRoot: nothing outside it is touched
	ArchiveRoot string // ingest.archiveRoot: nothing inside it is touched
	// Protected are folders never removed for being empty.
	Protected []string
	Server    Server
	Store     *queue.Store  // nil only when there is no queue.db
	Sidecars  SidecarLedger // may be nil
	// CanTrash and Trash default to internal/ostrash.
	CanTrash func(path string) bool
	Trash    func(path string) error
	Timeout  time.Duration

	// beforeDelete runs between the record and the removal (tests).
	beforeDelete func(path string)
	// afterCheck runs once a file has passed every check (tests).
	afterCheck func(path string)
}

// Item is one media file to release, or released.
type Item struct {
	Path string `json:"path"`
	Size int64  `json:"size"`
	// Sidecars go with the file; their bytes are SidecarBytes.
	Sidecars     []string `json:"sidecars,omitempty"`
	SidecarBytes int64    `json:"sidecarBytes,omitempty"`
	// Final is set when there is no system trash for the file: removing it
	// cannot be undone.
	Final bool `json:"final,omitempty"`
	// Warning says what of a released file stayed behind (a sidecar).
	Warning string `json:"warning,omitempty"`

	hash string
}

// Kept is a file that stays, and why.
type Kept struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

// Report is a plan, or what Apply did with one.
type Report struct {
	Items []Item `json:"items"`
	Kept  []Kept `json:"kept"`
	// Bytes is the size of Items with their sidecars.
	Bytes int64 `json:"bytes"`
	// FinalCount counts the Items whose removal cannot be undone.
	FinalCount int `json:"finalCount"`
	// TrashNote says when the system trash may not keep a file after all.
	TrashNote string `json:"trashNote,omitempty"`

	root string
}

func (r *Report) add(it Item) {
	r.Items = append(r.Items, it)
	r.Bytes += it.Size + it.SidecarBytes
	if it.Final {
		r.FinalCount++
	}
}

func (r *Report) keep(path, reason string) {
	r.Kept = append(r.Kept, Kept{Path: path, Reason: reason})
}

// run is one Plan or Apply.
type run struct {
	Options
	root    string // EditRoot resolved
	archive string // ArchiveRoot resolved, or ""
}

func newRun(opts Options) (*run, error) {
	if opts.EditRoot == "" {
		return nil, errors.New("release: ingest.localEditRoot is not set")
	}
	if opts.Server == nil {
		return nil, errors.New("release: no server client")
	}
	root, err := resolve(opts.EditRoot)
	if err != nil {
		return nil, fmt.Errorf("release: local edit root %q: %w", opts.EditRoot, err)
	}
	r := &run{Options: opts, root: root}
	if opts.ArchiveRoot != "" {
		// An unmounted archive has nothing inside the edit root to protect.
		if a, err := resolve(opts.ArchiveRoot); err == nil {
			r.archive = a
		}
	}
	if r.CanTrash == nil {
		r.CanTrash = ostrash.Available
	}
	if r.Trash == nil {
		r.Trash = ostrash.Move
	}
	if r.Timeout <= 0 {
		r.Timeout = requestTimeout
	}
	return r, nil
}

func resolve(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(abs)
}

// within reports whether p is root or lies under it.
func within(root, p string) bool {
	rel, err := filepath.Rel(root, p)
	return err == nil && (rel == "." || filepath.IsLocal(rel))
}

// Plan reports what releasing selection (files and folders under the edit
// root) would do. It changes nothing. A server error ends the plan.
func Plan(ctx context.Context, opts Options, selection []string) (*Report, error) {
	r, err := newRun(opts)
	if err != nil {
		return nil, err
	}
	rep := &Report{Items: []Item{}, Kept: []Kept{}, root: r.root}
	files, err := r.expand(ctx, selection, rep)
	if err != nil {
		return nil, err
	}
	var passed []checked
	for _, path := range files {
		c, reason, err := r.check(ctx, path)
		if err != nil {
			return nil, err
		}
		if reason != "" {
			rep.keep(path, reason)
			continue
		}
		passed = append(passed, c)
	}
	// A sidecar goes once, and only when every file it describes goes.
	going := map[string]bool{}
	for _, c := range passed {
		going[c.path] = true
	}
	taken := map[string]bool{}
	for _, c := range passed {
		it := Item{Path: c.path, Size: c.info.Size(), Final: !r.CanTrash(c.path), hash: c.hash}
		for _, s := range c.sidecars {
			if taken[s.path] || slices.ContainsFunc(s.owners, func(o string) bool { return !going[o] }) {
				continue
			}
			taken[s.path] = true
			it.Sidecars = append(it.Sidecars, s.path)
			it.SidecarBytes += s.info.Size()
		}
		rep.add(it)
	}
	if runtime.GOOS == "windows" && len(rep.Items) > rep.FinalCount {
		rep.TrashNote = windowsTrashNote
	}
	return rep, nil
}

// expand turns the selection into the media files it names. What can never
// be released goes straight to rep.Kept.
func (r *run) expand(ctx context.Context, selection []string, rep *Report) ([]string, error) {
	var files, sidecars []string
	seen := map[string]bool{}
	take := func(path string, d fs.FileMode) {
		if seen[path] {
			return
		}
		seen[path] = true
		switch {
		case d&fs.ModeSymlink != 0:
			rep.keep(path, "a symbolic link")
		case !d.IsRegular():
			rep.keep(path, "not a regular file")
		case isSidecar(path):
			sidecars = append(sidecars, path)
		default:
			files = append(files, path)
		}
	}
	for _, sel := range selection {
		abs, err := filepath.Abs(sel)
		if err != nil {
			return nil, fmt.Errorf("release: %s: %w", sel, err)
		}
		resolved, err := filepath.EvalSymlinks(abs)
		if err != nil {
			return nil, fmt.Errorf("release: %w", err)
		}
		// Only a path rebuilt from the edit root and a local remainder is
		// opened. The last element stays as it is, so a link is still seen.
		rel := "."
		if resolved != r.root {
			parent, err := filepath.EvalSymlinks(filepath.Dir(abs))
			if err != nil {
				return nil, fmt.Errorf("release: %w", err)
			}
			if rel, err = filepath.Rel(r.root, filepath.Join(parent, filepath.Base(abs))); err != nil {
				rep.keep(abs, "outside the edit folder")
				continue
			}
		}
		// Outside any branch, so every way to the Join below is checked.
		if !filepath.IsLocal(rel) {
			rep.keep(abs, "outside the edit folder")
			continue
		}
		at := filepath.Join(r.root, rel)
		info, err := os.Lstat(at)
		if err != nil {
			return nil, fmt.Errorf("release: %w", err)
		}
		// The edit root itself may be a link; anything else selected may not.
		if info.Mode()&fs.ModeSymlink != 0 {
			reason := "a symbolic link"
			if !within(r.root, resolved) {
				reason = "a symbolic link that points outside the edit folder"
			}
			rep.keep(abs, reason)
			continue
		}
		if !info.IsDir() {
			take(at, info.Mode())
			continue
		}
		err = filepath.WalkDir(at, func(p string, d fs.DirEntry, err error) error {
			if cerr := ctx.Err(); cerr != nil {
				return cerr
			}
			if err != nil {
				rep.keep(p, "cannot be read: "+err.Error())
				if d != nil && d.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
			if p != at && strings.HasPrefix(d.Name(), ".") {
				if d.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
			if !d.IsDir() {
				take(p, d.Type())
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	// Sidecars go with their file; only those without one are listed.
	for _, s := range sidecars {
		names, err := listNames(filepath.Dir(s))
		own := owners(filepath.Base(s), names)
		switch {
		case err != nil || len(own) == 0:
			rep.keep(s, "a sidecar without its file")
		case !slices.ContainsFunc(own, func(o string) bool { return seen[filepath.Join(filepath.Dir(s), o)] }):
			rep.keep(s, "a sidecar goes only with its file, which is not selected")
		}
	}
	return files, nil
}

// isSidecar reports the files that only describe another one.
func isSidecar(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".xmp", ".srt", ".aae":
		return true
	}
	return false
}

// listNames lists the visible entries of dir that are not folders.
func listNames(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		if !e.IsDir() && !strings.HasPrefix(e.Name(), ".") {
			out = append(out, e.Name())
		}
	}
	return out, nil
}

// owners returns the files in names a sidecar describes: "IMG.ARW.xmp" the
// file it names, "IMG.xmp" every file with that stem.
func owners(sidecar string, names []string) []string {
	base := strings.TrimSuffix(sidecar, filepath.Ext(sidecar))
	var exact, stem []string
	for _, n := range names {
		if isSidecar(n) {
			continue
		}
		if strings.EqualFold(n, base) {
			exact = append(exact, n)
		}
		if strings.EqualFold(strings.TrimSuffix(n, filepath.Ext(n)), base) {
			stem = append(stem, n)
		}
	}
	if len(exact) > 0 {
		return exact
	}
	return stem
}

// checked is a file that passed every condition, as it was then.
type checked struct {
	path     string
	info     fs.FileInfo
	hash     string
	rows     []queue.Record
	sidecars []checkedSidecar
}

type checkedSidecar struct {
	path   string
	info   fs.FileInfo
	rows   []queue.Record
	owners []string // full paths of every file it describes
}

// inspect stats path and reports why it can never be released.
func (r *run) inspect(path string) (fs.FileInfo, string) {
	info, err := os.Lstat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, "no longer there"
	case err != nil:
		return nil, "cannot be read: " + err.Error()
	case info.Mode()&fs.ModeSymlink != 0:
		return nil, "a symbolic link"
	case !info.Mode().IsRegular():
		return nil, "not a regular file"
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil || !within(r.root, resolved) || resolved == r.root {
		return nil, "outside the edit folder"
	}
	if r.archive != "" && within(r.archive, resolved) {
		return nil, "in the archive folder"
	}
	return info, ""
}

// same reports whether path is still the file then describes, unchanged.
func (r *run) same(path string, then fs.FileInfo) bool {
	now, reason := r.inspect(path)
	return reason == "" && os.SameFile(then, now) && now.Size() == then.Size() && now.ModTime().Equal(then.ModTime())
}

type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

func hashFile(ctx context.Context, path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	return hashing.FullHash(ctxReader{ctx, f})
}

// rowsFor returns the queue rows that stand for the file at path: those
// naming it, and those with its content whose own file is gone. It also
// says why a row holds the file back.
func (r *run) rowsFor(ctx context.Context, path string, info fs.FileInfo, hash string) ([]queue.Record, string, error) {
	if r.Store == nil {
		return nil, "", nil
	}
	all, err := r.Store.RowsForRelease(ctx, filepath.Base(path), hash)
	if err != nil {
		return nil, "", fmt.Errorf("release: queue lookup for %s: %w", path, err)
	}
	var rows []queue.Record
	for _, row := range all {
		at, err := os.Stat(row.LocalPath)
		sameFile := err == nil && os.SameFile(at, info)
		goneCopy := errors.Is(err, fs.ErrNotExist) && strings.EqualFold(row.FullHash, hash)
		if !sameFile && !goneCopy {
			continue
		}
		switch {
		case row.Failed():
			return nil, "a queued step for it failed (see the failed list)", nil
		case !row.Done() || row.NodeCreatedStatus == queue.StatusPending && row.Kind == queue.KindMedia:
			return nil, "an upload is still pending", nil
		}
		rows = append(rows, row)
	}
	return rows, "", nil
}

func live(state string) bool { return state == "ACTIVE" || state == "HIDDEN" }

// statuses asks node-status about uuids.
func (r *run) statuses(ctx context.Context, uuids []string) ([]branchdam.NodeStatusEntry, error) {
	if len(uuids) == 0 {
		return nil, nil
	}
	cctx, cancel := context.WithTimeout(ctx, r.Timeout)
	defer cancel()
	resp, err := r.Server.NodeStatus(cctx, branchdam.NodeStatusRequest{NodeUUIDs: uuids})
	if err != nil {
		return nil, fmt.Errorf("release: node-status: %w", err)
	}
	return resp.Statuses, nil
}

func (r *run) checkContent(ctx context.Context, hash string) (branchdam.ContentCheckResult, error) {
	cctx, cancel := context.WithTimeout(ctx, r.Timeout)
	defer cancel()
	res, err := r.Server.CheckContent(cctx, branchdam.ContentCheckQuery{FullHash: hash})
	if err != nil {
		return res, fmt.Errorf("release: check-content: %w", err)
	}
	return res, nil
}

// held reports why the server does not prove it holds hash: it needs a live
// archive master, verified, with that hash. The queue rows name the first
// nodes to ask about; check-content finds the others.
func (r *run) held(ctx context.Context, rows []queue.Record, hash string) (string, error) {
	var uuids []string
	for _, row := range rows {
		uuids = append(uuids, row.ReportNodeUUID())
	}
	reason := "the server has no file with this content"
	judge := func(uuids []string) (bool, error) {
		statuses, err := r.statuses(ctx, uuids)
		if err != nil {
			return false, err
		}
		for _, s := range statuses {
			switch {
			case !s.Found:
			case !s.Verified || s.Tier != "TIER3_MASTER_ARCHIVE" || !live(s.LifecycleState):
				reason = "the server does not report it as a verified archive master"
			case !strings.EqualFold(s.FullHash, hash) && !strings.EqualFold(s.IngestFullHash, hash):
				reason = "the file differs from the server's copy"
			default:
				return true, nil
			}
		}
		return false, nil
	}
	if ok, err := judge(uuids); ok || err != nil {
		return "", err
	}
	res, err := r.checkContent(ctx, hash)
	if err != nil {
		return "", err
	}
	if res.Found && res.NodeUUID != "" {
		if ok, err := judge([]string{res.NodeUUID}); ok || err != nil {
			return "", err
		}
	}
	return reason, nil
}

// sidecarSent reports whether what the sidecar says is already elsewhere:
// the XMP sync sent it, or its exact bytes are on the server or in the
// archive folder.
func (r *run) sidecarSent(ctx context.Context, s checkedSidecar, hash string) (bool, error) {
	rel, err := filepath.Rel(r.root, s.path)
	if err != nil {
		return false, err
	}
	for _, row := range s.rows {
		if strings.EqualFold(row.FullHash, hash) {
			return true, nil
		}
	}
	if r.archive != "" {
		if h, err := hashFile(ctx, filepath.Join(r.archive, rel)); err == nil && h == hash {
			return true, nil
		}
	}
	if r.Sidecars != nil && strings.EqualFold(filepath.Ext(s.path), ".xmp") {
		if node, ok := r.Sidecars.Sent(filepath.ToSlash(rel), s.info.Size(), s.info.ModTime()); ok {
			statuses, err := r.statuses(ctx, []string{node})
			if err != nil {
				return false, err
			}
			if len(statuses) == 1 && statuses[0].Found && live(statuses[0].LifecycleState) {
				return true, nil
			}
		}
	}
	res, err := r.checkContent(ctx, hash)
	if err != nil {
		return false, err
	}
	return res.Found && !res.Trashed && live(res.LifecycleState), nil
}

// check applies every condition to the media file at path. reason is why it
// is kept; err ends the run (the server or the queue cannot be asked).
func (r *run) check(ctx context.Context, path string) (c checked, reason string, err error) {
	info, reason := r.inspect(path)
	if reason != "" {
		return c, reason, nil
	}
	hash, herr := hashFile(ctx, path)
	if herr != nil {
		if ctx.Err() != nil {
			return c, "", ctx.Err()
		}
		return c, "cannot be read: " + herr.Error(), nil
	}
	rows, reason, err := r.rowsFor(ctx, path, info, hash)
	if err != nil || reason != "" {
		return c, reason, err
	}
	if reason, err = r.held(ctx, rows, hash); err != nil || reason != "" {
		return c, reason, err
	}
	if !r.same(path, info) {
		return c, "changed while it was being checked", nil
	}
	c = checked{path: path, info: info, hash: hash, rows: rows}

	dir := filepath.Dir(path)
	names, lerr := listNames(dir)
	if lerr != nil {
		return c, "its folder cannot be read: " + lerr.Error(), nil
	}
	for _, name := range names {
		if !isSidecar(name) {
			continue
		}
		own := owners(name, names)
		if !slices.Contains(own, filepath.Base(path)) {
			continue
		}
		s := checkedSidecar{path: filepath.Join(dir, name)}
		for _, o := range own {
			s.owners = append(s.owners, filepath.Join(dir, o))
		}
		sinfo, why := r.inspect(s.path)
		if why != "" {
			return c, fmt.Sprintf("its sidecar %s is %s", name, why), nil
		}
		s.info = sinfo
		shash, herr := hashFile(ctx, s.path)
		if herr != nil {
			return c, fmt.Sprintf("its sidecar %s cannot be read", name), nil
		}
		if s.rows, why, err = r.rowsFor(ctx, s.path, sinfo, shash); err != nil {
			return c, "", err
		} else if why != "" {
			return c, fmt.Sprintf("its sidecar %s: %s", name, why), nil
		}
		sent, err := r.sidecarSent(ctx, s, shash)
		if err != nil {
			return c, "", err
		}
		if !sent || !r.same(s.path, sinfo) {
			return c, fmt.Sprintf("its sidecar %s has changes that were not sent yet", name), nil
		}
		c.sidecars = append(c.sidecars, s)
	}
	return c, "", nil
}

// Apply releases the files of plan, checking each again (hash included)
// right before it goes. A file that no longer passes is kept. The report is
// returned with an error too: it holds what was released before the run
// stopped.
func Apply(ctx context.Context, opts Options, plan *Report) (*Report, error) {
	r, err := newRun(opts)
	if err != nil {
		return nil, err
	}
	if plan.root != r.root {
		return nil, errors.New("release: the edit folder changed since the plan; plan again")
	}
	rep := &Report{Items: []Item{}, Kept: []Kept{}, root: r.root}
	var dirs []string
	var runErr error
	for _, it := range plan.Items {
		if runErr = ctx.Err(); runErr != nil {
			break
		}
		done, reason, err := r.releaseOne(ctx, it)
		if reason != "" && done.Path == "" {
			rep.keep(it.Path, reason)
		}
		if done.Path != "" {
			rep.add(done)
			dirs = append(dirs, filepath.Dir(done.Path))
		}
		if err != nil {
			runErr = err
			break
		}
	}
	r.removeEmptyDirs(dirs)
	return rep, runErr
}

// releaseOne removes one planned file and the sidecars no other file needs.
// done is zero when the file stayed, and reason says why.
func (r *run) releaseOne(ctx context.Context, it Item) (done Item, reason string, err error) {
	c, reason, err := r.check(ctx, it.Path)
	if err != nil || reason != "" {
		return done, reason, err
	}
	if c.hash != it.hash {
		return done, "changed since the plan", nil
	}
	trash := r.CanTrash(c.path)
	if !trash && !it.Final {
		return done, "the system trash is no longer available for it; plan again", nil
	}
	if r.afterCheck != nil {
		r.afterCheck(c.path)
	}
	// Past this point a removal is finished rather than cancelled halfway.
	ctx = context.WithoutCancel(ctx)

	// An upload may have been queued while the file was hashed.
	rows, reason, err := r.rowsFor(ctx, c.path, c.info, c.hash)
	if err != nil || reason != "" {
		return done, reason, err
	}
	// The sidecars no other file still needs go with this one.
	var sidecars []checkedSidecar
	for _, s := range c.sidecars {
		if !slices.ContainsFunc(s.owners, func(o string) bool {
			if o == c.path {
				return false
			}
			_, err := os.Lstat(o)
			return !errors.Is(err, fs.ErrNotExist)
		}) {
			sidecars = append(sidecars, s)
		}
	}
	// Record first: killed after this, nothing here is ever reported. A
	// sidecar has queue rows of its own (an .aae even a node), so they are
	// claimed too.
	var claimed claims
	moving, err := r.claim(ctx, &claimed, rows)
	sidecarClaims := make([]claims, len(sidecars))
	for i, s := range sidecars {
		if err != nil || moving {
			break
		}
		hash, herr := hashFile(ctx, s.path)
		if herr != nil {
			r.undo(ctx, claimed, sidecarClaims...)
			return done, fmt.Sprintf("its sidecar %s cannot be read", filepath.Base(s.path)), nil
		}
		srows, why, rerr := r.rowsFor(ctx, s.path, s.info, hash)
		if rerr != nil {
			err = rerr
			break
		}
		if why != "" {
			r.undo(ctx, claimed, sidecarClaims...)
			return done, fmt.Sprintf("its sidecar %s: %s", filepath.Base(s.path), why), nil
		}
		moving, err = r.claim(ctx, &sidecarClaims[i], srows)
	}
	if err != nil || moving {
		r.undo(ctx, claimed, sidecarClaims...)
		if err != nil {
			return done, "", fmt.Errorf("release: record %s: %w", c.path, err)
		}
		return done, "it is being moved", nil
	}
	if r.beforeDelete != nil {
		r.beforeDelete(c.path)
	}
	// The last look, right before the removal.
	if !r.same(c.path, c.info) || slices.ContainsFunc(c.sidecars, func(s checkedSidecar) bool { return !r.same(s.path, s.info) }) {
		r.undo(ctx, claimed, sidecarClaims...)
		return done, "changed since it was checked", nil
	}
	if err := r.remove(c.path, trash); err != nil {
		r.undo(ctx, claimed, sidecarClaims...)
		return done, "could not be removed: " + err.Error(), nil
	}
	done = Item{Path: c.path, Size: c.info.Size(), Final: !trash, hash: c.hash}

	for i, s := range sidecars {
		if err := r.removeSidecar(s); err != nil {
			r.undo(ctx, sidecarClaims[i])
			done.Warning = fmt.Sprintf("its sidecar %s stays: %v", filepath.Base(s.path), err)
			continue
		}
		done.Sidecars = append(done.Sidecars, s.path)
		done.SidecarBytes += s.info.Size()
	}
	return done, "", nil
}

// claims are the queue rows this release marked as the agent's own removal.
type claims []string

// claim marks rows before their file goes. moving is true when one of them
// is being moved, and the file must stay.
func (r *run) claim(ctx context.Context, c *claims, rows []queue.Record) (moving bool, err error) {
	for _, row := range rows {
		ok, moving, err := r.Store.ClaimLocalCopyRemoval(ctx, row.NodeUUID)
		if err != nil || moving {
			return moving, err
		}
		if ok {
			*c = append(*c, row.NodeUUID)
		}
	}
	return false, nil
}

// undo takes back the marks of files that stay.
func (r *run) undo(ctx context.Context, first claims, more ...claims) {
	for _, c := range append([]claims{first}, more...) {
		for _, uuid := range c {
			_ = r.Store.ClearLocalCopyAgentRemoved(ctx, uuid)
		}
	}
}

func (r *run) removeSidecar(s checkedSidecar) error {
	rel, err := filepath.Rel(r.root, s.path)
	if err != nil {
		return err
	}
	if r.Sidecars != nil && strings.EqualFold(filepath.Ext(s.path), ".xmp") {
		// Before the removal, so the next sync keeps sending its values.
		if err := r.Sidecars.Keep(filepath.ToSlash(rel)); err != nil {
			return fmt.Errorf("record it: %w", err)
		}
	}
	if !r.same(s.path, s.info) {
		return errors.New("it changed")
	}
	return r.remove(s.path, r.CanTrash(s.path))
}

// remove trashes path, or deletes it when there is no trash. A trash that
// fails is never turned into a delete: the operator confirmed an undoable one.
func (r *run) remove(path string, trash bool) error {
	if trash {
		return r.Trash(path)
	}
	return os.Remove(path)
}

// removeEmptyDirs removes the folders the release left empty, up to but
// never including the edit root or a protected folder.
func (r *run) removeEmptyDirs(dirs []string) {
	var protected []fs.FileInfo
	for _, p := range append([]string{r.root}, r.Protected...) {
		if info, err := os.Stat(p); p != "" && err == nil {
			protected = append(protected, info)
		}
	}
	for _, dir := range dirs {
		for dir != r.root && within(r.root, dir) {
			info, err := os.Lstat(dir)
			if err != nil || !info.IsDir() ||
				slices.ContainsFunc(protected, func(p fs.FileInfo) bool { return os.SameFile(p, info) }) ||
				os.Remove(dir) != nil { // fails unless empty
				break
			}
			dir = filepath.Dir(dir)
		}
	}
}
