package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
	"github.com/s3ntin3l8/branchdam-agent/internal/config"
	"github.com/s3ntin3l8/branchdam-agent/internal/resolve"
	runtimeState "github.com/s3ntin3l8/branchdam-agent/internal/runtime"
	"github.com/s3ntin3l8/branchdam-agent/internal/sqliteuri"
)

// snapshotServer is a branchDAM stand-in that records posted snapshots.
type snapshotServer struct {
	mu    sync.Mutex
	posts []branchdam.ResolveSnapshot
}

func (s *snapshotServer) take() []branchdam.ResolveSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	posts := s.posts
	s.posts = nil
	return posts
}

func newSnapshotServer(t *testing.T) (*snapshotServer, *branchdam.Client) {
	t.Helper()
	rec := &snapshotServer{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/agent/resolve-snapshot" {
			http.NotFound(w, r)
			return
		}
		var snapshot branchdam.ResolveSnapshot
		if err := json.NewDecoder(r.Body).Decode(&snapshot); err != nil {
			t.Errorf("decode snapshot: %v", err)
		}
		rec.mu.Lock()
		rec.posts = append(rec.posts, snapshot)
		rec.mu.Unlock()
		_ = json.NewEncoder(w).Encode(branchdam.ResolveSnapshotResponse{})
	}))
	t.Cleanup(srv.Close)
	return rec, branchdam.New(srv.URL, "test-key")
}

type resolveFixture struct {
	syncer   *resolveDBSyncer
	server   *snapshotServer
	home     string
	projects []string // project folders
	urls     []string // configured, then one per project
}

// newResolveFixture is a syncer with a configured database, two discovered
// project databases and a persisted runtime state.
func newResolveFixture(t *testing.T) *resolveFixture {
	t.Helper()
	server, client := newSnapshotServer(t)
	f := &resolveFixture{server: server, home: t.TempDir()}
	build := func() string {
		return buildTestResolveDB(t, "tl-1", "seq-1", "trk-1", "item-1", `D:\Videos\clip1.mp4`)
	}
	f.urls = []string{"file:" + build() + "?mode=ro"}
	users := filepath.Join(resolve.LibraryDir("darwin", f.home, ""), "Resolve Projects", "Users")
	for _, name := range []string{"Alpha", "Beta"} {
		dir := filepath.Join(users, "guest", "Projects", name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(build(), filepath.Join(dir, "Project.db")); err != nil {
			t.Fatal(err)
		}
		f.projects = append(f.projects, dir)
	}
	for _, db := range f.discover(context.Background()).Databases {
		f.urls = append(f.urls, db.URL)
	}
	statePath := filepath.Join(t.TempDir(), "runtime.json")
	f.syncer = &resolveDBSyncer{
		snapshotClient: client, agentID: "agent-a", databaseURL: f.urls[0], includeLocal: true,
		virtualRoot: "/virtual/resolve", timeout: 5 * time.Second, discover: f.discover,
		loadState: func() (runtimeState.State, error) { return runtimeState.Load(statePath) },
		saveState: wireResolveStateWriter(statePath),
	}
	return f
}

func (f *resolveFixture) discover(ctx context.Context) resolve.LocalDiscovery {
	return resolve.DiscoverLocalDatabases(ctx, "darwin", f.home, "", "")
}

func (f *resolveFixture) stored(t *testing.T) []string {
	t.Helper()
	st, err := f.syncer.loadState()
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, s := range storedResolveScopes(st) {
		ids = append(ids, s.ScopeID)
	}
	return ids
}

func postedScopes(posts []branchdam.ResolveSnapshot) []string {
	var ids []string
	for _, p := range posts {
		ids = append(ids, p.ScopeID)
	}
	return ids
}

func (f *resolveFixture) scope(i int) string { return resolve.ScopeID(f.urls[i]) }

func (f *resolveFixture) sync(t *testing.T) []branchdam.ResolveSnapshot {
	t.Helper()
	if _, err := f.syncer.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	return f.server.take()
}

func assertScopes(t *testing.T, got []string, want ...string) {
	t.Helper()
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("scopes = %q, want %q", got, want)
	}
}

func TestResolveSyncPostsOneSnapshotPerDatabase(t *testing.T) {
	f := newResolveFixture(t)
	assertScopes(t, postedScopes(f.sync(t)), f.scope(0), f.scope(1), f.scope(2))
	if f.scope(0) == f.scope(1) || f.scope(1) == f.scope(2) {
		t.Fatal("scopes are not distinct")
	}
	assertScopes(t, f.stored(t), f.scope(0), f.scope(1), f.scope(2))
}

func TestResolveSyncCorruptDatabaseFailsAlone(t *testing.T) {
	f := newResolveFixture(t)
	f.sync(t)
	if err := os.WriteFile(filepath.Join(f.projects[0], "Project.db"), []byte("not a database"), 0o600); err != nil {
		t.Fatal(err)
	}
	summary, err := f.syncer.Sync(context.Background())
	if err == nil || !strings.Contains(err.Error(), resolve.StripCredentials(f.urls[1])) {
		t.Fatalf("err = %v, want it to name %s", err, f.urls[1])
	}
	if summary.PairsFound != 2 {
		t.Errorf("PairsFound = %d, want the sum of both good databases", summary.PairsFound)
	}
	assertScopes(t, postedScopes(f.server.take()), f.scope(0), f.scope(2))
	assertScopes(t, f.stored(t), f.scope(0), f.scope(1), f.scope(2))
}

func TestResolveSyncRetiresDeletedProjectOnce(t *testing.T) {
	f := newResolveFixture(t)
	f.sync(t)
	if err := os.RemoveAll(f.projects[0]); err != nil {
		t.Fatal(err)
	}
	posts := f.sync(t)
	assertScopes(t, postedScopes(posts), f.scope(0), f.scope(2), f.scope(1))
	if p := posts[2]; p.Timelines == nil || len(p.Timelines) != 0 || p.Memberships == nil || len(p.Memberships) != 0 {
		t.Fatalf("retirement snapshot = %+v, want empty arrays", p)
	}
	assertScopes(t, postedScopes(f.sync(t)), f.scope(0), f.scope(2))
	assertScopes(t, f.stored(t), f.scope(0), f.scope(2))
}

func TestResolveSyncUnreadableLibraryRetiresNothing(t *testing.T) {
	f := newResolveFixture(t)
	f.sync(t)
	users := filepath.Dir(filepath.Dir(filepath.Dir(f.projects[0])))
	if err := os.Rename(users, users+".gone"); err != nil {
		t.Fatal(err)
	}
	// Missing: not an error, still no proof that a project is gone.
	assertScopes(t, postedScopes(f.sync(t)), f.scope(0))
	// Unreadable: a file where the folder belongs cannot be listed.
	if err := os.WriteFile(users, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := f.syncer.Sync(context.Background()); err == nil {
		t.Fatal("expected the unreadable library to be reported")
	}
	assertScopes(t, postedScopes(f.server.take()), f.scope(0))
	assertScopes(t, f.stored(t), f.scope(0), f.scope(1), f.scope(2))
}

func TestResolveSyncRetiresSourcesRemovedFromConfig(t *testing.T) {
	f := newResolveFixture(t)
	f.sync(t)
	f.syncer.includeLocal = false
	assertScopes(t, postedScopes(f.sync(t)), f.scope(0), f.scope(1), f.scope(2))
	assertScopes(t, f.stored(t), f.scope(0))
}

func TestResolveSyncDryRunChangesNothing(t *testing.T) {
	f := newResolveFixture(t)
	f.sync(t)
	f.syncer.dryRun, f.syncer.snapshotClient, f.syncer.includeLocal = true, nil, false
	assertScopes(t, postedScopes(f.sync(t)))
	assertScopes(t, f.stored(t), f.scope(0), f.scope(1), f.scope(2))
}

// A state file written by an older version holds only resolveScopeId.
func TestResolveSyncLegacyStateScope(t *testing.T) {
	const gone = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	legacy := func(t *testing.T, scopeID string) *resolveFixture {
		f := newResolveFixture(t)
		path := filepath.Join(t.TempDir(), "runtime.json")
		if err := os.WriteFile(path, []byte(`{"resolveScopeId":"`+scopeID+`"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		f.syncer.loadState = func() (runtimeState.State, error) { return runtimeState.Load(path) }
		f.syncer.saveState = wireResolveStateWriter(path)
		return f
	}

	t.Run("still a source", func(t *testing.T) {
		f := legacy(t, "")
		// Rewrite the old state file to name the configured database.
		if err := f.syncer.saveState(func(st *runtimeState.State) { st.ResolveScopeID = f.scope(0) }); err != nil {
			t.Fatal(err)
		}
		assertScopes(t, postedScopes(f.sync(t)), f.scope(0), f.scope(1), f.scope(2))
		assertScopes(t, f.stored(t), f.scope(0), f.scope(1), f.scope(2))
	})
	t.Run("retired once the library was read whole", func(t *testing.T) {
		f := legacy(t, gone)
		assertScopes(t, postedScopes(f.sync(t)), f.scope(0), f.scope(1), f.scope(2), gone)
		assertScopes(t, f.stored(t), f.scope(0), f.scope(1), f.scope(2))
		st, err := f.syncer.loadState()
		if err != nil || st.ResolveScopeID != f.scope(0) {
			t.Fatalf("resolveScopeId = %q, %v; want the configured database", st.ResolveScopeID, err)
		}
	})
	t.Run("kept while the library is missing", func(t *testing.T) {
		f := legacy(t, gone)
		f.home = t.TempDir()
		assertScopes(t, postedScopes(f.sync(t)), f.scope(0))
		assertScopes(t, f.stored(t), gone, f.scope(0))
	})
}

func TestResolveSyncConfiguredURLAloneByDefault(t *testing.T) {
	cfg := config.Config{Integrations: config.IntegrationsConfig{ResolveDB: config.ResolveDBConfig{
		Enabled: true, DatabaseURL: "file:/nonexistent.db",
	}}}
	deps, syncer := buildIntegrationDeps(cfg, nil)
	if len(deps) == 0 || syncer == nil || syncer.includeLocal {
		t.Fatalf("syncer = %+v, want includeLocal off", syncer)
	}
	on := true
	cfg.Integrations.ResolveDB.IncludeLocal = &on
	if _, syncer = buildIntegrationDeps(cfg, nil); !syncer.includeLocal {
		t.Fatal("includeLocal: true was ignored")
	}
	cfg.Integrations.ResolveDB = config.ResolveDBConfig{Enabled: true}
	if _, syncer = buildIntegrationDeps(cfg, nil); !syncer.includeLocal {
		t.Fatal("includeLocal is not the default without a databaseUrl")
	}

	f := newResolveFixture(t)
	f.syncer.includeLocal = false
	f.syncer.discover = func(context.Context) resolve.LocalDiscovery {
		t.Fatal("discovery ran")
		return resolve.LocalDiscovery{}
	}
	assertScopes(t, postedScopes(f.sync(t)), f.scope(0))
}

func TestResolveSyncUnusableURLRetiresNothing(t *testing.T) {
	for _, url := range []string{
		"postgres://u:${RESOLVE_PW}@host/db",
		"${RESOLVE_URL}",
		"host=h user=u password=hunter2 dbname=d", // pragma: allowlist secret
	} {
		f := newResolveFixture(t)
		f.sync(t)
		f.syncer.databaseURL = url
		_, err := f.syncer.Sync(context.Background())
		if err == nil || strings.Contains(err.Error(), "hunter2") {
			t.Fatalf("%q: err = %v", url, err)
		}
		assertScopes(t, postedScopes(f.server.take()), f.scope(1), f.scope(2))
		assertScopes(t, f.stored(t), f.scope(0), f.scope(1), f.scope(2))
	}
}

func TestResolveSyncKeepsProjectBehindDanglingSymlink(t *testing.T) {
	f := newResolveFixture(t)
	f.sync(t)
	moved := filepath.Join(t.TempDir(), "moved")
	if err := os.Rename(f.projects[0], moved); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(moved, f.projects[0]); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}
	// The volume holding the project is unmounted.
	if err := os.RemoveAll(moved); err != nil {
		t.Fatal(err)
	}
	assertScopes(t, postedScopes(f.sync(t)), f.scope(0), f.scope(2))
	assertScopes(t, f.stored(t), f.scope(0), f.scope(1), f.scope(2))
}

func TestResolveSyncConfiguredProjectSyncsOnce(t *testing.T) {
	f := newResolveFixture(t)
	path := filepath.Join(f.projects[0], "Project.db")
	// Spelled unlike the discovered URL of the same file.
	configured, err := sqliteuri.File(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	f.syncer.databaseURL = configured
	if got := f.sync(t); len(got) != 2 {
		t.Fatalf("posts = %q, want one per database", postedScopes(got))
	}
	// Cleared while the library cannot be read: the file may still be local.
	f.syncer.databaseURL = ""
	f.home = t.TempDir()
	assertScopes(t, postedScopes(f.sync(t)))
}

// execProject runs a statement against project i's database.
func (f *resolveFixture) execProject(t *testing.T, i int, stmt string) {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(f.projects[i], "Project.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.ExecContext(context.Background(), stmt); err != nil {
		t.Fatal(err)
	}
}

func TestResolveSyncProjectWithoutMediaPathsPostsEmptySnapshot(t *testing.T) {
	f := newResolveFixture(t)
	f.syncer.databaseURL = ""
	f.sync(t)
	f.execProject(t, 0, `UPDATE "Sm2TiItem" SET "MediaFilePath" = ''`)
	posts := f.sync(t)
	assertScopes(t, postedScopes(posts), f.scope(1), f.scope(2))
	if p := posts[0]; p.Memberships == nil || len(p.Memberships) != 0 || len(p.Timelines) != 0 {
		t.Fatalf("snapshot = %+v, want no timelines or memberships", p)
	}
}

func TestResolveSyncProjectQueryFailurePostsNothing(t *testing.T) {
	f := newResolveFixture(t)
	f.syncer.databaseURL = ""
	f.execProject(t, 0, `UPDATE "Sm2TiItem" SET "MediaFilePath" = ''`)
	// Passes the schema check, then fails while the rows are read.
	f.execProject(t, 0, `UPDATE "Sm2Timeline" SET "Name" = NULL`)
	_, err := f.syncer.Sync(context.Background())
	if err == nil || !strings.Contains(err.Error(), "scan timeline row") {
		t.Fatalf("err = %v, want the query failure", err)
	}
	assertScopes(t, postedScopes(f.server.take()), f.scope(2))
	assertScopes(t, f.stored(t), f.scope(2))
}

func TestResolveSyncConfiguredDatabaseWithoutMediaPathsFails(t *testing.T) {
	f := newResolveFixture(t)
	f.syncer.includeLocal = false
	configured, err := sqliteuri.File(filepath.Join(f.projects[0], "Project.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	f.syncer.databaseURL = configured
	f.execProject(t, 0, `UPDATE "Sm2TiItem" SET "MediaFilePath" = ''`)
	_, err = f.syncer.Sync(context.Background())
	if err == nil || !strings.Contains(err.Error(), "likely a schema mismatch") {
		t.Fatalf("err = %v, want a schema mismatch", err)
	}
	assertScopes(t, postedScopes(f.server.take()))
}
