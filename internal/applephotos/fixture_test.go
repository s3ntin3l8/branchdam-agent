package applephotos

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	_ "modernc.org/sqlite"
)

// fixtureSchema creates the subset of the verified Photos schema (see
// docs/apple-photos-library.md) that DefaultLibraryQuery and LivePhotoQuery
// read. omit names
// a "TABLE.COLUMN" to leave out, for the missing-column test.
func fixtureSchema(omit string) []string {
	var stmts []string
	for _, tc := range RequiredColumns {
		var cols []string
		for _, c := range tc.Columns {
			if tc.Table+"."+c == omit {
				continue
			}
			typ := "INTEGER"
			switch c {
			case "ZUUID", "ZDIRECTORY", "ZFILENAME", "ZORIGINALFILENAME", "ZEDITORBUNDLEID", "ZMEDIAGROUPUUID":
				typ = "VARCHAR"
			case "ZDATECREATED":
				typ = "TIMESTAMP"
			}
			if c == "Z_PK" {
				typ = "INTEGER PRIMARY KEY"
			}
			cols = append(cols, c+" "+typ)
		}
		stmts = append(stmts, fmt.Sprintf("CREATE TABLE %s (%s)", tc.Table, strings.Join(cols, ", ")))
	}
	return stmts
}

// asset describes one fixture asset row plus its resource rows.
type asset struct {
	pk          int
	uuid        string
	ext         string
	kind        int
	scope       int
	adjusted    int
	trashed     int
	hidden      int
	editor      string
	origName    string
	masterLocal int // -1: no master row
	renderLocal int // -1: no render row
	renderRows  int // extra render rows beyond the first (ambiguity)

	// Live Photo fields; the zero values describe a regular photo.
	kindSubtype int    // ZKINDSUBTYPE: 2 = Live Photo
	mediaGroup  string // ZMEDIAGROUPUUID; "" inserts NULL
	videoRows   int    // video-half resource rows (type 3, subtype 18, version 0)
	videoLocal  int    // ZLOCALAVAILABILITY of those rows
}

func (a asset) dir() string      { return a.uuid[:1] }
func (a asset) fileName() string { return a.uuid + "." + a.ext }

func (a asset) inserts() []string {
	mediaGroup := "NULL"
	if a.mediaGroup != "" {
		mediaGroup = "'" + a.mediaGroup + "'"
	}
	stmts := []string{
		fmt.Sprintf(`INSERT INTO ZASSET (Z_PK, ZUUID, ZDIRECTORY, ZFILENAME, ZKIND, ZKINDSUBTYPE, ZMEDIAGROUPUUID, ZDATECREATED, ZADJUSTMENTSSTATE, ZTRASHEDSTATE, ZHIDDEN, ZBUNDLESCOPE)
			VALUES (%d, '%s', '%s', '%s', %d, %d, %s, 786000000.5, %d, %d, %d, %d)`,
			a.pk, a.uuid, a.dir(), a.fileName(), a.kind, a.kindSubtype, mediaGroup, a.adjusted, a.trashed, a.hidden, a.scope),
		fmt.Sprintf(`INSERT INTO ZADDITIONALASSETATTRIBUTES (ZASSET, ZORIGINALFILENAME, ZEDITORBUNDLEID) VALUES (%d, '%s', '%s')`,
			a.pk, a.origName, a.editor),
	}
	if a.masterLocal >= 0 {
		stmts = append(stmts, fmt.Sprintf(`INSERT INTO ZINTERNALRESOURCE (ZASSET, ZRESOURCETYPE, ZDATASTORESUBTYPE, ZVERSION, ZRECIPEID, ZLOCALAVAILABILITY, ZDATALENGTH)
			VALUES (%d, 0, 1, 0, 0, %d, 100)`, a.pk, a.masterLocal))
	}
	if a.renderLocal >= 0 {
		for i := 0; i <= a.renderRows; i++ {
			stmts = append(stmts, fmt.Sprintf(`INSERT INTO ZINTERNALRESOURCE (ZASSET, ZRESOURCETYPE, ZDATASTORESUBTYPE, ZVERSION, ZRECIPEID, ZLOCALAVAILABILITY, ZDATALENGTH)
				VALUES (%d, 0, 2, 2, 65938, %d, 0)`, a.pk, a.renderLocal))
		}
		// The non-local thumbnail at the same version must never count as
		// the render.
		stmts = append(stmts, fmt.Sprintf(`INSERT INTO ZINTERNALRESOURCE (ZASSET, ZRESOURCETYPE, ZDATASTORESUBTYPE, ZVERSION, ZRECIPEID, ZLOCALAVAILABILITY, ZDATALENGTH)
			VALUES (%d, 0, 5, 2, 65737, 0, 0)`, a.pk))
	}
	for i := 0; i < a.videoRows; i++ {
		stmts = append(stmts, fmt.Sprintf(`INSERT INTO ZINTERNALRESOURCE (ZASSET, ZRESOURCETYPE, ZDATASTORESUBTYPE, ZVERSION, ZRECIPEID, ZLOCALAVAILABILITY, ZDATALENGTH)
			VALUES (%d, 3, 18, 0, 0, %d, 0)`, a.pk, a.videoLocal))
	}
	if a.videoRows > 0 {
		// The non-local video derivatives (subtypes 6 and 7) must never
		// count as the video half.
		for _, sub := range []struct{ subtype, recipe int }{{6, 131275}, {7, 131277}} {
			stmts = append(stmts, fmt.Sprintf(`INSERT INTO ZINTERNALRESOURCE (ZASSET, ZRESOURCETYPE, ZDATASTORESUBTYPE, ZVERSION, ZRECIPEID, ZLOCALAVAILABILITY, ZDATALENGTH)
				VALUES (%d, 3, %d, 0, %d, 0, 0)`, a.pk, sub.subtype, sub.recipe))
		}
	}
	return stmts
}

// newLibrary creates an empty library bundle with database/Photos.sqlite
// holding the fixture schema and assets, and returns the bundle path. The
// bundle name contains a space, as the real default does.
func newLibrary(t *testing.T, omit string, assets ...asset) string {
	t.Helper()
	lib := filepath.Join(t.TempDir(), "Photos Library.photoslibrary")
	if err := os.MkdirAll(filepath.Join(lib, "database"), 0o755); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", DatabasePath(lib))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	stmts := fixtureSchema(omit)
	for _, a := range assets {
		stmts = append(stmts, a.inserts()...)
	}
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("exec %q: %v", s, err)
		}
	}
	return lib
}

// writeFile creates a file (and its parent directories) under lib.
func writeFile(t *testing.T, path string, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func originalPath(lib string, a asset) string {
	return filepath.Join(lib, "originals", a.dir(), a.fileName())
}

func renderPath(lib string, a asset, ext string) string {
	return filepath.Join(lib, "resources", "renders", a.dir(), a.uuid+"_1_201_a."+ext)
}

// videoPath is a Live Photo's video half: originals/<dir>/<UUID>_3.mov.
func videoPath(lib string, a asset) string {
	return filepath.Join(lib, "originals", a.dir(), a.uuid+"_3.mov")
}

// plistPath is the adjustment-data plist Photos writes next to a render.
func plistPath(lib string, a asset) string {
	return filepath.Join(lib, "resources", "renders", a.dir(), a.uuid+".plist")
}

func mustOpen(t *testing.T, lib string) *Library {
	t.Helper()
	l, err := Open(context.Background(), lib)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = l.Close() })
	return l
}
