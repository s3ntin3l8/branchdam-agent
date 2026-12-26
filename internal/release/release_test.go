package release

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
	"github.com/s3ntin3l8/branchdam-agent/internal/hashing"
	"github.com/s3ntin3l8/branchdam-agent/internal/localdelete"
	"github.com/s3ntin3l8/branchdam-agent/internal/queue"
)

type fakeServer struct {
	nodes map[string]branchdam.NodeStatusEntry
	err   error
}

func (f *fakeServer) CheckContent(_ context.Context, q branchdam.ContentCheckQuery) (branchdam.ContentCheckResult, error) {
	for uuid, n := range f.nodes {
		if n.FullHash == q.FullHash {
			return branchdam.ContentCheckResult{Found: true, NodeUUID: uuid, LifecycleState: n.LifecycleState}, f.err
		}
	}
	return branchdam.ContentCheckResult{}, f.err
}

func (f *fakeServer) NodeStatus(_ context.Context, req branchdam.NodeStatusRequest) (*branchdam.NodeStatusResponse, error) {
	out := &branchdam.NodeStatusResponse{}
	for _, uuid := range req.NodeUUIDs {
		n := f.nodes[uuid]
		n.NodeUUID = uuid
		out.Statuses = append(out.Statuses, n)
	}
	return out, f.err
}

type poster struct{ posted []string }

func (p *poster) PostNodeDeleted(_ context.Context, _ string, n branchdam.NodeDeletedPayload) (*branchdam.EventResponse, error) {
	p.posted = append(p.posted, n.NodeUUID)
	return &branchdam.EventResponse{}, nil
}

type fixture struct {
	t      *testing.T
	root   string
	trash  string
	store  *queue.Store
	server *fakeServer
	opts   Options
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	// Plan reports resolved paths; a temp dir may be a link (macOS) or a
	// short name (Windows).
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{t: t, root: filepath.Join(dir, "edit"), trash: filepath.Join(dir, "trash"),
		server: &fakeServer{nodes: map[string]branchdam.NodeStatusEntry{}}}
	for _, d := range []string{f.root, f.trash} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	store, err := queue.Open(filepath.Join(dir, "queue.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	f.store = store
	f.opts = Options{EditRoot: f.root, Server: f.server, Store: store,
		CanTrash: func(string) bool { return true },
		Trash:    func(p string) error { return os.Rename(p, filepath.Join(f.trash, filepath.Base(p))) },
	}
	return f
}

func (f *fixture) write(rel, content string) string {
	f.t.Helper()
	p := filepath.Join(f.root, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		f.t.Fatal(err)
	}
	return p
}

func hashOf(t *testing.T, content string) string {
	t.Helper()
	h, err := hashing.FullHash(strings.NewReader(content))
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// ingested writes a file with a registered queue row and a verified node.
func (f *fixture) ingested(rel, content string) string {
	f.t.Helper()
	p := f.write(rel, content)
	uuid := "node-" + rel
	f.row(queue.NewRecord{NodeUUID: uuid, Kind: queue.KindMedia, Origin: queue.OriginOnline,
		SourcePath: "/card/" + rel, LocalPath: p, ArchivePath: "/a/" + rel, FileName: filepath.Base(p),
		SizeBytes: int64(len(content)), FullHash: hashOf(f.t, content)})
	if err := f.store.MarkNodeCreatedSubmitted(context.Background(), uuid, "e", time.Now()); err != nil {
		f.t.Fatal(err)
	}
	f.server.nodes[uuid] = verified(hashOf(f.t, content))
	return p
}

func (f *fixture) row(rec queue.NewRecord) {
	f.t.Helper()
	if err := f.store.InsertPending(context.Background(), rec); err != nil {
		f.t.Fatal(err)
	}
}

func verified(hash string) branchdam.NodeStatusEntry {
	return branchdam.NodeStatusEntry{Found: true, Verified: true, Tier: "TIER3_MASTER_ARCHIVE", LifecycleState: "ACTIVE", FullHash: hash}
}

func (f *fixture) release(selection ...string) (plan, done *Report) {
	f.t.Helper()
	if len(selection) == 0 {
		selection = []string{f.root}
	}
	plan, err := Plan(context.Background(), f.opts, selection)
	if err != nil {
		f.t.Fatal(err)
	}
	done, err = Apply(context.Background(), f.opts, plan)
	if err != nil {
		f.t.Fatal(err)
	}
	return plan, done
}

// sweep runs a local-delete sweep and returns what it told the server.
func (f *fixture) sweep() []string {
	f.t.Helper()
	p := &poster{}
	res, err := localdelete.Sweep(context.Background(), p, f.store, "agent", f.root, branchdam.DeleteDefaultTrash)
	if err != nil {
		f.t.Fatal(err)
	}
	if len(res.Awaiting) > 0 {
		f.t.Errorf("sweep holds deletions: %+v", res.Awaiting)
	}
	return p.posted
}

func exists(p string) bool { _, err := os.Lstat(p); return err == nil }

func (f *fixture) wantKept(rep *Report, path, reason string) {
	f.t.Helper()
	if !exists(path) {
		f.t.Errorf("%s was removed", path)
	}
	for _, k := range rep.Kept {
		if filepath.Base(k.Path) == filepath.Base(path) && strings.Contains(k.Reason, reason) {
			return
		}
	}
	f.t.Errorf("%s: kept = %+v, want reason %q", path, rep.Kept, reason)
}

func TestReleaseRemovesVerifiedFilesAndEmptyFolders(t *testing.T) {
	f := newFixture(t)
	a := f.ingested("2025/trip/A.jpg", "aaaa")
	b := f.ingested("2025/B.jpg", "bb")
	plan, done := f.release(filepath.Join(f.root, "2025"))
	if len(plan.Items) != 2 || plan.Bytes != 6 || len(done.Items) != 2 || done.Bytes != 6 {
		t.Fatalf("plan %+v done %+v", plan, done)
	}
	if exists(a) || exists(b) || exists(filepath.Join(f.root, "2025")) || !exists(f.root) {
		t.Error("files and empty folders should be gone, the edit root kept")
	}
	if !exists(filepath.Join(f.trash, "A.jpg")) {
		t.Error("not in the trash")
	}
	if got := f.sweep(); len(got) != 0 {
		t.Errorf("sweep reported %v", got)
	}
}

func TestPlanChangesNothing(t *testing.T) {
	f := newFixture(t)
	a := f.ingested("A.jpg", "aaaa")
	f.ingested("keep.jpg", "k")
	if _, err := Plan(context.Background(), f.opts, []string{a}); err != nil {
		t.Fatal(err)
	}
	if !exists(a) {
		t.Fatal("plan removed the file")
	}
	_ = os.Remove(a)
	if got := f.sweep(); len(got) != 1 {
		t.Errorf("a plan must not mark rows; sweep reported %v", got)
	}
}

// Killed between the record and the delete: the file is still there, and even
// if the removal had happened, nothing is reported.
func TestKilledBetweenRecordAndDelete(t *testing.T) {
	f := newFixture(t)
	a := f.ingested("A.jpg", "aaaa")
	f.ingested("keep.jpg", "k")
	f.opts.beforeDelete = func(string) { panic("killed") }
	plan, err := Plan(context.Background(), f.opts, []string{a})
	if err != nil {
		t.Fatal(err)
	}
	func() {
		defer func() { _ = recover() }()
		_, _ = Apply(context.Background(), f.opts, plan)
		t.Error("not killed")
	}()
	if !exists(a) {
		t.Fatal("file gone before the kill")
	}
	if got := f.sweep(); len(got) != 0 {
		t.Errorf("sweep reported %v", got)
	}
	if err := os.Remove(a); err != nil {
		t.Fatal(err)
	}
	if got := f.sweep(); len(got) != 0 {
		t.Errorf("sweep reported %v", got)
	}
}

func TestKeptUnlessTheServerVerifiesTheSameBytes(t *testing.T) {
	cases := map[string]struct {
		change func(*branchdam.NodeStatusEntry)
		reason string
	}{
		"not verified":  {func(n *branchdam.NodeStatusEntry) { n.Verified = false }, "verified archive master"},
		"staging":       {func(n *branchdam.NodeStatusEntry) { n.Tier = "TIER0_STAGING" }, "verified archive master"},
		"trashed":       {func(n *branchdam.NodeStatusEntry) { n.LifecycleState = "TRASHED" }, "verified archive master"},
		"other hash":    {func(n *branchdam.NodeStatusEntry) { n.FullHash = strings.Repeat("0", 64) }, "differs"},
		"no hash":       {func(n *branchdam.NodeStatusEntry) { n.FullHash = "" }, "differs"},
		"not on server": {func(n *branchdam.NodeStatusEntry) { *n = branchdam.NodeStatusEntry{} }, "no file with this content"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			a := f.ingested("A.jpg", "aaaa")
			n := f.server.nodes["node-A.jpg"]
			c.change(&n)
			f.server.nodes["node-A.jpg"] = n
			plan, _ := f.release()
			f.wantKept(plan, a, c.reason)
		})
	}
}

// The hash is computed now, not taken from queue.db.
func TestKeptWhenEditedSinceIngest(t *testing.T) {
	f := newFixture(t)
	a := f.ingested("A.jpg", "aaaa")
	f.write("A.jpg", "bbbb")
	plan, _ := f.release()
	f.wantKept(plan, a, "differs")
}

func TestKeptWhenChangedAfterTheCheck(t *testing.T) {
	for name, hook := range map[string]func(*Options, func(string)){
		"after the check":  func(o *Options, h func(string)) { o.afterCheck = h },
		"after the record": func(o *Options, h func(string)) { o.beforeDelete = h },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			a := f.ingested("A.jpg", "aaaa")
			f.ingested("keep.jpg", "k")
			plan, err := Plan(context.Background(), f.opts, []string{a})
			if err != nil {
				t.Fatal(err)
			}
			hook(&f.opts, func(p string) {
				if err := os.Chtimes(p, time.Now(), time.Now().Add(time.Hour)); err != nil {
					t.Fatal(err)
				}
			})
			done, err := Apply(context.Background(), f.opts, plan)
			if err != nil {
				t.Fatal(err)
			}
			f.wantKept(done, a, "changed since it was checked")
			// The record was undone: a later deletion is the user's again.
			_ = os.Remove(a)
			if got := f.sweep(); len(got) != 1 {
				t.Errorf("sweep reported %v", got)
			}
		})
	}
}

// Size and mtime are each compared: here only the size differs.
func TestKeptWhenOnlyTheSizeChanged(t *testing.T) {
	f := newFixture(t)
	a := f.ingested("A.jpg", "aaaa")
	f.opts.beforeDelete = func(p string) {
		info, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Truncate(p, 2); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, info.ModTime(), info.ModTime()); err != nil {
			t.Fatal(err)
		}
	}
	_, done := f.release()
	f.wantKept(done, a, "changed since it was checked")
}

// A sidecar that cannot be removed is a warning on the released file, which is
// not also listed as kept.
func TestSidecarThatStaysIsAWarning(t *testing.T) {
	f := newFixture(t)
	a := f.ingested("A.jpg", "aaaa")
	xmp := f.write("A.xmp", "e")
	f.server.nodes["x"] = verified(hashOf(t, "e"))
	trash := f.opts.Trash
	f.opts.Trash = func(p string) error {
		if p == xmp {
			return os.ErrPermission
		}
		return trash(p)
	}
	_, done := f.release()
	if exists(a) || !exists(xmp) || len(done.Kept) != 0 || len(done.Items) != 1 ||
		!strings.Contains(done.Items[0].Warning, "A.xmp stays") {
		t.Errorf("done %+v", done)
	}
}

func TestKeptWhenChangedSinceThePlan(t *testing.T) {
	f := newFixture(t)
	a := f.ingested("A.jpg", "aaaa")
	plan, err := Plan(context.Background(), f.opts, []string{a})
	if err != nil {
		t.Fatal(err)
	}
	f.write("A.jpg", "cccc")
	f.server.nodes["other"] = verified(hashOf(t, "cccc"))
	done, err := Apply(context.Background(), f.opts, plan)
	if err != nil {
		t.Fatal(err)
	}
	f.wantKept(done, a, "changed since the plan")
}

func TestKeptWhileAnUploadIsPending(t *testing.T) {
	f := newFixture(t)
	a := f.ingested("A.jpg", "aaaa")
	f.row(queue.NewRecord{NodeUUID: "again", Kind: queue.KindMedia, Origin: queue.OriginUpload, SourcePath: "/c/A.jpg",
		LocalPath: a, FileName: "A.jpg", FullHash: hashOf(t, "aaaa")})
	plan, _ := f.release()
	f.wantKept(plan, a, "pending")

	// Queued after the plan.
	b := f.ingested("B.jpg", "bbbb")
	plan, err := Plan(context.Background(), f.opts, []string{b})
	if err != nil {
		t.Fatal(err)
	}
	f.opts.afterCheck = func(string) {
		f.row(queue.NewRecord{NodeUUID: "late", Kind: queue.KindMedia, Origin: queue.OriginUpload, SourcePath: "/c/B.jpg",
			LocalPath: b, FileName: "B.jpg"})
	}
	done, err := Apply(context.Background(), f.opts, plan)
	if err != nil {
		t.Fatal(err)
	}
	f.wantKept(done, b, "pending")
}

func TestSidecars(t *testing.T) {
	f := newFixture(t)
	a := f.ingested("A.jpg", "aaaa")
	xmp := f.write("A.xmp", "edited")
	plan, _ := f.release()
	f.wantKept(plan, a, "not sent")

	// The same bytes in the archive folder: nothing is left to send.
	f.opts.ArchiveRoot = t.TempDir()
	if err := os.WriteFile(filepath.Join(f.opts.ArchiveRoot, "A.xmp"), []byte("edited"), 0o644); err != nil {
		t.Fatal(err)
	}
	plan, done := f.release()
	if exists(a) || exists(xmp) || plan.Bytes != 10 || len(done.Items) != 1 || !slices.Equal(done.Items[0].Sidecars, []string{xmp}) {
		t.Fatalf("plan %+v done %+v", plan, done)
	}
}

func TestSharedSidecarStaysWithTheFileThatStays(t *testing.T) {
	f := newFixture(t)
	raw := f.ingested("A.arw", "raw")
	f.ingested("A.jpg", "jpg")
	xmp := f.write("A.xmp", "e")
	f.server.nodes["x"] = verified(hashOf(t, "e"))

	_, done := f.release(raw)
	if len(done.Items) != 1 || !exists(xmp) {
		t.Fatalf("done %+v", done)
	}
	f.release()
	if exists(xmp) {
		t.Error("the sidecar should go with the last file")
	}
}

type ledger struct {
	node string
	kept []string
}

func (l *ledger) Sent(string, int64, time.Time) (string, bool) { return l.node, l.node != "" }
func (l *ledger) Keep(rel string) error                        { l.kept = append(l.kept, rel); return nil }

func TestSidecarSentBySync(t *testing.T) {
	f := newFixture(t)
	f.ingested("d/A.jpg", "aaaa")
	xmp := f.write("d/A.jpg.xmp", "rated")
	l := &ledger{node: "node-d/A.jpg"}
	f.opts.Sidecars = l
	f.release()
	if exists(xmp) || !slices.Equal(l.kept, []string{"d/A.jpg.xmp"}) {
		t.Errorf("sidecar exists=%v kept=%v", exists(xmp), l.kept)
	}
}

func TestSymlinksAndOutsidePathsAreRefused(t *testing.T) {
	f := newFixture(t)
	outside := t.TempDir()
	target := filepath.Join(outside, "O.jpg")
	if err := os.WriteFile(target, []byte("oooo"), 0o644); err != nil {
		t.Fatal(err)
	}
	f.server.nodes["o"] = verified(hashOf(t, "oooo"))
	link := filepath.Join(f.root, "L.jpg")
	dirLink := filepath.Join(f.root, "dir")
	if err := os.Symlink(target, link); err != nil {
		t.Skip("no symlinks")
	}
	if err := os.Symlink(outside, dirLink); err != nil {
		t.Fatal(err)
	}
	plan, _ := f.release()
	f.wantKept(plan, link, "symbolic link")
	f.wantKept(plan, dirLink, "symbolic link")
	for _, sel := range []string{link, dirLink, target, filepath.Join(dirLink, "O.jpg")} {
		plan, _ = f.release(sel)
		if len(plan.Items) != 0 || len(plan.Kept) != 1 || !exists(target) {
			t.Errorf("%s: plan %+v", sel, plan)
		}
	}
}

func TestArchiveInsideTheEditRootIsKept(t *testing.T) {
	f := newFixture(t)
	a := f.ingested("arch/A.jpg", "aaaa")
	f.opts.ArchiveRoot = filepath.Join(f.root, "arch")
	plan, _ := f.release()
	f.wantKept(plan, a, "archive folder")
}

// A row left behind by a rename must not read as a deletion either.
func TestRenamedFileIsNeverReported(t *testing.T) {
	f := newFixture(t)
	a := f.ingested("A.jpg", "aaaa")
	f.ingested("keep.jpg", "k")
	b := filepath.Join(f.root, "renamed.jpg")
	if err := os.Rename(a, b); err != nil {
		t.Fatal(err)
	}
	f.release(b)
	if exists(b) {
		t.Fatal("not released")
	}
	if got := f.sweep(); len(got) != 0 {
		t.Errorf("sweep reported %v", got)
	}
}

func TestNoTrashMeansFinalAndATrashFailureKeeps(t *testing.T) {
	f := newFixture(t)
	a := f.ingested("A.jpg", "aaaa")
	f.opts.Trash = func(string) error { return os.ErrPermission }
	_, done := f.release()
	f.wantKept(done, a, "could not be removed")

	f.opts.CanTrash = func(string) bool { return false }
	plan, _ := f.release()
	if plan.FinalCount != 1 || exists(a) {
		t.Errorf("plan %+v", plan)
	}
}

func TestTrashVanishingAfterThePlanKeeps(t *testing.T) {
	f := newFixture(t)
	a := f.ingested("A.jpg", "aaaa")
	plan, err := Plan(context.Background(), f.opts, []string{a})
	if err != nil {
		t.Fatal(err)
	}
	f.opts.CanTrash = func(string) bool { return false }
	done, err := Apply(context.Background(), f.opts, plan)
	if err != nil {
		t.Fatal(err)
	}
	f.wantKept(done, a, "trash")
}

// A sidecar's own queue rows are recorded too: an ingested .aae is a node, and
// a release of everything must not leave the edit root looking unmounted.
func TestSidecarRowsAreRecorded(t *testing.T) {
	f := newFixture(t)
	f.ingested("IMG.heic", "heic")
	aae := f.ingested("IMG.aae", "aae")
	srt := f.write("IMG.srt", "srt")
	f.row(queue.NewRecord{NodeUUID: "srt", Kind: queue.KindSidecar, Origin: queue.OriginOnline, SourcePath: "/c/IMG.srt",
		LocalPath: srt, FileName: "IMG.srt", FullHash: hashOf(t, "srt")})
	f.release()
	if exists(aae) || exists(srt) {
		t.Fatal("sidecars not released")
	}
	if got := f.sweep(); len(got) != 0 {
		t.Errorf("sweep reported %v", got)
	}
}

func TestSelectionThroughALinkedEditRoot(t *testing.T) {
	f := newFixture(t)
	a := f.ingested("d/A.jpg", "aaaa")
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(f.root, link); err != nil {
		t.Skip("no symlinks")
	}
	f.opts.EditRoot = link
	for _, sel := range []string{link, filepath.Join(link, "d"), filepath.Join(link, "d", "A.jpg"), a} {
		plan, err := Plan(context.Background(), f.opts, []string{sel})
		if err != nil || len(plan.Items) != 1 || len(plan.Kept) != 0 {
			t.Errorf("%s: plan %+v, err %v", sel, plan, err)
		}
	}
}
