package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/nodeindex"
	"github.com/s3ntin3l8/branchdam-agent/internal/resolve"
	runtimeState "github.com/s3ntin3l8/branchdam-agent/internal/runtime"
	"github.com/s3ntin3l8/branchdam-agent/internal/tray"
)

// discoveryTimeout bounds one Resolve database auto-discovery. Discovery only
// lists local folders, so a few seconds is generous, and the bound keeps a
// library on an unreachable share from hanging a pass.
const discoveryTimeout = 5 * time.Second

// resolveDBSyncer implements tray.IntegrationSyncer over internal/resolve --
// the concrete wiring cmd/branchdam-agent owns, matching luminarSyncer's own
// relationship to internal/luminar.
//
// One pass runs a resolve.Syncer per database: the configured databaseURL
// first, then (includeLocal) every local database, then (detectServer) every
// project server Resolve lists. Each posts its own snapshot under its own
// scope.
//
// It stores PATHS, not open handles: resolve.Open and nodeindex.Load both
// run inside Sync and are released before it returns -- the database may be
// actively written to by DaVinci Resolve, and re-resolving the node index
// per pass means a regenerated index file is picked up without a tray
// restart. A dry run still has the snapshot client: a server that matches
// clips answers it without changing anything.
type resolveDBSyncer struct {
	checker        nodeindex.ContentChecker
	snapshotClient resolve.SnapshotSubmitter
	agentID        string
	databaseURL    string
	includeLocal   bool
	detectServer   bool
	queueDBPath    string
	nodeIndexPath  string
	dryRun         bool
	pathRewrites   []resolve.PathRewrite
	virtualRoot    string
	// timeout bounds each database's own pass, so one slow database does not
	// use up the others' time. The caller's context bounds them all.
	timeout time.Duration
	// discover lists the local databases; nil means this machine's.
	discover func(context.Context) resolve.LocalDiscovery
	// serverList reads Resolve's project server list; nil means this machine's.
	serverList func() resolve.ServerList
	// state holds the runtime state's Resolve fields. loadState refreshes it
	// before each pass and saveState persists each change; both are nil when
	// there is no state file.
	state     runtimeState.State
	loadState func() (runtimeState.State, error)
	saveState func(func(*runtimeState.State)) error
	// hashes: see luminarSyncer.hashes.
	hashes nodeindex.HashCache
	// fastHashes is used instead of hashes when the server matches clips.
	fastHashes resolve.FastHashCache
}

// resolveSource is one database of a pass.
type resolveSource struct {
	url   string
	scope runtimeState.ResolveScope
	// legacy marks the database the legacy membership baseline came from.
	legacy bool
	// project marks a discovered Project.db, the database of one project.
	project bool
}

func (s *resolveDBSyncer) Sync(ctx context.Context) (tray.SyncSummary, error) {
	summary := tray.SyncSummary{DryRun: s.dryRun}
	s.fastHashes.BeginPass()
	if s.loadState != nil {
		if st, err := s.loadState(); err != nil {
			slog.Warn("resolve: could not read runtime state", "err", err)
		} else {
			s.state = st
		}
	}

	var errs []error
	var sources []resolveSource
	known := make(map[string]bool)
	files := make(map[string]bool)
	add := func(url string, scope runtimeState.ResolveScope, legacy, project bool) {
		scope.ScopeID = resolve.ScopeID(url)
		file := resolve.FilePath(url)
		if known[scope.ScopeID] || (file != "" && files[file]) {
			return
		}
		known[scope.ScopeID] = true
		files[file] = true
		sources = append(sources, resolveSource{url: url, scope: scope, legacy: legacy, project: project})
	}
	// An unusable databaseUrl names no scope, so no stored scope can be told
	// apart from the one it was meant to name: retire nothing.
	retireAllowed := true
	if s.databaseURL != "" {
		if err := resolve.CheckDatabaseURL(s.databaseURL); err != nil {
			retireAllowed = false
			errs = append(errs, fmt.Errorf("%s: %w", resolve.StripCredentials(s.databaseURL), err))
		} else {
			add(s.databaseURL, runtimeState.ResolveScope{Configured: true, Path: resolve.FilePath(s.databaseURL)}, true, false)
		}
	}
	var found resolve.LocalDiscovery
	if s.includeLocal {
		discover := s.discover
		if discover == nil {
			discover = resolve.DiscoverDefaultLocalDatabases
		}
		dctx, dcancel := context.WithTimeout(ctx, discoveryTimeout)
		found = discover(dctx)
		dcancel()
		if found.Err != nil {
			errs = append(errs, found.Err)
		}
		for _, db := range found.Databases {
			add(db.URL, runtimeState.ResolveScope{Path: db.Path}, s.databaseURL == "" && db.Candidate, !db.Candidate)
		}
	}
	// Servers go last, so one that hangs cannot use up the local projects' time.
	var listed resolve.ServerList
	detecting := s.detectServer && s.databaseURL == ""
	if detecting {
		serverList := s.serverList
		if serverList == nil {
			serverList = resolve.ReadDefaultServerList
		}
		listed = serverList()
		if listed.Err != nil {
			errs = append(errs, listed.Err)
		}
		for _, server := range listed.Servers {
			add(server.URL(), runtimeState.ResolveScope{Detected: true}, false, false)
		}
	}
	if len(sources) == 0 {
		slog.Info("resolve: no database to sync; set integrations.resolvedb.databaseUrl or includeLocal")
	}
	s.refreshOrigins(sources)

	for _, src := range sources {
		if err := ctx.Err(); err != nil {
			errs = append(errs, fmt.Errorf("resolve: pass stopped before every database was synced: %w", err))
			break
		}
		stats, err := s.syncSource(ctx, src)
		addResolveStats(&summary, stats)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", resolve.StripCredentials(src.url), err))
		}
	}

	for _, scope := range storedResolveScopes(s.state) {
		if s.dryRun || !retireAllowed || ctx.Err() != nil {
			break
		}
		// A scope with no file path may be a server the list speaks for: an
		// unknown list says nothing about it.
		if known[scope.ScopeID] || (scope.Path == "" && detecting && !listed.Complete) || !s.certainlyGone(scope, found) {
			continue
		}
		stats, err := s.retire(ctx, scope.ScopeID)
		addResolveStats(&summary, stats)
		if err != nil {
			name := scope.Path
			if name == "" {
				name = "scope " + scope.ScopeID
			}
			errs = append(errs, fmt.Errorf("%s: %w", name, err))
		}
	}
	return summary, errors.Join(errs...)
}

// certainlyGone reports whether a stored scope that matched no source of this
// pass may be retired: its source was removed from the config, or discovery
// read the whole library and its database is not there. The caller has already
// kept a server scope that an unknown server list might still name.
func (s *resolveDBSyncer) certainlyGone(scope runtimeState.ResolveScope, found resolve.LocalDiscovery) bool {
	// A detected server is gone from a whole list, or detection is off.
	if scope.Detected || !s.includeLocal {
		return true
	}
	if scope.Configured {
		// A configured file inside the library may still be a local source,
		// which only a whole read of the library can tell.
		return found.Complete || libraryRoot(scope.Path) == ""
	}
	if !found.Complete {
		return false
	}
	if scope.Path == "" {
		return true
	}
	// Discovery skips symlinks. A database still reachable is not gone, and
	// neither is one behind a link whose volume may only be unmounted.
	if behindSymlink(scope.Path) {
		return false
	}
	_, err := os.Stat(scope.Path)
	return errors.Is(err, fs.ErrNotExist)
}

// libraryRoot is the "Resolve Projects" folder path lies under, or "".
func libraryRoot(path string) string {
	for dir := filepath.Dir(path); dir != filepath.Dir(dir); dir = filepath.Dir(dir) {
		if filepath.Base(dir) == "Resolve Projects" {
			return dir
		}
	}
	return ""
}

// behindSymlink reports whether path, or a folder between it and the library
// root, is a symlink.
func behindSymlink(path string) bool {
	root := libraryRoot(path)
	for p := path; p != root && p != filepath.Dir(p); p = filepath.Dir(p) {
		if info, err := os.Lstat(p); err == nil && info.Mode()&fs.ModeSymlink != 0 {
			return true
		}
		if root == "" {
			break
		}
	}
	return false
}

func (s *resolveDBSyncer) syncSource(ctx context.Context, src resolveSource) (resolve.Stats, error) {
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()

	db, err := resolve.Open(ctx, src.url)
	if err != nil {
		return resolve.Stats{}, err
	}
	defer func() { _ = db.Close() }()

	fastIdx, fileIdx, contentIdx, closeResolver, err := buildNodeResolver(ctx, s.queueDBPath, s.nodeIndexPath, s.checker, nodeindex.WithHashCache(&s.hashes))
	if err != nil {
		return resolve.Stats{}, err
	}
	defer closeResolver()

	syncer := &resolve.Syncer{
		AllowNoMediaPaths: src.project,
		DB:                db,
		Index:             fastIdx,
		RewrittenIndex:    fileIdx,
		ContentIndex:      contentIdx,
		FastHashes:        &s.fastHashes,
		SnapshotClient:    s.snapshotClient,
		AgentID:           s.agentID,
		DatabaseURL:       src.url,
		DryRun:            s.dryRun,
		PathRewrites:      s.pathRewrites,
		VirtualRoot:       s.virtualRoot,
		OnSuccessfulSnapshot: func(string) error {
			return s.updateState(func(st *runtimeState.State) {
				putResolveScope(st, src.scope)
				if src.legacy {
					st.ResolveEmittedMemberships = nil
					st.ResolveMembershipCapReached = false
				}
			})
		},
	}
	if src.legacy {
		seen := make(map[string]bool)
		for _, m := range s.state.ResolveEmittedMemberships {
			if m.TimelineID != "" && !seen[m.TimelineID] {
				seen[m.TimelineID] = true
				syncer.LegacyTimelineIDs = append(syncer.LegacyTimelineIDs, m.TimelineID)
			}
		}
	}
	return syncer.Sync(ctx)
}

// retire empties a stored scope on the server, then forgets it.
func (s *resolveDBSyncer) retire(ctx context.Context, scopeID string) (resolve.Stats, error) {
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	syncer := &resolve.Syncer{SnapshotClient: s.snapshotClient, AgentID: s.agentID}
	stats, err := syncer.RetireScope(ctx, scopeID)
	if err != nil {
		return stats, err
	}
	slog.Info("resolve: retired a database that is no longer a source", "scopeId", scopeID)
	if err := s.updateState(func(st *runtimeState.State) { dropResolveScope(st, scopeID) }); err != nil {
		slog.Warn("resolve: scope retired but runtime state save failed", "scopeId", scopeID, "err", err)
	}
	return stats, nil
}

// refreshOrigins records where each already stored scope comes from now, so a
// later retirement is judged by it even if no snapshot succeeds meanwhile.
func (s *resolveDBSyncer) refreshOrigins(sources []resolveSource) {
	if s.dryRun {
		return
	}
	stored := storedResolveScopes(s.state)
	var changed []runtimeState.ResolveScope
	for _, src := range sources {
		for _, scope := range stored {
			if scope.ScopeID == src.scope.ScopeID && scope != src.scope {
				changed = append(changed, src.scope)
			}
		}
	}
	if len(changed) == 0 {
		return
	}
	if err := s.updateState(func(st *runtimeState.State) {
		for _, scope := range changed {
			putResolveScope(st, scope)
		}
	}); err != nil {
		slog.Warn("resolve: runtime state save failed", "err", err)
	}
}

// updateState applies change to the in-memory state and to the state file.
func (s *resolveDBSyncer) updateState(change func(*runtimeState.State)) error {
	change(&s.state)
	if s.saveState == nil {
		return nil
	}
	return s.saveState(change)
}

func addResolveStats(summary *tray.SyncSummary, stats resolve.Stats) {
	summary.PairsFound += stats.ClipsFound
	summary.Emitted += stats.Emitted
	// Source-less members still reach the server to protect an existing
	// edge; the Resolve UI labels this count "unresolved", not "skipped".
	summary.Skipped += stats.Unresolved + stats.NoRewrite
	summary.Unidentified += stats.Unresolved + stats.NoRewrite
	// Reviewed edges remain intact but need operator attention.
	// Surface them in the tray's existing error count.
	summary.Errors += stats.ReviewedConflicts
	summary.VirtualNodes += stats.VirtualNodes
	summary.EdgesAttached += stats.EdgesAttached
	summary.Removed += stats.Removed
	summary.FileMissing += stats.FileMissing
	summary.FilmsLinked += stats.FilmsLinked
}

// storedResolveScopes is st's scope list, including a resolveScopeId written
// by a version that kept only that one (its origin is unknown).
func storedResolveScopes(st runtimeState.State) []runtimeState.ResolveScope {
	scopes := slices.Clone(st.ResolveScopes)
	if st.ResolveScopeID != "" && !slices.ContainsFunc(scopes, func(s runtimeState.ResolveScope) bool { return s.ScopeID == st.ResolveScopeID }) {
		scopes = append(scopes, runtimeState.ResolveScope{ScopeID: st.ResolveScopeID})
	}
	return scopes
}

// putResolveScope adds or replaces scope. resolveScopeId follows the
// configured database, else stays on a scope that is still listed.
func putResolveScope(st *runtimeState.State, scope runtimeState.ResolveScope) {
	scopes := storedResolveScopes(*st)
	if i := slices.IndexFunc(scopes, func(s runtimeState.ResolveScope) bool { return s.ScopeID == scope.ScopeID }); i >= 0 {
		scopes[i] = scope
	} else {
		scopes = append(scopes, scope)
	}
	st.ResolveScopes = scopes
	if scope.Configured || st.ResolveScopeID == "" {
		st.ResolveScopeID = scope.ScopeID
	}
}

func dropResolveScope(st *runtimeState.State, scopeID string) {
	st.ResolveScopes = slices.DeleteFunc(storedResolveScopes(*st), func(s runtimeState.ResolveScope) bool { return s.ScopeID == scopeID })
	if st.ResolveScopeID == scopeID {
		st.ResolveScopeID = ""
		if len(st.ResolveScopes) > 0 {
			st.ResolveScopeID = st.ResolveScopes[0].ScopeID
		}
	}
}

// wireResolveSyncer connects the resolve DB syncer to the runtime state
// file. Called once at startup after buildIntegrationDeps, and again on
// every settings reload (settings.go) so a rebuilt resolveDBSyncer gets the
// same wiring.
func wireResolveSyncer(_ *tray.Runner, syncer *resolveDBSyncer) {
	runtimePath, pathErr := runtimeState.Path()
	if pathErr != nil {
		slog.Warn("could not resolve runtime state path; resolve database scopes will not be persisted this session", "err", pathErr)
		return
	}
	syncer.loadState = func() (runtimeState.State, error) {
		runtimeStateWriteMu.Lock()
		defer runtimeStateWriteMu.Unlock()
		return runtimeState.Load(runtimePath)
	}
	syncer.saveState = wireResolveStateWriter(runtimePath)
}

func wireResolveStateWriter(runtimePath string) func(func(*runtimeState.State)) error {
	return func(change func(*runtimeState.State)) error {
		runtimeStateWriteMu.Lock()
		defer runtimeStateWriteMu.Unlock()
		st, err := runtimeState.Load(runtimePath)
		if err != nil {
			return err
		}
		change(&st)
		return runtimeState.Save(runtimePath, st)
	}
}
