package resolve

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/s3ntin3l8/branchdam-agent/internal/sqliteuri"
)

// CandidateDatabaseURLs returns file: URLs for DaVinci Resolve's local
// SQLite project database for this OS. home/appData are injected
// (rather than read from os.UserHomeDir/os.Getenv here) so this is
// table-testable on any host, including this repo's own Linux dev/CI
// machine, without touching the real filesystem or environment.
//
// The returned URLs use the file: URI scheme with ?mode=ro, matching
// the Open convention in db.go. Each candidate is a path where DaVinci
// Resolve 19 stores its local project cache database on the given
// platform.
//
// On Windows, filepath.Join emits backslashes — but RFC 8089 file:
// URIs require forward slashes, and SQLite's URI parser will reject
// raw backslashes. Each path segment is therefore path-escaped and
// joined with forward slashes via filepath.ToSlash.
func CandidateDatabaseURLs(goos, home, appData string) []string {
	path := candidateDatabasePath(goos, home, appData)
	if path == "" {
		return nil
	}
	return []string{databaseFileURL(goos, path)}
}

// candidateDatabasePath is the single-file local database, or "" when the
// directory it lives under is unknown.
func candidateDatabasePath(goos, home, appData string) string {
	switch goos {
	case "windows":
		if appData == "" {
			return ""
		}
		return filepath.Join(appData, "Blackmagic Design", "DaVinci Resolve", "Support", "Manager", "Cache", "sqlite", "DaVinciResolveDatabase.db")
	case "darwin":
		if home == "" {
			return ""
		}
		return filepath.Join(home, "Library", "Application Support", "Blackmagic Design", "DaVinci Resolve", "Support", "Manager", "Cache", "sqlite", "DaVinciResolveDatabase.db")
	default:
		// Linux and other Unix-like systems. The tray doesn't run on
		// all of these, but the package must compile and be testable
		// everywhere. This path is the documented default for DaVinci
		// Resolve on Linux.
		if home == "" {
			return ""
		}
		return filepath.Join(home, ".local", "share", "DaVinciResolve", "Support", "Manager", "Cache", "sqlite", "DaVinciResolveDatabase.db")
	}
}

// databaseFileURL builds the read-only file: URL for a local database.
func databaseFileURL(goos, path string) string {
	if goos == "windows" {
		return fileURI(path)
	}
	// Only what SQLite reads as URI syntax is escaped: this string is
	// also the input of ScopeID and VirtualNodeUUID, so it must not
	// change for a path that already opened.
	return "file:" + sqliteuri.EscapePath(path) + "?mode=ro"
}

// LibraryDir is Resolve's default local project library for goos, or "" when
// the directory it lives under is unknown. appData is %APPDATA% (Roaming).
// The macOS path is that of Resolve 21.2. The Windows and Linux paths are not
// verified against a real install.
func LibraryDir(goos, home, appData string) string {
	switch goos {
	case "windows":
		if appData == "" {
			return ""
		}
		return filepath.Join(appData, "Blackmagic Design", "DaVinci Resolve", "Support", "Resolve Project Library")
	case "darwin":
		if home == "" {
			return ""
		}
		return filepath.Join(home, "Library", "Application Support", "Blackmagic Design", "DaVinci Resolve", "Resolve Project Library")
	default:
		if home == "" {
			return ""
		}
		return filepath.Join(home, ".local", "share", "DaVinciResolve", "Resolve Project Library")
	}
}

// LocalDatabase is one local Resolve database file.
type LocalDatabase struct {
	URL  string
	Path string
	// Candidate marks the single-file database of CandidateDatabaseURLs.
	Candidate bool
}

// LocalDiscovery is the result of one DiscoverLocalDatabases call.
type LocalDiscovery struct {
	Databases []LocalDatabase
	// Complete reports that the project library exists and was read whole, so
	// a project missing from Databases is not in it. A missing library is not
	// an error, but leaves Complete false.
	Complete bool
	// Err holds what could not be read.
	Err error
}

// projectDBName is the database file of one project in the library.
const projectDBName = "Project.db"

// DiscoverLocalDatabases lists the local Resolve databases without opening
// them: the single-file candidate when it exists, then every project's
// Project.db under <library>/Resolve Projects/Users/*/Projects, nested
// project folders included. Symlinks below Users are not followed.
// localAppData locates the Windows candidate, appData the Windows library.
func DiscoverLocalDatabases(ctx context.Context, goos, home, appData, localAppData string) LocalDiscovery {
	var d LocalDiscovery
	var errs []error
	candidateBase := appData
	if goos == "windows" {
		candidateBase = localAppData
	}
	if path := candidateDatabasePath(goos, home, candidateBase); path != "" {
		switch info, err := os.Stat(path); {
		case err == nil && info.Mode().IsRegular():
			d.Databases = append(d.Databases, LocalDatabase{URL: databaseFileURL(goos, path), Path: path, Candidate: true})
		case err != nil && !errors.Is(err, fs.ErrNotExist):
			errs = append(errs, fmt.Errorf("resolve: stat local database: %w", err))
		}
	}

	lib := LibraryDir(goos, home, appData)
	if lib == "" {
		d.Err = errors.Join(errs...)
		return d
	}
	var walk func(dir string)
	walk = func(dir string) {
		if ctx.Err() != nil {
			return
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			errs = append(errs, fmt.Errorf("resolve: read project library: %w", err))
			return
		}
		for _, e := range entries {
			if e.Name() != projectDBName {
				continue
			}
			// A project folder: never descend into it.
			if e.Type().IsRegular() {
				path := filepath.Join(dir, projectDBName)
				d.Databases = append(d.Databases, LocalDatabase{URL: databaseFileURL(goos, path), Path: path})
			}
			return
		}
		for _, e := range entries {
			if e.IsDir() { // false for a symlink
				walk(filepath.Join(dir, e.Name()))
			}
		}
	}

	usersDir := filepath.Join(lib, "Resolve Projects", "Users")
	users, err := os.ReadDir(usersDir)
	if err != nil {
		// Windows reports listing a file as "path not found", which matches
		// fs.ErrNotExist, so whether the folder is there is asked separately.
		if _, statErr := os.Lstat(usersDir); !errors.Is(err, fs.ErrNotExist) || statErr == nil {
			errs = append(errs, fmt.Errorf("resolve: read project library: %w", err))
		}
		d.Err = errors.Join(errs...)
		return d
	}
	for _, u := range users {
		if !u.IsDir() {
			continue
		}
		projects := filepath.Join(usersDir, u.Name(), "Projects")
		info, err := os.Lstat(projects)
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				errs = append(errs, fmt.Errorf("resolve: read project library: %w", err))
			}
			continue
		}
		if info.IsDir() {
			walk(projects)
		}
	}
	if err := ctx.Err(); err != nil {
		errs = append(errs, fmt.Errorf("resolve: read project library: %w", err))
	}
	d.Complete = len(errs) == 0
	d.Err = errors.Join(errs...)
	return d
}

// DiscoverDefaultLocalDatabases is DiscoverLocalDatabases for this machine.
func DiscoverDefaultLocalDatabases(ctx context.Context) LocalDiscovery {
	home, _ := os.UserHomeDir()
	return DiscoverLocalDatabases(ctx, runtime.GOOS, home, os.Getenv("APPDATA"), os.Getenv("LOCALAPPDATA"))
}

// fileURI builds a file: DSN from an OS-native Windows path. Windows
// paths can contain backslashes (the OS separator) and spaces
// ("Blackmagic Design"). For the URI, backslashes must become forward
// slashes and each segment must be percent-encoded. Leading slashes
// (which indicate an absolute path on Linux hosts and the drive-
// letter separator on Windows) are preserved.
func fileURI(path string) string {
	// Normalize: convert OS-native backslashes to forward slashes.
	// filepath.ToSlash on Linux is a no-op for a path with only
	// backslashes (no '/' to find), so we also do a direct replace
	// on '\\' to handle Windows-style input on a Linux test host.
	slashed := strings.ReplaceAll(path, `\`, "/")
	slashed = filepath.ToSlash(slashed)

	var segments []string
	for _, s := range strings.Split(slashed, "/") {
		if s != "" {
			segments = append(segments, url.PathEscape(s))
		}
	}
	if len(segments) == 0 {
		// Path was all separators (degenerate); emit a syntactically
		// valid root URI.
		return "file:///?"
	}
	prefix := ""
	if strings.HasPrefix(slashed, "/") {
		prefix = "/"
	}
	return "file:" + prefix + strings.Join(segments, "/") + "?mode=ro"
}
