package luminar

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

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

// annotatedCatalog builds the fixture catalog and annotates it:
//
//	101  pick, 5 stars, red label, edited (history g-101: distinct tools, repeats)
//	102  reject, rating 9 (out of range, dropped), purple label
//	103  4 stars, red label
//	105  trashed pick, 3 stars (never sent)
//	113  edited, history g-113 unparsable
//
// The unmounted pair 111/112 is removed when dropUnmounted, so every
// remaining image has a path. History files sit in <dir>/History/.
func annotatedCatalog(t *testing.T, dropUnmounted bool) *Catalog {
	cat, _ := annotatedCatalogAt(t, dropUnmounted)
	return cat
}

func annotatedCatalogAt(t *testing.T, dropUnmounted bool) (*Catalog, string) {
	t.Helper()
	return annotatedCatalogMount(t, dropUnmounted, "")
}

// annotatedCatalogMount is annotatedCatalogAt with the mounted volume pointed
// at mount (when not empty) instead of "/".
func annotatedCatalogMount(t *testing.T, dropUnmounted bool, mount string) (*Catalog, string) {
	t.Helper()
	dir := t.TempDir()
	path := createFixtureCatalog(t, dir)
	if err := os.MkdirAll(filepath.Join(dir, "History"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"g-101": `{"layers_array":[{"edits_array":[{"tool_name":"AIEnhanceAdjustmentLayer"},{"tool_name":"AIStructureEffect"}]},{"edits_array":[{"tool_name":"AIEnhanceAdjustmentLayer"},{"tool_name":"DenoiseAIRaw"},{"tool_name":""}]}]}`,
		"g-113": `{not json`,
	} {
		if err := os.WriteFile(filepath.Join(dir, "History", name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	stmts := []string{
		`INSERT INTO image_user_attributes (_id_int_64, _out_id_int_64, marker, color, rating, edit_date_int_64) VALUES (201, 101, 1, 1, 5, 1797718673)`,
		`INSERT INTO image_user_attributes (_id_int_64, _out_id_int_64, marker, color, rating) VALUES (202, 102, 2, 5, 9)`,
		`INSERT INTO image_user_attributes (_id_int_64, _out_id_int_64, edit_date_int_64) VALUES (203, 113, 42)`,
		`INSERT INTO image_user_attributes (_id_int_64, _out_id_int_64, color, rating) VALUES (204, 103, 1, 4)`,
		`UPDATE image_user_attributes SET marker = 1, rating = 3 WHERE _out_id_int_64 = 105`,
		// 111 sits on the unmounted volume: a candidate with no path.
		`INSERT INTO image_user_attributes (_id_int_64, _out_id_int_64, rating) VALUES (205, 111, 2)`,
		// 101 has an older state and a current one; 113's current state
		// has an unparsable file; 103 has a state but is not edited.
		`INSERT INTO img_history_states (_id_int_64, name_wide_ch, data_wide_ch, guid_wide_ch, crop_info_wide_ch, hash_wide_ch) VALUES (1, '', '', 'g-old', '', '')`,
		`INSERT INTO img_history_states (_id_int_64, name_wide_ch, data_wide_ch, guid_wide_ch, crop_info_wide_ch, hash_wide_ch) VALUES (2, '', '', 'g-101', '', '')`,
		`INSERT INTO img_history_states (_id_int_64, name_wide_ch, data_wide_ch, guid_wide_ch, crop_info_wide_ch, hash_wide_ch) VALUES (3, '', '', 'g-113', '', '')`,
		`INSERT INTO image_history_state_proxy (_id_int_64, _image_id_int_64, _state_id_int_64, current) VALUES (1, 101, 1, 0)`,
		`INSERT INTO image_history_state_proxy (_id_int_64, _image_id_int_64, _state_id_int_64, current) VALUES (2, 101, 2, 1)`,
		`INSERT INTO image_history_state_proxy (_id_int_64, _image_id_int_64, _state_id_int_64, current) VALUES (3, 113, 3, 1)`,
	}
	if mount != "" {
		stmts = append(stmts, `UPDATE volumes SET info_wide_ch = '{"kMountPointSerializationKey":"`+filepath.ToSlash(mount)+`"}' WHERE _id_int_64 = 2`)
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
	return cat, path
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
	cat, catPath := annotatedCatalogAt(t, true)
	poster := &fakePoster{resp: branchdam.CatalogSnapshotResponse{Applied: 4, Removed: 1}}
	s := &Syncer{Catalog: cat, Index: allResolve{}, Client: poster, AgentID: "a", CatalogPath: catPath}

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
	if snap.Catalog.App != "luminar-neo" || snap.Catalog.Key != CatalogKey(catPath) || len(snap.Catalog.Key) != 32 {
		t.Errorf("catalog = %+v", snap.Catalog)
	}
	// 101 (full), 102 (reject and label), 103 (rating and label), 113 (edit only).
	// 105 is trashed and not sent.
	if len(snap.Items) != 4 {
		t.Fatalf("items = %+v", snap.Items)
	}
	i0 := snap.Items[0]
	if i0.NodeUUID != "uuid:/Users/test/Pictures/IMG_1000.jpeg" || i0.Rating != 5 || i0.Pick != "pick" ||
		i0.Edit == nil || i0.Edit.EditedAt != 1797718673 ||
		strings.Join(i0.Edit.Tools, ",") != "AIEnhanceAdjustmentLayer,AIStructureEffect,DenoiseAIRaw" {
		t.Errorf("item 101 = %+v (edit %+v)", i0, i0.Edit)
	}
	i1 := snap.Items[1]
	if i1.Rating != 0 || i1.Pick != "reject" || i1.Edit != nil {
		t.Errorf("item 102 = %+v", i1)
	}
	if i2 := snap.Items[2]; i2.Rating != 4 || i2.Pick != "" || i2.Edit != nil {
		t.Errorf("item 103 = %+v", i2)
	}
	i3 := snap.Items[3]
	if i3.Edit == nil || i3.Edit.EditedAt != 42 || i3.Pick != "" || i3.Edit.Tools == nil || len(i3.Edit.Tools) != 0 {
		t.Errorf("item 113 = %+v (edit %+v)", i3, i3.Edit)
	}
	for i, want := range []string{"Red", "Purple", "Red", ""} {
		if got := snap.Items[i].ColorLabel; got != want {
			t.Errorf("item %d colour label = %q, want %q", i, got, want)
		}
	}
	for _, it := range snap.Items {
		if strings.Contains(it.NodeUUID, "IMG_2000.jpeg") {
			t.Errorf("trashed image sent: %+v", it)
		}
	}
	if stats.SnapshotApplied != 4 || stats.SnapshotRemoved != 1 || stats.SnapshotUnresolved != 0 || stats.SnapshotResolved != 4 {
		t.Errorf("stats = %+v", stats)
	}
	if stats.SnapshotRated != 2 || stats.SnapshotPicks != 1 || stats.SnapshotRejects != 1 || stats.SnapshotEdited != 2 || stats.SnapshotLabelled != 3 {
		t.Errorf("counts = %+v", stats)
	}
}

// The empty tool list of an unparsable history must reach the wire as [].
func TestSnapshotItemsMarshalEmptyToolsAsArray(t *testing.T) {
	_, tools := readEdit("/nope/catalog.db", "g")
	item := branchdam.CatalogSnapshotItem{NodeUUID: "n", Edit: &branchdam.CatalogSnapshotEdit{EditedAt: 1, Tools: tools}}
	b, err := json.Marshal(item)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"tools":[]`) {
		t.Errorf("json = %s", b)
	}
}

func TestReadEditCapsToolsAndRejectsTraversal(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "History"), 0o755); err != nil {
		t.Fatal(err)
	}
	var edits []string
	for i := 0; i < 80; i++ {
		edits = append(edits, `{"tool_name":"T`+strings.Repeat("x", i%3*40)+string(rune('A'+i%26))+`_`+string(rune('a'+i/26))+`"}`)
	}
	body := `{"layers_array":[{"edits_array":[` + strings.Join(edits, ",") + `]}]}`
	if err := os.WriteFile(filepath.Join(dir, "History", "g"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "secret"), []byte(`{"layers_array":[{"edits_array":[{"tool_name":"leak"}]}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	_, tools := readEdit(filepath.Join(dir, "catalog.db"), "g")
	if len(tools) != 50 {
		t.Fatalf("len = %d, want 50", len(tools))
	}
	for _, name := range tools {
		if len([]rune(name)) > 64 {
			t.Errorf("name %q longer than 64", name)
		}
	}
	for _, g := range []string{"../secret", "..", "", "a/b"} {
		if kind, got := readEdit(filepath.Join(dir, "catalog.db"), g); kind != editUnknown || len(got) != 0 || got == nil {
			t.Errorf("guid %q -> %v, want []", g, got)
		}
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
	if stats.SnapshotUnresolved != 1 {
		t.Errorf("unresolved = %d, want 1", stats.SnapshotUnresolved)
	}

	// An image the index does not know has the same effect.
	poster = &fakePoster{}
	cat = annotatedCatalog(t, true)
	s = &Syncer{Catalog: cat, Index: allResolve{skip: map[string]bool{"/Users/test/Pictures/IMG_6000.jpeg": true}}, Client: poster, CatalogPath: "/c"}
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
	if len(poster.snaps) != 0 || stats.SnapshotItems != 4 {
		t.Errorf("snaps = %d, items = %d", len(poster.snaps), stats.SnapshotItems)
	}
}

func TestSnapshotOverCapGoesAsIncompleteChunks(t *testing.T) {
	old := maxSnapshotItems
	maxSnapshotItems = 2
	t.Cleanup(func() { maxSnapshotItems = old })

	cat := annotatedCatalog(t, true) // 4 items, all resolved
	poster := &fakePoster{}
	s := &Syncer{Catalog: cat, Index: allResolve{}, Client: poster, CatalogPath: "/c"}
	stats, err := s.Sync(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(poster.snaps) != 2 || len(poster.snaps[0].Items) != 2 || len(poster.snaps[1].Items) != 2 {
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
	if a := by["101"]; a.HasAnnotation() != true || a.HistoryGUID != "g-101" || by["104"].HasAnnotation() {
		t.Errorf("HasAnnotation wrong: 101=%+v 104=%+v", a, by["104"])
	}
	if by["113"].HistoryGUID != "g-113" || by["102"].HistoryGUID != "" {
		t.Errorf("history guids: 113=%+v 102=%+v", by["113"], by["102"])
	}
}

// Each image here has nothing but a colour value, so a known label alone must
// get it posted, and no label or an unknown number must post no item.
func TestSnapshotColorLabels(t *testing.T) {
	for _, tc := range []struct {
		code int
		want string
	}{
		{0, ""}, {1, "Red"}, {2, "Yellow"}, {3, "Green"}, {4, "Blue"}, {5, "Purple"}, {6, ""}, {-1, ""},
	} {
		t.Run(fmt.Sprintf("color %d", tc.code), func(t *testing.T) {
			path := createFixtureCatalog(t, t.TempDir())
			db, err := sql.Open("sqlite", "file:"+path)
			if err != nil {
				t.Fatal(err)
			}
			_, err = db.Exec(`INSERT INTO image_user_attributes (_id_int_64, _out_id_int_64, color) VALUES (201, 101, ?)`, tc.code)
			_ = db.Close()
			if err != nil {
				t.Fatal(err)
			}
			cat, err := Open(context.Background(), path)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = cat.Close() })

			poster := &fakePoster{}
			s := &Syncer{Catalog: cat, Index: allResolve{}, Client: poster, CatalogPath: path}
			stats, err := s.Sync(context.Background())
			if err != nil || stats.Errors != 0 {
				t.Fatalf("err = %v, Errors = %d", err, stats.Errors)
			}
			if len(poster.snaps) != 1 {
				t.Fatalf("snapshots = %d, want 1", len(poster.snaps))
			}
			items := poster.snaps[0].Items
			if tc.want == "" {
				if len(items) != 0 {
					t.Errorf("items = %+v, want none", items)
				}
				return
			}
			want := branchdam.CatalogSnapshotItem{NodeUUID: "uuid:/Users/test/Pictures/IMG_1000.jpeg", ColorLabel: tc.want}
			if len(items) != 1 || items[0] != want {
				t.Errorf("items = %+v, want [%+v]", items, want)
			}
		})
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

// budgetResolve resolves only the file names in allow and reports not-found
// for the rest, the way ContentHashResolver does once its byte budget is
// spent.
type budgetResolve struct{ allow map[string]bool }

func (b *budgetResolve) Resolve(p string) (string, bool, error) {
	if !b.allow[filepath.Base(p)] {
		return "", false, nil
	}
	return "uuid:" + p, true, nil
}

func TestSnapshotBudgetCutIsIncomplete(t *testing.T) {
	cat := annotatedCatalog(t, true)
	poster := &fakePoster{}
	s := &Syncer{Catalog: cat, Index: &budgetResolve{allow: map[string]bool{"IMG_1000.jpeg": true, "IMG_6000.jpeg": true}}, Client: poster, CatalogPath: "/c"}
	stats, err := s.Sync(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(poster.snaps) != 1 || poster.snaps[0].Complete || stats.SnapshotComplete {
		t.Fatalf("snaps = %+v, stats = %+v", poster.snaps, stats)
	}
	if len(poster.snaps[0].Items) != 2 || stats.SnapshotUnresolved != 2 {
		t.Errorf("items = %d, unresolved = %d", len(poster.snaps[0].Items), stats.SnapshotUnresolved)
	}
}

// A cut pass is resumed: the second pass reuses the first pass's resolutions,
// so a budget of two lookups per pass finishes the four images in two passes.
func TestSnapshotResumesAcrossPasses(t *testing.T) {
	root := t.TempDir()
	cat, _ := annotatedCatalogMount(t, true, root)
	if err := os.MkdirAll(filepath.Join(root, "Users/test/Pictures"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"IMG_1000.jpeg", "IMG_1000_upscale.jpg", "DJI_0002_D.JPG", "IMG_6000.jpeg"} {
		if err := os.WriteFile(filepath.Join(root, "Users/test/Pictures", f), []byte(f), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cache := &ResolvedCache{}
	idx := &budgetResolve{allow: map[string]bool{"IMG_1000.jpeg": true, "IMG_6000.jpeg": true}}
	poster := &fakePoster{}
	run := func() {
		s := &Syncer{Catalog: cat, Index: idx, Client: poster, CatalogPath: "/c", Resolved: cache}
		if _, err := s.Sync(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	run()
	if poster.snaps[0].Complete {
		t.Fatal("first pass complete")
	}
	// The budget of the second pass only covers the images the first missed.
	idx.allow = map[string]bool{"IMG_1000_upscale.jpg": true, "DJI_0002_D.JPG": true}
	run()
	if !poster.snaps[1].Complete || len(poster.snaps[1].Items) != 4 {
		t.Errorf("second pass = %+v", poster.snaps[1])
	}
}

func TestSnapshotNoAnnotationsSendsNothing(t *testing.T) {
	cat := annotatedCatalog(t, true)
	poster := &fakePoster{}
	s := &Syncer{Catalog: cat, Index: allResolve{}, Client: poster, CatalogPath: "/c", NoAnnotations: true}
	if _, err := s.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(poster.snaps) != 0 {
		t.Errorf("snapshots = %d, want 0", len(poster.snaps))
	}
}

// blockOn resolves everything except the named file, which blocks until the
// context ends and then fails with its error (a hash cut by the pass timeout).
type blockOn struct {
	ctx  context.Context
	name string
}

func (b blockOn) Resolve(p string) (string, bool, error) {
	if filepath.Base(p) == b.name {
		<-b.ctx.Done()
		return "", false, b.ctx.Err()
	}
	return "uuid:" + p, true, nil
}

func TestSnapshotPassTimeoutSendsPartialIncomplete(t *testing.T) {
	cat := annotatedCatalog(t, true)
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	poster := &fakePoster{}
	s := &Syncer{Catalog: cat, Index: blockOn{ctx: ctx, name: "IMG_6000.jpeg"}, Client: poster, CatalogPath: "/c"}
	stats, err := s.Sync(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(poster.snaps) != 1 || poster.snaps[0].Complete || stats.SnapshotComplete || len(poster.snaps[0].Items) != 3 {
		t.Errorf("snaps = %+v", poster.snaps)
	}
}
