package luminar

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
)

type fakePoster struct {
	fakeAttacher
	snaps []branchdam.CatalogSnapshot
	err   error
	resp  branchdam.CatalogSnapshotResponse
}

func (f *fakePoster) PostCatalogSnapshot(_ context.Context, s branchdam.CatalogSnapshot) (*branchdam.CatalogSnapshotResponse, error) {
	if f.err != nil {
		return nil, f.err
	}
	f.snaps = append(f.snaps, s)
	r := f.resp
	return &r, nil
}

// annotatedCatalog builds the fixture catalog, annotates images 101, 102,
// 105 (trashed) and 113, and removes the unmounted pair 111/112 so every
// remaining image has a path.
func annotatedCatalog(t *testing.T, dropUnmounted bool) *Catalog {
	t.Helper()
	path := createFixtureCatalog(t, t.TempDir())
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	stmts := []string{
		`INSERT INTO image_user_attributes (_id_int_64, _out_id_int_64, marker, color, rating, edit_date_int_64) VALUES (201, 101, 1, 1, 5, 1797718673)`,
		`INSERT INTO image_user_attributes (_id_int_64, _out_id_int_64, marker, color, rating) VALUES (202, 102, 2, 5, 9)`,
		`INSERT INTO image_user_attributes (_id_int_64, _out_id_int_64, edit_date_int_64) VALUES (203, 113, 42)`,
		`UPDATE image_user_attributes SET marker = 1, rating = 3 WHERE _out_id_int_64 = 105`,
	}
	if dropUnmounted {
		stmts = append(stmts, `UPDATE images SET marked_to_delete_bool = 1 WHERE _id_int_64 IN (111, 112)`)
	}
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("exec %q: %v", s, err)
		}
	}
	_ = db.Close()
	cat, err := Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cat.Close() })
	return cat
}

// allResolve resolves every fixture path to a UUID derived from the path.
type allResolve struct{ skip map[string]bool }

func (a allResolve) Resolve(p string) (string, bool, error) {
	if a.skip[p] {
		return "", false, nil
	}
	return "uuid:" + p, true, nil
}

func TestSnapshotCompleteWhenEveryImageResolves(t *testing.T) {
	cat := annotatedCatalog(t, true)
	poster := &fakePoster{resp: branchdam.CatalogSnapshotResponse{Applied: 3, Removed: 1}}
	s := &Syncer{Catalog: cat, Index: allResolve{}, Client: poster, AgentID: "a", CatalogPath: "/cat/Luminar.luminarneo"}

	stats, err := s.Sync(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(poster.snaps) != 1 {
		t.Fatalf("snapshots = %d, want 1", len(poster.snaps))
	}
	snap := poster.snaps[0]
	if !snap.Complete || !stats.SnapshotComplete {
		t.Error("complete = false, want true")
	}
	if snap.Catalog.App != "luminar-neo" || snap.Catalog.Key != CatalogKey("/cat/Luminar.luminarneo") || len(snap.Catalog.Key) != 32 {
		t.Errorf("catalog = %+v", snap.Catalog)
	}
	// 101 (full), 102 (reject, Purple, out-of-range rating dropped), 113
	// (edit only). 105 is trashed and not sent.
	if len(snap.Items) != 3 {
		t.Fatalf("items = %+v", snap.Items)
	}
	i0 := snap.Items[0]
	if i0.NodeUUID != "uuid:/Users/test/Pictures/IMG_1000.jpeg" || i0.Rating != 5 || i0.Pick != "pick" ||
		i0.ColorLabel != "Red" || i0.Edit == nil || i0.Edit.EditedAt != 1797718673 {
		t.Errorf("item 101 = %+v", i0)
	}
	i1 := snap.Items[1]
	if i1.Rating != 0 || i1.Pick != "reject" || i1.ColorLabel != "Purple" || i1.Edit != nil {
		t.Errorf("item 102 = %+v", i1)
	}
	if snap.Items[2].Edit == nil || snap.Items[2].Edit.EditedAt != 42 || snap.Items[2].Pick != "" {
		t.Errorf("item 113 = %+v", snap.Items[2])
	}
	if stats.SnapshotApplied != 3 || stats.SnapshotRemoved != 1 || stats.SnapshotUnresolved != 0 {
		t.Errorf("stats = %+v", stats)
	}
}

func TestSnapshotPartialResolveIsNotComplete(t *testing.T) {
	cat := annotatedCatalog(t, false) // 111/112 have no volume mount
	poster := &fakePoster{}
	s := &Syncer{Catalog: cat, Index: allResolve{}, Client: poster, CatalogPath: "/c"}
	stats, err := s.Sync(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if poster.snaps[0].Complete || stats.SnapshotComplete {
		t.Error("complete = true with unresolvable images")
	}
	if stats.SnapshotUnresolved != 2 {
		t.Errorf("unresolved = %d, want 2", stats.SnapshotUnresolved)
	}

	// An image the index does not know has the same effect.
	poster = &fakePoster{}
	cat = annotatedCatalog(t, true)
	s = &Syncer{Catalog: cat, Index: allResolve{skip: map[string]bool{"/Users/test/Pictures/IMG_2000_upscale.jpg": true}}, Client: poster, CatalogPath: "/c"}
	if _, err := s.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if poster.snaps[0].Complete {
		t.Error("complete = true with an unresolved image")
	}
}

func TestSnapshotDryRunPostsNothing(t *testing.T) {
	cat := annotatedCatalog(t, true)
	poster := &fakePoster{}
	s := &Syncer{Catalog: cat, Index: allResolve{}, Client: poster, CatalogPath: "/c", DryRun: true}
	stats, err := s.Sync(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(poster.snaps) != 0 || stats.SnapshotItems != 3 {
		t.Errorf("snaps = %d, items = %d", len(poster.snaps), stats.SnapshotItems)
	}
}

func TestSnapshotOverCapGoesAsIncompleteChunks(t *testing.T) {
	old := maxSnapshotItems
	maxSnapshotItems = 2
	t.Cleanup(func() { maxSnapshotItems = old })

	cat := annotatedCatalog(t, true) // 3 items, all resolved
	poster := &fakePoster{}
	s := &Syncer{Catalog: cat, Index: allResolve{}, Client: poster, CatalogPath: "/c"}
	stats, err := s.Sync(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(poster.snaps) != 2 || len(poster.snaps[0].Items) != 2 || len(poster.snaps[1].Items) != 1 {
		t.Fatalf("chunks = %+v", poster.snaps)
	}
	for i, sn := range poster.snaps {
		if sn.Complete {
			t.Errorf("chunk %d complete = true", i)
		}
	}
	if stats.SnapshotComplete {
		t.Error("stats.SnapshotComplete = true for a chunked snapshot")
	}
}

func TestSnapshotFailureCountsAsErrorAndKeepsEdges(t *testing.T) {
	for _, sentinel := range []error{branchdam.ErrCatalogSnapshotInvalid, branchdam.ErrCatalogSnapshotTooLarge, errors.New("boom")} {
		cat := annotatedCatalog(t, true)
		poster := &fakePoster{err: sentinel}
		s := &Syncer{Catalog: cat, Index: allResolve{}, Client: poster, CatalogPath: "/c"}
		stats, err := s.Sync(context.Background())
		if err != nil {
			t.Fatalf("%v: Sync error %v", sentinel, err)
		}
		if stats.Errors != 1 {
			t.Errorf("%v: Errors = %d, want 1", sentinel, stats.Errors)
		}
	}
}

func TestAnnotationsMapping(t *testing.T) {
	cat := annotatedCatalog(t, true)
	anns, err := cat.Annotations(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	by := map[string]CatalogAnnotation{}
	for _, a := range anns {
		by[a.ImageID] = a
	}
	if a := by["105"]; !a.Trashed || a.Pick != "pick" || a.Rating != 3 {
		t.Errorf("105 = %+v", a)
	}
	if a := by["101"]; a.HasAnnotation() != true || by["103"].HasAnnotation() {
		t.Errorf("HasAnnotation wrong: 101=%+v 103=%+v", a, by["103"])
	}
}

func TestCatalogKeyIsStable(t *testing.T) {
	if CatalogKey("/a/b.luminarneo") != CatalogKey("/a/./b.luminarneo") {
		t.Error("key differs for an equivalent path")
	}
	if CatalogKey("/a/b.luminarneo") == CatalogKey("/a/c.luminarneo") {
		t.Error("key collides")
	}
}

func TestSnapshotUnsupportedServerIsNotAnError(t *testing.T) {
	cat := annotatedCatalog(t, true)
	poster := &fakePoster{err: branchdam.ErrCatalogSnapshotUnsupported}
	s := &Syncer{Catalog: cat, Index: allResolve{}, Client: poster, CatalogPath: "/c"}
	stats, err := s.Sync(context.Background())
	if err != nil || stats.Errors != 0 {
		t.Errorf("err = %v, Errors = %d", err, stats.Errors)
	}
}
