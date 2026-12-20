package ingest

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
	"github.com/s3ntin3l8/branchdam-agent/internal/hashing"
)

type fakeResortChecker struct {
	byHash map[string]branchdam.ContentCheckResult
	err    error
	calls  int
}

func (f *fakeResortChecker) CheckContent(_ context.Context, q branchdam.ContentCheckQuery) (branchdam.ContentCheckResult, error) {
	f.calls++
	if f.err != nil {
		return branchdam.ContentCheckResult{}, f.err
	}
	if r, ok := f.byHash[q.FullHash]; ok {
		return r, nil
	}
	return branchdam.ContentCheckResult{}, nil
}

type fakeResortQueue struct {
	held      map[string]bool
	relocated [][2]string
}

func (q *fakeResortQueue) HeldUpload(_ context.Context, p string) (bool, error) {
	return q.held[p], nil
}
func (q *fakeResortQueue) Relocate(_ context.Context, from, to string) error {
	q.relocated = append(q.relocated, [2]string{from, to})
	return nil
}

func (q *fakeResortQueue) Hold(context.Context, string) error    { return nil }
func (q *fakeResortQueue) Release(context.Context, string) error { return nil }

func resortWrite(t *testing.T, root, rel, content string) string {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func resortHash(t *testing.T, content string) string {
	t.Helper()
	h, err := hashing.FullHash(strings.NewReader(content))
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func liveAt(rel string) branchdam.ContentCheckResult {
	return branchdam.ContentCheckResult{Found: true, LifecycleState: "ACTIVE", RelativePath: rel, NodeUUID: "n"}
}

// resortFixture is the acceptance scenario: three files the server holds
// under a new path, one it does not know, one it trashed.
func resortFixture(t *testing.T) (editRoot string, chk *fakeResortChecker) {
	t.Helper()
	editRoot = t.TempDir()
	resortWrite(t, editRoot, "old/a.jpg", "AAAA")
	resortWrite(t, editRoot, "old/b.jpg", "BBBB")
	resortWrite(t, editRoot, "old/c.jpg", "CCCC")
	resortWrite(t, editRoot, "old/unknown.jpg", "UUUU")
	resortWrite(t, editRoot, "old/trashed.jpg", "TTTT")
	chk = &fakeResortChecker{byHash: map[string]branchdam.ContentCheckResult{
		resortHash(t, "AAAA"): liveAt("2025/a.jpg"),
		resortHash(t, "BBBB"): liveAt("2025/b.jpg"),
		resortHash(t, "CCCC"): {Found: true, LifecycleState: "HIDDEN", RelativePath: "2025/sub/c.jpg"},
		resortHash(t, "TTTT"): {Trashed: true, NodeUUID: "t"},
	}}
	return editRoot, chk
}

func TestPlanAndApplyResort(t *testing.T) {
	editRoot, chk := resortFixture(t)
	plan, err := PlanResort(context.Background(), ResortPlanOptions{LocalEditRoot: editRoot, Checker: chk})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]int{ResortMove: 3, ResortNotOnServer: 1, ResortTrashedOnServer: 1}
	for k, v := range want {
		if plan.Counts[k] != v {
			t.Errorf("counts[%s] = %d, want %d (%v)", k, plan.Counts[k], v, plan.Counts)
		}
	}

	dir := t.TempDir()
	planPath, err := WriteResortPlan(dir, plan)
	if err != nil {
		t.Fatal(err)
	}
	res, resultPath, err := ApplyResortFile(context.Background(), planPath, ResortApplyOptions{LocalEditRoot: editRoot})
	if err != nil {
		t.Fatal(err)
	}
	if res.Counts[ResortMoved] != 3 {
		t.Fatalf("counts = %v", res.Counts)
	}
	if filepath.Dir(resultPath) != dir {
		t.Errorf("result %s not beside plan %s", resultPath, planPath)
	}
	for rel, content := range map[string]string{"2025/a.jpg": "AAAA", "2025/b.jpg": "BBBB", "2025/sub/c.jpg": "CCCC", "old/unknown.jpg": "UUUU", "old/trashed.jpg": "TTTT"} {
		got, err := os.ReadFile(filepath.Join(editRoot, filepath.FromSlash(rel)))
		if err != nil || string(got) != content {
			t.Errorf("%s = %q, %v; want %q", rel, got, err, content)
		}
	}
	for _, gone := range []string{"old/a.jpg", "old/b.jpg", "old/c.jpg"} {
		if _, err := os.Lstat(filepath.Join(editRoot, gone)); err == nil {
			t.Errorf("%s still exists", gone)
		}
	}
}

func TestApplyResortRemovesEmptiedDirsNotEditRoot(t *testing.T) {
	editRoot := t.TempDir()
	resortWrite(t, editRoot, "old/deep/a.jpg", "AAAA")
	chk := &fakeResortChecker{byHash: map[string]branchdam.ContentCheckResult{resortHash(t, "AAAA"): liveAt("new.jpg")}}
	plan, err := PlanResort(context.Background(), ResortPlanOptions{LocalEditRoot: editRoot, Checker: chk})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ApplyResort(context.Background(), plan, ResortApplyOptions{LocalEditRoot: editRoot}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(editRoot, "old")); err == nil {
		t.Error("emptied old/ was not removed")
	}
	if _, err := os.Lstat(editRoot); err != nil {
		t.Errorf("the local edit root was removed: %v", err)
	}
}

func TestPlanResortTargetExists(t *testing.T) {
	editRoot := t.TempDir()
	resortWrite(t, editRoot, "old/a.jpg", "AAAA")
	other := resortWrite(t, editRoot, "2025/a.jpg", "different")
	chk := &fakeResortChecker{byHash: map[string]branchdam.ContentCheckResult{
		resortHash(t, "AAAA"):      liveAt("2025/a.jpg"),
		resortHash(t, "different"): {}, // not on server
	}}
	plan, err := PlanResort(context.Background(), ResortPlanOptions{LocalEditRoot: editRoot, Checker: chk})
	if err != nil {
		t.Fatal(err)
	}
	if plan.Counts[ResortTargetExists] != 1 || plan.Counts[ResortMove] != 0 {
		t.Fatalf("counts = %v", plan.Counts)
	}
	if _, err := ApplyResort(context.Background(), plan, ResortApplyOptions{LocalEditRoot: editRoot}); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(other); string(b) != "different" {
		t.Errorf("target overwritten: %q", b)
	}
}

func TestPlanResortIdenticalTargetIsDuplicateAndAlreadyInPlace(t *testing.T) {
	editRoot := t.TempDir()
	resortWrite(t, editRoot, "old/a.jpg", "AAAA")
	resortWrite(t, editRoot, "2025/a.jpg", "AAAA")
	resortWrite(t, editRoot, "2025/b.jpg", "BBBB")
	chk := &fakeResortChecker{byHash: map[string]branchdam.ContentCheckResult{
		resortHash(t, "AAAA"): liveAt("2025/a.jpg"),
		resortHash(t, "BBBB"): liveAt("2025/b.jpg"),
	}}
	plan, err := PlanResort(context.Background(), ResortPlanOptions{LocalEditRoot: editRoot, Checker: chk})
	if err != nil {
		t.Fatal(err)
	}
	// old/a.jpg and 2025/a.jpg hold the same content: the one already at
	// the target is in place, the other a duplicate that is left alone.
	if plan.Counts[ResortAlreadyInPlace] != 2 || plan.Counts[ResortDuplicate] != 1 || plan.Counts[ResortMove] != 0 {
		t.Fatalf("counts = %v", plan.Counts)
	}
}

func TestPlanResortTwoFilesOneTarget(t *testing.T) {
	editRoot := t.TempDir()
	resortWrite(t, editRoot, "x/a.jpg", "AAAA")
	resortWrite(t, editRoot, "y/a-copy.jpg", "AAAA")
	chk := &fakeResortChecker{byHash: map[string]branchdam.ContentCheckResult{resortHash(t, "AAAA"): liveAt("new/a.jpg")}}
	plan, err := PlanResort(context.Background(), ResortPlanOptions{LocalEditRoot: editRoot, Checker: chk})
	if err != nil {
		t.Fatal(err)
	}
	if plan.Counts[ResortMove] != 1 || plan.Counts[ResortDuplicate] != 1 {
		t.Fatalf("counts = %v", plan.Counts)
	}
	if first := plan.Items[0]; first.Status != ResortMove || !strings.HasSuffix(first.From, filepath.Join("x", "a.jpg")) {
		t.Errorf("first item = %+v; the first in path order must be the move", first)
	}
}

func TestPlanResortUnsafeAndAlreadyInPlace(t *testing.T) {
	editRoot := t.TempDir()
	resortWrite(t, editRoot, "a.jpg", "AAAA")
	resortWrite(t, editRoot, "b.jpg", "BBBB")
	resortWrite(t, editRoot, "c.jpg", "CCCC")
	chk := &fakeResortChecker{byHash: map[string]branchdam.ContentCheckResult{
		resortHash(t, "AAAA"): liveAt("../escape/a.jpg"),
		resortHash(t, "BBBB"): liveAt("b.jpg"),
		resortHash(t, "CCCC"): liveAt(""),
	}}
	plan, err := PlanResort(context.Background(), ResortPlanOptions{LocalEditRoot: editRoot, Checker: chk})
	if err != nil {
		t.Fatal(err)
	}
	if plan.Counts[ResortUnsafePath] != 2 || plan.Counts[ResortAlreadyInPlace] != 1 {
		t.Fatalf("counts = %v", plan.Counts)
	}
}

func TestPlanResortSkipsHiddenTempSymlinksAndHeldUploads(t *testing.T) {
	editRoot := t.TempDir()
	resortWrite(t, editRoot, ".hidden.jpg", "H")
	resortWrite(t, editRoot, ".DS_Store", "D")
	resortWrite(t, editRoot, ".a.jpg"+agentTempSuffix, "T")
	resortWrite(t, editRoot, ".hiddendir/x.jpg", "X")
	held := resortWrite(t, editRoot, "held.jpg", "HELD")
	resortWrite(t, editRoot, "real.jpg", "REAL")
	outside := t.TempDir()
	resortWrite(t, outside, "o.jpg", "OUT")
	if err := os.Symlink(filepath.Join(outside, "o.jpg"), filepath.Join(editRoot, "link.jpg")); err != nil {
		if runtime.GOOS == "windows" {
			t.Skip("symlinks unavailable")
		}
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(editRoot, "linkdir")); err != nil {
		t.Fatal(err)
	}
	resolvedHeld, _ := filepath.EvalSymlinks(held)
	chk := &fakeResortChecker{}
	q := &fakeResortQueue{held: map[string]bool{resolvedHeld: true}}
	plan, err := PlanResort(context.Background(), ResortPlanOptions{LocalEditRoot: editRoot, Checker: chk, Queue: q})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Items) != 1 || !strings.HasSuffix(plan.Items[0].From, "real.jpg") || chk.calls != 1 {
		t.Fatalf("items = %+v, calls = %d; want only real.jpg", plan.Items, chk.calls)
	}
}

func TestPlanResortCheckContentErrorEndsPlan(t *testing.T) {
	editRoot, _ := resortFixture(t)
	for _, err := range []error{
		errors.New("dial tcp: connection refused"),
		&branchdam.HTTPError{StatusCode: 401},
		&branchdam.HTTPError{StatusCode: 404},
		&branchdam.HTTPError{StatusCode: 429},
		&branchdam.HTTPError{StatusCode: 500},
	} {
		chk := &fakeResortChecker{err: err}
		plan, perr := PlanResort(context.Background(), ResortPlanOptions{LocalEditRoot: editRoot, Checker: chk})
		if perr == nil || plan != nil {
			t.Errorf("%v: plan = %v, err = %v; want an error and no plan", err, plan, perr)
		}
		if chk.calls != 1 {
			t.Errorf("%v: %d calls; the plan must stop at the first failure", err, chk.calls)
		}
	}
}

func TestResolveResortRootRefusesOutside(t *testing.T) {
	editRoot := t.TempDir()
	if err := os.MkdirAll(filepath.Join(editRoot, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	if _, root, err := ResolveResortRoot(editRoot, filepath.Join(editRoot, "sub")); err != nil || !strings.HasSuffix(root, "sub") {
		t.Fatalf("sub: %q, %v", root, err)
	}
	if _, _, err := ResolveResortRoot(editRoot, outside); !errors.Is(err, ErrResortRootOutside) {
		t.Errorf("outside: err = %v", err)
	}
	if _, _, err := ResolveResortRoot(editRoot, filepath.Join(editRoot, "..")); !errors.Is(err, ErrResortRootOutside) {
		t.Errorf("..: err = %v", err)
	}
	if err := os.Symlink(outside, filepath.Join(editRoot, "escape")); err != nil {
		if runtime.GOOS == "windows" {
			t.Skip("symlinks unavailable")
		}
		t.Fatal(err)
	}
	if _, _, err := ResolveResortRoot(editRoot, filepath.Join(editRoot, "escape")); !errors.Is(err, ErrResortRootOutside) {
		t.Errorf("symlink: err = %v", err)
	}
}

func TestApplyResortSkipsChangedSource(t *testing.T) {
	editRoot := t.TempDir()
	a := resortWrite(t, editRoot, "old/a.jpg", "AAAA")
	chk := &fakeResortChecker{byHash: map[string]branchdam.ContentCheckResult{resortHash(t, "AAAA"): liveAt("new/a.jpg")}}
	plan, err := PlanResort(context.Background(), ResortPlanOptions{LocalEditRoot: editRoot, Checker: chk})
	if err != nil {
		t.Fatal(err)
	}
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(a, later, later); err != nil {
		t.Fatal(err)
	}
	res, err := ApplyResort(context.Background(), plan, ResortApplyOptions{LocalEditRoot: editRoot})
	if err != nil {
		t.Fatal(err)
	}
	if res.Counts[ResortChanged] != 1 || res.Counts[ResortMoved] != 0 {
		t.Fatalf("counts = %v", res.Counts)
	}
	if _, err := os.Lstat(a); err != nil {
		t.Errorf("a changed file moved anyway: %v", err)
	}
	// Size change, same mtime restored.
	plan2, _ := PlanResort(context.Background(), ResortPlanOptions{LocalEditRoot: editRoot, Checker: chk})
	if err := os.WriteFile(a, []byte("AAAAA"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(a, plan2.Items[0].MTime, plan2.Items[0].MTime); err != nil {
		t.Fatal(err)
	}
	res, _ = ApplyResort(context.Background(), plan2, ResortApplyOptions{LocalEditRoot: editRoot})
	if res.Counts[ResortChanged] != 1 {
		t.Errorf("size change not detected: %v", res.Counts)
	}
}

func TestApplyResortNeverOverwritesTargetCreatedAfterPlan(t *testing.T) {
	editRoot := t.TempDir()
	a := resortWrite(t, editRoot, "old/a.jpg", "AAAA")
	chk := &fakeResortChecker{byHash: map[string]branchdam.ContentCheckResult{resortHash(t, "AAAA"): liveAt("new/a.jpg")}}
	plan, err := PlanResort(context.Background(), ResortPlanOptions{LocalEditRoot: editRoot, Checker: chk})
	if err != nil {
		t.Fatal(err)
	}
	target := resortWrite(t, editRoot, "new/a.jpg", "squatter")
	res, _ := ApplyResort(context.Background(), plan, ResortApplyOptions{LocalEditRoot: editRoot})
	if res.Counts[ResortTargetExists] != 1 {
		t.Fatalf("counts = %v", res.Counts)
	}
	if b, _ := os.ReadFile(target); string(b) != "squatter" {
		t.Errorf("target overwritten: %q", b)
	}
	if _, err := os.Lstat(a); err != nil {
		t.Errorf("source lost: %v", err)
	}
}

func TestApplyResortRefusesSymlinkedTargetParent(t *testing.T) {
	editRoot := t.TempDir()
	resortWrite(t, editRoot, "old/a.jpg", "AAAA")
	chk := &fakeResortChecker{byHash: map[string]branchdam.ContentCheckResult{resortHash(t, "AAAA"): liveAt("new/a.jpg")}}
	plan, err := PlanResort(context.Background(), ResortPlanOptions{LocalEditRoot: editRoot, Checker: chk})
	if err != nil {
		t.Fatal(err)
	}
	// "new" becomes a link out of the root between plan and apply.
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(editRoot, "new")); err != nil {
		if runtime.GOOS == "windows" {
			t.Skip("symlinks unavailable")
		}
		t.Fatal(err)
	}
	res, _ := ApplyResort(context.Background(), plan, ResortApplyOptions{LocalEditRoot: editRoot})
	if res.Counts[ResortUnsafePath] != 1 {
		t.Fatalf("counts = %v", res.Counts)
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Errorf("a file landed outside the root: %v", entries)
	}
	// And the plan itself marks such a target unsafe.
	plan2, err := PlanResort(context.Background(), ResortPlanOptions{LocalEditRoot: editRoot, Checker: chk})
	if err != nil {
		t.Fatal(err)
	}
	if plan2.Counts[ResortUnsafePath] != 1 {
		t.Errorf("plan counts = %v", plan2.Counts)
	}
}

func TestApplyResortTreatsPlanAsUntrusted(t *testing.T) {
	editRoot := t.TempDir()
	a := resortWrite(t, editRoot, "old/a.jpg", "AAAA")
	outside := t.TempDir()
	victim := resortWrite(t, outside, "victim.jpg", "V")
	resolvedEdit, _ := filepath.EvalSymlinks(editRoot)
	info, _ := os.Lstat(a)
	resolvedA, _ := filepath.EvalSymlinks(a)
	base := ResortPlan{Version: 1, LocalEditRoot: resolvedEdit, Root: resolvedEdit}
	mk := func(from, to string) *ResortPlan {
		p := base
		p.Items = []ResortItem{{From: from, To: to, Status: ResortMove, Size: info.Size(), MTime: info.ModTime().UTC()}}
		return &p
	}
	for name, p := range map[string]*ResortPlan{
		"target outside": mk(resolvedA, filepath.Join(outside, "x.jpg")),
		"target dotdot":  mk(resolvedA, filepath.Join(resolvedEdit, "..", "x.jpg")),
		"source outside": mk(victim, filepath.Join(resolvedEdit, "x.jpg")),
	} {
		res, err := ApplyResort(context.Background(), p, ResortApplyOptions{LocalEditRoot: editRoot})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if res.Counts[ResortUnsafePath] != 1 {
			t.Errorf("%s: counts = %v", name, res.Counts)
		}
	}
	if _, err := os.Lstat(victim); err != nil {
		t.Errorf("the file outside the root was touched: %v", err)
	}
	// A plan for another edit root is refused outright.
	other := base
	other.LocalEditRoot = filepath.Join(resolvedEdit, "elsewhere")
	if _, err := ApplyResort(context.Background(), &other, ResortApplyOptions{LocalEditRoot: editRoot}); err == nil {
		t.Error("a plan for another local edit root was applied")
	}
	// Non-move items are never acted on.
	skip := base
	skip.Items = []ResortItem{{From: resolvedA, To: filepath.Join(resolvedEdit, "z.jpg"), Status: ResortNotOnServer}}
	res, _ := ApplyResort(context.Background(), &skip, ResortApplyOptions{LocalEditRoot: editRoot})
	if len(res.Items) != 0 {
		t.Errorf("non-move item acted on: %+v", res.Items)
	}
}

func TestApplyResortRelocatesQueueRowsBeforeMoving(t *testing.T) {
	editRoot := t.TempDir()
	resortWrite(t, editRoot, "old/a.jpg", "AAAA")
	chk := &fakeResortChecker{byHash: map[string]branchdam.ContentCheckResult{resortHash(t, "AAAA"): liveAt("new/a.jpg")}}
	q := &fakeResortQueue{}
	plan, err := PlanResort(context.Background(), ResortPlanOptions{LocalEditRoot: editRoot, Checker: chk, Queue: q})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ApplyResort(context.Background(), plan, ResortApplyOptions{LocalEditRoot: editRoot, Queue: q}); err != nil {
		t.Fatal(err)
	}
	// The rows are relocated under the configured form of the path and, when
	// it differs (a symlinked temp dir, a Windows short name), the resolved one.
	found := false
	for _, r := range q.relocated {
		if r[0] == plan.Items[0].From && r[1] == plan.Items[0].To {
			found = true
		}
	}
	if !found || len(q.relocated) < 1 || len(q.relocated) > 2 {
		t.Errorf("relocated = %v", q.relocated)
	}
}

func TestWriteResortPlanNeverReplaces(t *testing.T) {
	dir := t.TempDir()
	plan := &ResortPlan{Version: 1, CreatedAt: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), Counts: map[string]int{}}
	p1, err := WriteResortPlan(dir, plan)
	if err != nil {
		t.Fatal(err)
	}
	p2, err := WriteResortPlan(dir, plan)
	if err != nil {
		t.Fatal(err)
	}
	if p1 == p2 || filepath.Base(p1) != "resort-plan-20260102T030405Z.json" {
		t.Errorf("paths %s, %s", p1, p2)
	}
	if got, err := ReadResortPlan(p2); err != nil || got.Version != 1 {
		t.Errorf("read back: %+v, %v", got, err)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 2 {
		t.Errorf("leftover temp files: %v", entries)
	}
}

func TestApplyResortSkipsUploadHeldSincePlan(t *testing.T) {
	editRoot := t.TempDir()
	a := resortWrite(t, editRoot, "old/a.jpg", "AAAA")
	chk := &fakeResortChecker{byHash: map[string]branchdam.ContentCheckResult{resortHash(t, "AAAA"): liveAt("new/a.jpg")}}
	q := &fakeResortQueue{held: map[string]bool{}}
	plan, err := PlanResort(context.Background(), ResortPlanOptions{LocalEditRoot: editRoot, Checker: chk, Queue: q})
	if err != nil || plan.Counts[ResortMove] != 1 {
		t.Fatalf("plan: %v %v", plan, err)
	}
	q.held[plan.Items[0].From] = true // a deferred upload appeared after the plan
	res, _ := ApplyResort(context.Background(), plan, ResortApplyOptions{LocalEditRoot: editRoot, Queue: q})
	if res.Counts[ResortChanged] != 1 || len(q.relocated) != 0 {
		t.Errorf("counts = %v, relocated = %v", res.Counts, q.relocated)
	}
	if _, err := os.Lstat(a); err != nil {
		t.Errorf("held file moved: %v", err)
	}
}

func TestApplyResortQueueFailureLeavesFileAndNoStrayLink(t *testing.T) {
	editRoot := t.TempDir()
	a := resortWrite(t, editRoot, "old/a.jpg", "AAAA")
	chk := &fakeResortChecker{byHash: map[string]branchdam.ContentCheckResult{resortHash(t, "AAAA"): liveAt("new/a.jpg")}}
	plan, err := PlanResort(context.Background(), ResortPlanOptions{LocalEditRoot: editRoot, Checker: chk})
	if err != nil {
		t.Fatal(err)
	}
	res, _ := ApplyResort(context.Background(), plan, ResortApplyOptions{LocalEditRoot: editRoot, Queue: failingResortQueue{}})
	if res.Counts[ResortFailed] != 1 {
		t.Fatalf("counts = %v", res.Counts)
	}
	if _, err := os.Lstat(a); err != nil {
		t.Errorf("source lost: %v", err)
	}
	if _, err := os.Lstat(plan.Items[0].To); err == nil {
		t.Error("a link was left at the target")
	}
}

type failingResortQueue struct{}

func (failingResortQueue) HeldUpload(context.Context, string) (bool, error) { return false, nil }
func (failingResortQueue) Hold(context.Context, string) error               { return nil }
func (failingResortQueue) Release(context.Context, string) error            { return nil }
func (failingResortQueue) Relocate(context.Context, string, string) error {
	return errors.New("database is locked")
}

func TestPlanResortCancelled(t *testing.T) {
	editRoot, chk := resortFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if plan, err := PlanResort(ctx, ResortPlanOptions{LocalEditRoot: editRoot, Checker: chk}); err == nil || plan != nil {
		t.Errorf("plan = %v, err = %v; want a cancelled plan to fail", plan, err)
	}
}

// orderedResortQueue records Hold/Relocate/Release in call order and, at each
// Release, whether the source and target files exist then.
type orderedResortQueue struct {
	events []string
	srcDst [2]string
	state  map[string]string
}

func (q *orderedResortQueue) HeldUpload(context.Context, string) (bool, error) { return false, nil }
func (q *orderedResortQueue) Hold(_ context.Context, p string) error {
	q.events = append(q.events, "hold:"+filepath.Base(p))
	return nil
}
func (q *orderedResortQueue) Relocate(_ context.Context, from, to string) error {
	q.events = append(q.events, "relocate:"+filepath.Base(from)+">"+filepath.Base(to))
	return nil
}
func (q *orderedResortQueue) Release(_ context.Context, p string) error {
	_, serr := os.Lstat(q.srcDst[0])
	_, derr := os.Lstat(q.srcDst[1])
	q.events = append(q.events, "release:"+filepath.Base(p))
	q.state[filepath.Base(p)] = fmt.Sprintf("src=%t dst=%t", serr == nil, derr == nil)
	return nil
}

func TestApplyResortNoHardLinkHoldsRowsAroundRename(t *testing.T) {
	old := resortLink
	resortLink = func(string, string) error { return &os.LinkError{Op: "link", Err: syscall.EPERM} }
	t.Cleanup(func() { resortLink = old })

	editRoot := t.TempDir()
	a := resortWrite(t, editRoot, "old/a.jpg", "AAAA")
	chk := &fakeResortChecker{byHash: map[string]branchdam.ContentCheckResult{resortHash(t, "AAAA"): liveAt("new/a.jpg")}}
	q := &orderedResortQueue{state: map[string]string{}}
	plan, err := PlanResort(context.Background(), ResortPlanOptions{LocalEditRoot: editRoot, Checker: chk, Queue: q})
	if err != nil || plan.Counts[ResortMove] != 1 {
		t.Fatalf("plan: %v %v", plan, err)
	}
	q.srcDst = [2]string{plan.Items[0].From, plan.Items[0].To}
	q.events = nil
	res, err := ApplyResort(context.Background(), plan, ResortApplyOptions{LocalEditRoot: editRoot, Queue: q})
	if err != nil || res.Counts[ResortMoved] != 1 {
		t.Fatalf("apply: %v %v", res, err)
	}
	if _, err := os.Lstat(a); err == nil {
		t.Error("source still present")
	}
	first, last := q.events[0], q.events[len(q.events)-1]
	if !strings.HasPrefix(first, "hold:") || !strings.HasPrefix(last, "release:") {
		t.Fatalf("events = %v; want hold first, release last", q.events)
	}
	for _, e := range q.events {
		if strings.HasPrefix(e, "release:") && q.state[strings.TrimPrefix(e, "release:")] != "src=false dst=true" {
			t.Errorf("released before the rename finished: %v", q.state)
		}
	}
	holdIdx, relIdx := -1, -1
	for i, e := range q.events {
		if strings.HasPrefix(e, "relocate:") && relIdx < 0 {
			relIdx = i
		}
		if strings.HasPrefix(e, "hold:") && holdIdx < 0 {
			holdIdx = i
		}
	}
	if holdIdx < 0 || relIdx < 0 || holdIdx > relIdx {
		t.Errorf("events = %v; want hold before relocate", q.events)
	}
}

type relocateFailQueue struct {
	orderedResortQueue
}

func (q *relocateFailQueue) Relocate(context.Context, string, string) error {
	return errors.New("database is locked")
}

func TestApplyResortNoHardLinkReleasesWhenMoveFails(t *testing.T) {
	old := resortLink
	resortLink = func(string, string) error { return &os.LinkError{Op: "link", Err: syscall.EPERM} }
	t.Cleanup(func() { resortLink = old })

	editRoot := t.TempDir()
	a := resortWrite(t, editRoot, "old/a.jpg", "AAAA")
	chk := &fakeResortChecker{byHash: map[string]branchdam.ContentCheckResult{resortHash(t, "AAAA"): liveAt("new/a.jpg")}}
	plan, err := PlanResort(context.Background(), ResortPlanOptions{LocalEditRoot: editRoot, Checker: chk})
	if err != nil || plan.Counts[ResortMove] != 1 {
		t.Fatalf("plan: %v %v", plan, err)
	}
	q := &relocateFailQueue{orderedResortQueue{state: map[string]string{}, srcDst: [2]string{plan.Items[0].From, plan.Items[0].To}}}
	res, _ := ApplyResort(context.Background(), plan, ResortApplyOptions{LocalEditRoot: editRoot, Queue: q})
	if res.Counts[ResortFailed] != 1 {
		t.Fatalf("counts = %v", res.Counts)
	}
	if _, err := os.Lstat(a); err != nil {
		t.Errorf("source lost: %v", err)
	}
	holds, releases := 0, 0
	for _, e := range q.events {
		switch {
		case strings.HasPrefix(e, "hold:"):
			holds++
		case strings.HasPrefix(e, "release:"):
			releases++
		}
	}
	if holds == 0 || releases < holds {
		t.Errorf("events = %v; every hold needs a release", q.events)
	}
}
