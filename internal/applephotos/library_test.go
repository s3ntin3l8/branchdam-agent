package applephotos

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

var edited = asset{
	pk: 1, uuid: "A0000000-0000-4000-8000-000000000001", ext: "jpeg",
	kind: 0, scope: 0, adjusted: 2, editor: "com.apple.Photos", origName: "IMG_0001.JPG",
	masterLocal: 1, renderLocal: 1,
}

// TestOpenModeROSeesLiveWAL mirrors internal/luminar's TestModeROSeesLiveWAL
// against a Photos-shaped database: with a writer connection held open (so
// nothing checkpoints), an asset row that exists only in the -wal file is
// visible through Open, and a write through the read-only handle fails.
func TestOpenModeROSeesLiveWAL(t *testing.T) {
	ctx := context.Background()
	lib := newLibrary(t, "")
	dbPath := DatabasePath(lib)

	writer, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = writer.Close() }()
	writer.SetMaxOpenConns(1)
	conn, err := writer.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if _, err := conn.ExecContext(ctx, `PRAGMA journal_mode=WAL`); err != nil {
		t.Fatalf("set WAL mode: %v", err)
	}
	for _, s := range edited.inserts() {
		if _, err := conn.ExecContext(ctx, s); err != nil {
			t.Fatalf("exec %q: %v", s, err)
		}
	}
	fi, err := os.Stat(dbPath + "-wal")
	if err != nil || fi.Size() == 0 {
		t.Fatalf("expected a non-empty -wal file holding the uncheckpointed rows (stat err %v)", err)
	}

	l := mustOpen(t, lib)
	got, err := l.EditedAssets(ctx)
	if err != nil {
		t.Fatalf("EditedAssets: %v", err)
	}
	if len(got) != 1 || got[0].UUID != edited.uuid {
		t.Fatalf("EditedAssets = %+v, want the one asset still in the WAL", got)
	}

	if _, err := l.db.ExecContext(ctx, `INSERT INTO ZASSET (Z_PK, ZUUID) VALUES (99, 'nope')`); err == nil {
		t.Error("write through the read-only handle unexpectedly succeeded")
	}
}

// TestEditedAssetsFilters proves the query returns exactly the edited,
// library-scope photos, with their path parts and resource facts.
func TestEditedAssetsFilters(t *testing.T) {
	notEdited := edited
	notEdited.pk, notEdited.uuid, notEdited.adjusted = 2, "B0000000-0000-4000-8000-000000000002", 0
	video := edited
	video.pk, video.uuid, video.kind = 3, "C0000000-0000-4000-8000-000000000003", 1
	shared := edited
	shared.pk, shared.uuid, shared.scope = 4, "D0000000-0000-4000-8000-000000000004", 2
	noResources := edited
	noResources.pk, noResources.uuid, noResources.masterLocal, noResources.renderLocal = 5, "E0000000-0000-4000-8000-000000000005", -1, -1
	twoRenders := edited
	twoRenders.pk, twoRenders.uuid, twoRenders.renderRows, twoRenders.trashed, twoRenders.hidden = 6, "F0000000-0000-4000-8000-000000000006", 1, 1, 1

	lib := newLibrary(t, "", edited, notEdited, video, shared, noResources, twoRenders)
	l := mustOpen(t, lib)
	got, err := l.EditedAssets(context.Background())
	if err != nil {
		t.Fatalf("EditedAssets: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("got %d rows, want 3 (edited, noResources, twoRenders): %+v", len(got), got)
	}

	a := got[0]
	if a.UUID != edited.uuid || a.Directory != "A" || a.FileName != edited.uuid+".jpeg" ||
		a.OriginalFileName != "IMG_0001.JPG" || a.EditorBundleID != "com.apple.Photos" {
		t.Errorf("row 0 path parts = %+v", a)
	}
	if a.MasterCount != 1 || !a.MasterLocal || a.RenderCount != 1 || !a.RenderLocal || a.Trashed || a.Hidden {
		t.Errorf("row 0 resource facts = %+v", a)
	}
	if a.CreatedUnix() != 786000000+appleEpochOffset {
		t.Errorf("CreatedUnix = %d", a.CreatedUnix())
	}

	if b := got[1]; b.UUID != noResources.uuid || b.MasterCount != 0 || b.RenderCount != 0 {
		t.Errorf("row 1 = %+v, want the asset with no resource rows and zero counts", b)
	}
	if c := got[2]; c.UUID != twoRenders.uuid || c.RenderCount != 2 || !c.Trashed || !c.Hidden {
		t.Errorf("row 2 = %+v, want two render rows, trashed and hidden", c)
	}
}

// TestEditedAssetsNoFanOutOnDuplicateAttributes pins the one-row-per-asset
// guarantee against a second ZADDITIONALASSETATTRIBUTES row for the same
// asset: a fan-out would post the same edge twice and double-count it.
func TestEditedAssetsNoFanOutOnDuplicateAttributes(t *testing.T) {
	lib := newLibrary(t, "", edited)
	db, err := sql.Open("sqlite", DatabasePath(lib))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO ZADDITIONALASSETATTRIBUTES (ZASSET, ZORIGINALFILENAME, ZEDITORBUNDLEID) VALUES (?, '', '')`, edited.pk); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	got, err := mustOpen(t, lib).EditedAssets(context.Background())
	if err != nil {
		t.Fatalf("EditedAssets: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("got %d rows for one asset, want 1: %+v", len(got), got)
	}
	if got[0].OriginalFileName != "IMG_0001.JPG" || got[0].EditorBundleID != "com.apple.Photos" {
		t.Errorf("row = %+v, want the non-empty attribute values", got[0])
	}
}

func TestOpenMissingColumn(t *testing.T) {
	lib := newLibrary(t, "ZINTERNALRESOURCE.ZVERSION")
	_, err := Open(context.Background(), lib)
	if err == nil {
		t.Fatal("Open succeeded against a schema missing ZINTERNALRESOURCE.ZVERSION")
	}
	if !strings.Contains(err.Error(), "ZINTERNALRESOURCE.ZVERSION") {
		t.Errorf("error %q does not name the missing column", err)
	}

	// DumpSchema still works on that library and reports the gap.
	presence, err := DumpSchema(context.Background(), lib)
	if err != nil {
		t.Fatalf("DumpSchema: %v", err)
	}
	var found bool
	for _, p := range presence {
		if p.Table == "ZINTERNALRESOURCE" && p.Column == "ZVERSION" {
			found = true
			if p.Present {
				t.Error("DumpSchema reports the omitted column as present")
			}
		} else if !p.Present {
			t.Errorf("DumpSchema reports %s.%s missing", p.Table, p.Column)
		}
	}
	if !found {
		t.Error("DumpSchema did not report ZINTERNALRESOURCE.ZVERSION")
	}
}

func TestOpenMissingTable(t *testing.T) {
	lib := filepath.Join(t.TempDir(), "lib.photoslibrary")
	if err := os.MkdirAll(filepath.Join(lib, "database"), 0o755); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", DatabasePath(lib))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE other (x INTEGER)`); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
	_, err = Open(context.Background(), lib)
	if err == nil || !strings.Contains(err.Error(), "ZASSET.ZUUID") {
		t.Errorf("Open error = %v, want one naming ZASSET.ZUUID", err)
	}
}

func TestOpenMissingLibrary(t *testing.T) {
	_, err := Open(context.Background(), filepath.Join(t.TempDir(), "nope.photoslibrary"))
	if err == nil || errors.Is(err, ErrNoFullDiskAccess) {
		t.Errorf("Open error = %v, want a not-found error that is not ErrNoFullDiskAccess", err)
	}
}

// TestOpenNoFullDiskAccess stands in for macOS's TCC refusal with a
// chmod 000 bundle: every read inside it fails with a permission error.
func TestOpenNoFullDiskAccess(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("chmod 000 does not deny reads on Windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("root bypasses file permissions")
	}
	lib := newLibrary(t, "", edited)
	if err := os.Chmod(lib, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(lib, 0o755) })

	_, err := Open(context.Background(), lib)
	if !errors.Is(err, ErrNoFullDiskAccess) {
		t.Fatalf("Open error = %v, want ErrNoFullDiskAccess", err)
	}
	if !strings.Contains(err.Error(), "Full Disk Access") {
		t.Errorf("error %q does not tell the user to grant Full Disk Access", err)
	}
	if _, err := DumpSchema(context.Background(), lib); !errors.Is(err, ErrNoFullDiskAccess) {
		t.Errorf("DumpSchema error = %v, want ErrNoFullDiskAccess", err)
	}
}

func TestReadOnlyDSNEscapes(t *testing.T) {
	dsn, err := readOnlyDSN("/Users/x/Pictures/Photos Library?#%.photoslibrary/database/Photos.sqlite")
	if err != nil {
		t.Fatal(err)
	}
	want := "file:///Users/x/Pictures/Photos%20Library%3F%23%25.photoslibrary/database/Photos.sqlite?_query_only=1&mode=ro"
	if runtime.GOOS != "windows" && dsn != want {
		t.Errorf("dsn = %q, want %q", dsn, want)
	}
	if strings.Contains(dsn, "immutable") {
		t.Errorf("dsn %q must never use immutable", dsn)
	}
}
