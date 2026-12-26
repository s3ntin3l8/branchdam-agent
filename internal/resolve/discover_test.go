package resolve

import (
	"context"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	_ "modernc.org/sqlite"
)

func TestCandidateDatabaseURLsWindows(t *testing.T) {
	appData := t.TempDir()
	urls := CandidateDatabaseURLs("windows", "", appData)
	if len(urls) != 1 {
		t.Fatalf("expected 1 candidate, got %d", len(urls))
	}
	// The DSN must percent-encode spaces in path segments so the
	// resulting file: URI is RFC 8089-compliant (and valid input
	// to SQLite's URI parser). On Linux TempDir returns a path
	// without backslashes, so the conversion is a no-op.
	want := "file:" + filepath.ToSlash(filepath.Join(appData, "Blackmagic Design", "DaVinci Resolve", "Support", "Manager", "Cache", "sqlite", "DaVinciResolveDatabase.db"))
	want = strings.ReplaceAll(want, "Blackmagic Design", "Blackmagic%20Design")
	want = strings.ReplaceAll(want, "DaVinci Resolve", "DaVinci%20Resolve")
	want += "?mode=ro"
	if urls[0] != want {
		t.Errorf("got %q, want %q", urls[0], want)
	}
}

// TestCandidateDatabaseURLsWindowsEscapesPath verifies the DSN is
// RFC 8089-compliant on Windows: backslashes are converted to forward
// slashes and path segments containing spaces (e.g. "Blackmagic Design")
// are percent-encoded. Raw backslashes produce a DSN SQLite's URI
// parser rejects.
func TestCandidateDatabaseURLsWindowsEscapesPath(t *testing.T) {
	const appData = `C:\Users\Alice\AppData\Roaming`
	urls := CandidateDatabaseURLs("windows", "", appData)
	if len(urls) != 1 {
		t.Fatalf("expected 1 candidate, got %d", len(urls))
	}
	got := urls[0]
	want := "file:" + url.PathEscape("C:") + "/" + url.PathEscape("Users") + "/" + url.PathEscape("Alice") + "/" + url.PathEscape("AppData") + "/" + url.PathEscape("Roaming") + "/Blackmagic%20Design/DaVinci%20Resolve/Support/Manager/Cache/sqlite/DaVinciResolveDatabase.db?mode=ro"
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	if strings.Contains(got, `\`) {
		t.Errorf("DSN contains raw backslashes, invalid for file: URI: %q", got)
	}
}

func TestCandidateDatabaseURLsWindowsNoLocalAppData(t *testing.T) {
	urls := CandidateDatabaseURLs("windows", "", "")
	if urls != nil {
		t.Errorf("expected nil for empty LOCALAPPDATA, got %v", urls)
	}
}

func TestCandidateDatabaseURLsDarwin(t *testing.T) {
	home := "/Users/alice"
	urls := CandidateDatabaseURLs("darwin", home, "")
	if len(urls) != 1 {
		t.Fatalf("expected 1 candidate, got %d", len(urls))
	}
	want := "file:" + filepath.Join(home, "Library", "Application Support", "Blackmagic Design", "DaVinci Resolve", "Support", "Manager", "Cache", "sqlite", "DaVinciResolveDatabase.db") + "?mode=ro"
	if urls[0] != want {
		t.Errorf("got %q, want %q", urls[0], want)
	}
}

func TestCandidateDatabaseURLsDarwinEmptyHome(t *testing.T) {
	urls := CandidateDatabaseURLs("darwin", "", "")
	if urls != nil {
		t.Errorf("expected nil for empty home, got %v", urls)
	}
}

func TestCandidateDatabaseURLsLinux(t *testing.T) {
	home := "/home/bob"
	urls := CandidateDatabaseURLs("linux", home, "")
	if len(urls) != 1 {
		t.Fatalf("expected 1 candidate, got %d", len(urls))
	}
	want := "file:" + filepath.Join(home, ".local", "share", "DaVinciResolve", "Support", "Manager", "Cache", "sqlite", "DaVinciResolveDatabase.db") + "?mode=ro"
	if urls[0] != want {
		t.Errorf("got %q, want %q", urls[0], want)
	}
}

func TestCandidateDatabaseURLsLinuxEmptyHome(t *testing.T) {
	urls := CandidateDatabaseURLs("linux", "", "")
	if urls != nil {
		t.Errorf("expected nil for empty home, got %v", urls)
	}
}

func TestCandidateDatabaseURLsUnsupported(t *testing.T) {
	urls := CandidateDatabaseURLs("plan9", "/usr/local", "")
	// plan9 falls into the default branch — should return a Linux-style path.
	if len(urls) != 1 {
		t.Fatalf("expected 1 candidate for plan9 (default branch), got %d", len(urls))
	}
}

// A home directory holding '%', '#' or spaces must still open, and the URL
// must keep its old form (it feeds ScopeID) for everything SQLite does not
// read as URI syntax.
func TestCandidateDatabaseURLsOpenEscapedHome(t *testing.T) {
	home := filepath.Join(t.TempDir(), "O'Brien %20 #1")
	urls := CandidateDatabaseURLs("linux", home, "")
	dir := filepath.Join(home, ".local", "share", "DaVinciResolve", "Support", "Manager", "Cache", "sqlite")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	plain := filepath.Join(t.TempDir(), "plain.db")
	db, err := openTestDB(plain)
	if err != nil {
		t.Fatalf("create test db: %v", err)
	}
	_ = db.Close()
	if err := os.Rename(plain, filepath.Join(dir, "DaVinciResolveDatabase.db")); err != nil {
		t.Fatal(err)
	}
	found := DiscoverLocalDatabases(context.Background(), "linux", home, "", "")
	if len(found.Databases) != 1 || found.Databases[0].URL != urls[0] || !found.Databases[0].Candidate {
		t.Fatalf("DiscoverLocalDatabases = %+v; want the candidate %q", found, urls[0])
	}
	opened, err := Open(context.Background(), urls[0])
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	_ = opened.Close()
	got := urls[0]
	if !strings.Contains(got, "O'Brien %2520 %231") {
		t.Errorf("unexpected escaping in %q", got)
	}
}

func writeFile(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestDiscoverLocalDatabasesWalksProjectLibrary(t *testing.T) {
	for _, goos := range []string{"darwin", "linux", "windows"} {
		t.Run(goos, func(t *testing.T) {
			root := t.TempDir()
			users := filepath.Join(LibraryDir(goos, root, root), "Resolve Projects", "Users")
			flat := filepath.Join(users, "guest", "Projects", "Trip #1", projectDBName)
			nested := filepath.Join(users, "guest", "Projects", "2026", "Client", "Cut", projectDBName)
			other := filepath.Join(users, "anna", "Projects", "Solo", projectDBName)
			for _, p := range []string{flat, nested, other} {
				writeFile(t, p)
			}
			// Below a project folder, and behind a symlink: neither is listed.
			writeFile(t, filepath.Join(users, "guest", "Projects", "Trip #1", "backup", projectDBName))
			outside := t.TempDir()
			writeFile(t, filepath.Join(outside, projectDBName))
			if err := os.Symlink(outside, filepath.Join(users, "guest", "Projects", "linked")); err != nil {
				t.Logf("no symlinks here: %v", err)
			}

			found := DiscoverLocalDatabases(context.Background(), goos, root, root, root)
			if found.Err != nil || !found.Complete {
				t.Fatalf("discovery = %+v", found)
			}
			var paths []string
			for _, db := range found.Databases {
				paths = append(paths, db.Path)
				if db.URL != databaseFileURL(goos, db.Path) || db.Candidate {
					t.Errorf("database = %+v", db)
				}
			}
			want := []string{other, nested, flat}
			if !slices.Equal(paths, want) {
				t.Errorf("paths = %q, want %q", paths, want)
			}
		})
	}
}

func TestDiscoverLocalDatabasesIncomplete(t *testing.T) {
	home := t.TempDir()
	if found := DiscoverLocalDatabases(context.Background(), "darwin", home, "", ""); found.Complete || found.Err != nil {
		t.Errorf("missing library = %+v, want incomplete without an error", found)
	}
	// A file where the Users folder belongs cannot be listed, whoever runs
	// the test.
	writeFile(t, filepath.Join(LibraryDir("darwin", home, ""), "Resolve Projects", "Users"))
	if found := DiscoverLocalDatabases(context.Background(), "darwin", home, "", ""); found.Complete || found.Err == nil {
		t.Errorf("unreadable library = %+v, want incomplete with an error", found)
	}
}

func TestParseURLErrorHidesPassword(t *testing.T) {
	_, err := Open(context.Background(), "postgres://u:hunter2@host:notaport/db")
	if err == nil || strings.Contains(err.Error(), "hunter2") {
		t.Fatalf("err = %v", err)
	}
}
