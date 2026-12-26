package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/s3ntin3l8/branchdam-agent/internal/config"
	"github.com/s3ntin3l8/branchdam-agent/internal/resolve"
	runtimeState "github.com/s3ntin3l8/branchdam-agent/internal/runtime"
)

// detectingFixture is a fixture with no databaseUrl and a dblist.conf naming
// one server that cannot be reached.
func detectingFixture(t *testing.T) (f *resolveFixture, list string, server resolve.Server) {
	t.Helper()
	f = newResolveFixture(t)
	f.urls[0] = ""
	f.syncer.databaseURL, f.syncer.detectServer = "", true
	list = filepath.Join(t.TempDir(), "dblist.conf")
	line := "2:Projects:server.invalid:postgres*:hunter2:Projects:QPSQL\n" // pragma: allowlist secret
	if err := os.WriteFile(list, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	f.syncer.serverList = func() resolve.ServerList { return resolve.ReadServerList(list) }
	return f, list, resolve.Server{Host: "server.invalid", Database: "Projects"}
}

// storeServerScope records the listed server as synced by an earlier pass.
func storeServerScope(t *testing.T, f *resolveFixture, server resolve.Server) string {
	t.Helper()
	id := resolve.ScopeID(server.URL())
	if err := f.syncer.saveState(func(st *runtimeState.State) {
		putResolveScope(st, runtimeState.ResolveScope{ScopeID: id, Detected: true})
	}); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestResolveSyncDetectedServerDown(t *testing.T) {
	f, _, server := detectingFixture(t)
	id := storeServerScope(t, f, server)
	_, err := f.syncer.Sync(context.Background())
	if err == nil || !strings.Contains(err.Error(), "server.invalid:5432") || strings.Contains(err.Error(), "hunter2") {
		t.Fatalf("err = %v, want the detected server to have been tried", err)
	}
	assertScopes(t, postedScopes(f.server.take()), f.scope(1), f.scope(2))
	assertScopes(t, f.stored(t), id, f.scope(1), f.scope(2))
}

func TestResolveSyncUnknownServerListRetiresNoServer(t *testing.T) {
	for name, damage := range map[string]func(t *testing.T, list string){
		"missing": func(t *testing.T, list string) {
			if err := os.Remove(list); err != nil {
				t.Fatal(err)
			}
		},
		"empty": func(t *testing.T, list string) {
			if err := os.Truncate(list, 0); err != nil {
				t.Fatal(err)
			}
		},
		"unreadable": func(t *testing.T, list string) {
			if err := os.Remove(list); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(list, 0o700); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f, list, server := detectingFixture(t)
			id := storeServerScope(t, f, server)
			damage(t, list)
			_, err := f.syncer.Sync(context.Background())
			if (err != nil) != (name == "unreadable") {
				t.Fatalf("err = %v", err)
			}
			assertScopes(t, postedScopes(f.server.take()), f.scope(1), f.scope(2))
			assertScopes(t, f.stored(t), id, f.scope(1), f.scope(2))
		})
	}
}

func TestResolveSyncRetiresServerGoneFromList(t *testing.T) {
	for _, includeLocal := range []bool{true, false} {
		f, list, server := detectingFixture(t)
		f.syncer.includeLocal = includeLocal
		id := storeServerScope(t, f, server)
		if err := os.WriteFile(list, []byte("1-Local Database:/x::::DISK\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		var want []string
		if includeLocal {
			want = []string{f.scope(1), f.scope(2)}
		}
		assertScopes(t, postedScopes(f.sync(t)), append(want, id)...)
		assertScopes(t, f.stored(t), want...)
	}
}

func TestResolveSyncDetectionOffIgnoresTheList(t *testing.T) {
	for name, off := range map[string]func(f *resolveFixture){
		"detectServer false": func(f *resolveFixture) { f.syncer.detectServer = false },
		"databaseUrl set": func(f *resolveFixture) {
			f.syncer.databaseURL = "file:" + filepath.Join(f.projects[0], "Project.db")
		},
	} {
		t.Run(name, func(t *testing.T) {
			f, _, server := detectingFixture(t)
			off(f)
			f.syncer.serverList = func() resolve.ServerList {
				t.Fatal("the server list was read")
				return resolve.ServerList{}
			}
			id := storeServerScope(t, f, server)
			// The server is no longer a source, so its scope is retired.
			posts := postedScopes(f.sync(t))
			if len(posts) != 3 || posts[2] != id {
				t.Fatalf("posts = %q, want two databases then the retired server", posts)
			}
		})
	}
}

func TestResolveSyncDetectServerConfig(t *testing.T) {
	off := false
	for name, tc := range map[string]struct {
		db   config.ResolveDBConfig
		want bool
	}{
		"default":         {config.ResolveDBConfig{}, true},
		"off":             {config.ResolveDBConfig{DetectServer: &off}, false},
		"databaseUrl set": {config.ResolveDBConfig{DatabaseURL: "file:/x.db"}, false},
	} {
		cfg := config.Config{Integrations: config.IntegrationsConfig{ResolveDB: tc.db}}
		cfg.Integrations.ResolveDB.Enabled = true
		if _, syncer := buildIntegrationDeps(cfg, nil); syncer.detectServer != tc.want {
			t.Errorf("%s: detectServer = %v", name, syncer.detectServer)
		}
	}
}
