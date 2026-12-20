package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/applephotos"
	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
	"github.com/s3ntin3l8/branchdam-agent/internal/config"
	"github.com/s3ntin3l8/branchdam-agent/internal/hashing"
	"github.com/s3ntin3l8/branchdam-agent/internal/queue"
	"github.com/s3ntin3l8/branchdam-agent/internal/tray"
)

// TestRegistryCompleteness is the single highest-value test in this file:
// it ranges tray.Integrations() (the presentation registry) and asserts
// every entry has a matching integrationBuilders (the execution registry)
// entry, in the same order, by ID. Without this, adding lrcat (#47) or
// applephotos (#46) to one registry and forgetting the other renders a
// dead menu item (or, worse, a syncer nothing ever surfaces) instead of
// failing a test.
func TestRegistryCompleteness(t *testing.T) {
	descriptors := tray.Integrations()
	if len(descriptors) != len(integrationBuilders) {
		t.Fatalf("tray.Integrations() has %d entries, integrationBuilders has %d -- they must be in bijection", len(descriptors), len(integrationBuilders))
	}
	for i, d := range descriptors {
		b := integrationBuilders[i]
		if d.ID != b.ID {
			t.Errorf("index %d: tray.Integrations()[%d].ID = %q, integrationBuilders[%d].ID = %q -- registries must list IDs in the same order", i, i, d.ID, i, b.ID)
		}
		if d.Title != b.Title {
			t.Errorf("index %d: tray.Integrations()[%d].Title = %q, integrationBuilders[%d].Title = %q -- must match exactly (the Settings/dialog wiring uses IntegrationBuilder.Title for dialog titles and error messages)", i, i, d.Title, i, b.Title)
		}
		if b.Ready == nil || b.New == nil || b.Interval == nil || b.Current == nil || b.Apply == nil {
			t.Errorf("integrationBuilders[%d] (%q) is missing Ready/New/Interval/Current/Apply", i, b.ID)
		}
	}
}

func TestBuildIntegrationDepsLuminarReadiness(t *testing.T) {
	client := branchdam.New("http://localhost:8080", "0123456789abcdef0123456789abcdef")

	cases := []struct {
		name string
		cfg  config.IntegrationsConfig
		want bool
	}{
		{"disabled", config.IntegrationsConfig{}, false},
		{
			"enabled but no catalogPath",
			config.IntegrationsConfig{Luminar: config.CatalogSyncConfig{Enabled: true}},
			false,
		},
		{
			"enabled, dry run, no node index -- still ready (dry run needs no index)",
			config.IntegrationsConfig{Luminar: config.CatalogSyncConfig{Enabled: true, CatalogPath: "/c.db", DryRun: true}},
			true,
		},
		{
			"enabled, live, no node index -- ready",
			config.IntegrationsConfig{Luminar: config.CatalogSyncConfig{Enabled: true, CatalogPath: "/c.db", DryRun: false}},
			true,
		},
		{
			"enabled, live, with node index -- ready",
			config.IntegrationsConfig{
				NodeIndexPath: "/n.json",
				Luminar:       config.CatalogSyncConfig{Enabled: true, CatalogPath: "/c.db", DryRun: false},
			},
			true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			deps, _ := buildIntegrationDeps(config.Config{Integrations: tc.cfg}, client)
			_, got := deps[tray.IntegrationLuminar]
			if got != tc.want {
				t.Errorf("registered = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestBuildIntegrationDepsResolveReadiness(t *testing.T) {
	client := branchdam.New("http://localhost:8080", "0123456789abcdef0123456789abcdef")

	cases := []struct {
		name string
		cfg  config.IntegrationsConfig
		want bool
	}{
		{"disabled", config.IntegrationsConfig{}, false},
		{
			"enabled, explicit databaseUrl, live, no node index -- ready",
			config.IntegrationsConfig{ResolveDB: config.ResolveDBConfig{Enabled: true, DatabaseURL: "file:/db?mode=ro", DryRun: false}},
			true,
		},
		{
			"enabled, auto-detect, live, no node index -- ready",
			config.IntegrationsConfig{ResolveDB: config.ResolveDBConfig{Enabled: true, DryRun: false}},
			true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			deps, _ := buildIntegrationDeps(config.Config{Integrations: tc.cfg}, client)
			_, got := deps[tray.IntegrationResolveDB]
			if got != tc.want {
				t.Errorf("registered = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestLuminarSyncerQueueAndContentHashWithoutNodeIndex(t *testing.T) {
	dir := t.TempDir()
	mountDir := filepath.Join(dir, "masters")
	if err := os.MkdirAll(mountDir, 0o755); err != nil {
		t.Fatal(err)
	}
	editPath := filepath.Join(mountDir, "DSC_0001_upscale.jpg")
	if err := os.WriteFile(editPath, []byte("luminar exported jpg bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(editPath)
	if err != nil {
		t.Fatal(err)
	}
	editHash, err := hashing.FullHash(f)
	_ = f.Close()
	if err != nil {
		t.Fatal(err)
	}

	// Build a minimal Luminar catalog mounted at mountDir.
	catalogPath := filepath.Join(dir, "catalog.db")
	db, err := sql.Open("sqlite", "file:"+catalogPath)
	if err != nil {
		t.Fatal(err)
	}
	mountJSON, _ := json.Marshal(struct {
		Mount string `json:"kMountPointSerializationKey"`
	}{Mount: mountDir})
	for _, stmt := range []string{
		`CREATE TABLE volumes (_id_int_64 INTEGER PRIMARY KEY, marked_to_delete_bool INTEGER NOT NULL DEFAULT 0, guid_wide_ch TEXT NOT NULL DEFAULT '', info_wide_ch TEXT NOT NULL DEFAULT '')`,
		`CREATE TABLE paths (_id_int_64 INTEGER PRIMARY KEY, marked_to_delete_bool INTEGER NOT NULL DEFAULT 0, volume_id_int_64 INTEGER NOT NULL, path_wide_ch TEXT NOT NULL)`,
		`CREATE TABLE images (_id_int_64 INTEGER PRIMARY KEY, guid_wide_ch TEXT NOT NULL UNIQUE, path_wide_ch TEXT NOT NULL, creation_date_int_64 INTEGER NOT NULL DEFAULT 0, marked_to_delete_bool INTEGER NOT NULL DEFAULT 0, deleted_at_int_64 INTEGER NOT NULL DEFAULT 0)`,
		`CREATE TABLE paths_images (_key_id_int_64 INTEGER NOT NULL, _val_id_int_64 INTEGER NOT NULL, PRIMARY KEY (_key_id_int_64, _val_id_int_64))`,
		`CREATE TABLE image_user_attributes (_id_int_64 INTEGER PRIMARY KEY, _out_id_int_64 INTEGER NOT NULL UNIQUE, trash_bool INTEGER NOT NULL DEFAULT 0, marker INTEGER NOT NULL DEFAULT 0, color INTEGER NOT NULL DEFAULT 0, rating INTEGER NOT NULL DEFAULT 0, edit_date_int_64 INTEGER NOT NULL DEFAULT 0)`,
		`CREATE TABLE img_history_states (_id_int_64 INTEGER PRIMARY KEY, guid_wide_ch TEXT NOT NULL)`,
		`CREATE TABLE image_history_state_proxy (_id_int_64 INTEGER PRIMARY KEY, _image_id_int_64 INTEGER, _state_id_int_64 INTEGER, current INTEGER NOT NULL DEFAULT 0)`,
		`CREATE TABLE image_exiv_attributes (_id_int_64 INTEGER PRIMARY KEY, _out_id_int_64 INTEGER NOT NULL UNIQUE, camera_model_wide_ch TEXT, date_time_int_64 INTEGER NOT NULL DEFAULT 0)`,
		`INSERT INTO volumes (_id_int_64, guid_wide_ch, info_wide_ch) VALUES (1, 'v1', '` + string(mountJSON) + `')`,
		`INSERT INTO paths (_id_int_64, volume_id_int_64, path_wide_ch) VALUES (10, 1, '')`,
		`INSERT INTO images (_id_int_64, guid_wide_ch, path_wide_ch) VALUES (1, 'g1', 'DSC_0001.NEF')`,
		`INSERT INTO images (_id_int_64, guid_wide_ch, path_wide_ch) VALUES (2, 'g2', 'DSC_0001_upscale.jpg')`,
		`INSERT INTO paths_images (_key_id_int_64, _val_id_int_64) VALUES (10, 1)`,
		`INSERT INTO paths_images (_key_id_int_64, _val_id_int_64) VALUES (10, 2)`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("exec %q: %v", stmt, err)
		}
	}
	_ = db.Close()

	// Seed queue.db with the source scratch copy (unknown to any JSON file).
	const sourceUUID = "0198f2c1-2e3a-7c9e-8b1a-000000000111"
	const editUUID = "0198f2c1-2e3a-7c9e-8b1a-000000000222"
	queuePath := filepath.Join(dir, "queue.db")
	qStore, err := queue.Open(queuePath)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := qStore.InsertPending(ctx, queue.NewRecord{
		NodeUUID:   sourceUUID,
		Kind:       queue.KindMedia,
		SourcePath: "/card/DCIM/DSC_0001.NEF",
		LocalPath:  filepath.Join(mountDir, "DSC_0001.NEF"),
	}); err != nil {
		t.Fatal(err)
	}
	if err := qStore.MarkNodeCreatedSubmitted(ctx, sourceUUID, "evt-src", time.Now()); err != nil {
		t.Fatal(err)
	}
	_ = qStore.Close()

	var gotPayload branchdam.EdgeAttachedPayload
	var checkCalls int
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/agent/check-content", func(w http.ResponseWriter, r *http.Request) {
		checkCalls++
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("fullHash") == editHash {
			_ = json.NewEncoder(w).Encode(branchdam.ContentCheckResult{
				Found:          true,
				NodeUUID:       editUUID,
				LifecycleState: "ACTIVE",
			})
			return
		}
		_ = json.NewEncoder(w).Encode(branchdam.ContentCheckResult{Found: false})
	})
	mux.HandleFunc("/api/v1/agent/events", func(w http.ResponseWriter, r *http.Request) {
		var env branchdam.EventEnvelope
		if err := json.NewDecoder(r.Body).Decode(&env); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if err := json.Unmarshal([]byte(env.Payload), &gotPayload); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"eventId":"evt-edge"}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	cfg := config.Config{
		AgentID: "test-agent",
		Offline: config.OfflineConfig{QueueDBPath: queuePath},
		Integrations: config.IntegrationsConfig{
			Luminar: config.CatalogSyncConfig{
				Enabled:     true,
				CatalogPath: catalogPath,
				DryRun:      false,
			},
		},
	}
	deps, _ := buildIntegrationDeps(cfg, branchdam.New(srv.URL, "0123456789abcdef0123456789abcdef"))
	syncer, ok := deps[tray.IntegrationLuminar]
	if !ok {
		t.Fatal("Luminar integration did not register with nodeIndexPath unset")
	}

	summary, err := syncer.Sync(ctx)
	if err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if summary.Emitted != 1 || summary.Skipped != 0 || summary.Errors != 0 {
		t.Fatalf("summary = %+v, want Emitted=1 Skipped=0 Errors=0", summary)
	}
	if checkCalls != 1 {
		t.Errorf("check-content calls = %d, want 1 (only the edit output)", checkCalls)
	}
	if gotPayload.SourceNodeUUID != sourceUUID || gotPayload.TargetNodeUUID != editUUID {
		t.Errorf("emitted edge = (%q -> %q), want (%q -> %q)",
			gotPayload.SourceNodeUUID, gotPayload.TargetNodeUUID, sourceUUID, editUUID)
	}
}

func TestLuminarSyncerDryRun(t *testing.T) {
	dir := t.TempDir()
	catalogPath := createTestCatalog(t, dir)
	nodeIndexPath := writeNodeIndexFile(t, dir)

	s := &luminarSyncer{
		agentID:       "test-agent",
		catalogPath:   catalogPath,
		nodeIndexPath: nodeIndexPath,
		dryRun:        true,
		timeout:       10 * time.Second,
	}

	summary, err := s.Sync(context.Background())
	if err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if !summary.DryRun {
		t.Error("expected DryRun=true on the summary")
	}
	if summary.PairsFound != 1 || summary.Emitted != 1 {
		t.Errorf("got %+v, want 1 pair found and 1 (would-be) emitted", summary)
	}
}

func TestLuminarSyncerLiveEmitsToRealServer(t *testing.T) {
	dir := t.TempDir()
	catalogPath := createTestCatalog(t, dir)
	nodeIndexPath := writeNodeIndexFile(t, dir)

	var gotPayload branchdam.EdgeAttachedPayload
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/agent/events", func(w http.ResponseWriter, r *http.Request) {
		var env branchdam.EventEnvelope
		if err := json.NewDecoder(r.Body).Decode(&env); err != nil {
			t.Errorf("decode envelope: %v", err)
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if err := json.Unmarshal([]byte(env.Payload), &gotPayload); err != nil {
			t.Errorf("unmarshal payload: %v", err)
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"eventId":"evt-tray-sync"}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	client := branchdam.New(srv.URL, "0123456789abcdef0123456789abcdef")
	s := &luminarSyncer{
		client:        client,
		agentID:       "test-agent",
		catalogPath:   catalogPath,
		nodeIndexPath: nodeIndexPath,
		dryRun:        false,
		timeout:       10 * time.Second,
	}

	summary, err := s.Sync(context.Background())
	if err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if summary.DryRun {
		t.Error("expected DryRun=false")
	}
	if summary.Emitted != 1 {
		t.Errorf("got Emitted=%d, want 1", summary.Emitted)
	}
	if gotPayload.SourceNodeUUID != "0198f2c1-2e3a-7c9e-8b1a-000000000001" {
		t.Errorf("SourceNodeUUID = %q, want the master's uuid -- luminarSyncer did not reach the real server", gotPayload.SourceNodeUUID)
	}
}

func TestLuminarSyncerReportsAnnotationCounts(t *testing.T) {
	dir := t.TempDir()
	catalogPath := createTestCatalog(t, dir)
	nodeIndexPath := writeNodeIndexFile(t, dir)

	db, err := sql.Open("sqlite", "file:"+catalogPath)
	if err != nil {
		t.Fatalf("open catalog: %v", err)
	}
	for _, stmt := range []string{
		// DSC_0001.NEF (in node index): rated 5, pick, edited.
		`INSERT INTO image_user_attributes (_id_int_64, _out_id_int_64, marker, rating, edit_date_int_64) VALUES (201, 1, 1, 5, 1700000000)`,
		// DSC_0001_upscale.jpg (in node index): reject.
		`INSERT INTO image_user_attributes (_id_int_64, _out_id_int_64, marker, rating, edit_date_int_64) VALUES (202, 2, 2, 0, 0)`,
		// DSC_0002.NEF (not in node index): rated 3, reject, edited -> unresolved.
		`INSERT INTO image_user_attributes (_id_int_64, _out_id_int_64, marker, rating, edit_date_int_64) VALUES (203, 3, 2, 3, 1700000001)`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			_ = db.Close()
			t.Fatalf("exec %q: %v", stmt, err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close catalog: %v", err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/agent/events", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"eventId":"evt-edge"}`))
	})
	mux.HandleFunc("/api/v1/agent/catalog-snapshot", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"applied":2,"skippedUnknownNode":1,"skippedInvalid":2,"removed":0}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	s := &luminarSyncer{
		client:        branchdam.New(srv.URL, "0123456789abcdef0123456789abcdef"),
		agentID:       "test-agent",
		catalogPath:   catalogPath,
		nodeIndexPath: nodeIndexPath,
		dryRun:        false,
		timeout:       10 * time.Second,
	}

	summary, err := s.Sync(context.Background())
	if err != nil {
		t.Fatalf("Sync: %v", err)
	}
	want := tray.SyncSummary{
		PairsFound:            1,
		Emitted:               1,
		AnnotationsSent:       2,
		AnnotationsRated:      2,
		AnnotationsPicks:      1,
		AnnotationsRejects:    2,
		AnnotationsEdited:     2,
		AnnotationsUnresolved: 1,
		AnnotationsSkipped:    3,
	}
	if summary != want {
		t.Errorf("summary = %+v, want %+v", summary, want)
	}
}

func TestLuminarSyncerClosesCatalogHandle(t *testing.T) {
	// Regression guard for the "never hold a handle across the tray's
	// lifetime" invariant (tray.IntegrationSyncer's own doc comment):
	// running Sync twice in a row against the same catalog path must
	// succeed both times -- if the first call leaked an open *sql.DB
	// (SQLite locks the file, or simply leaks a descriptor), a second
	// Open would either fail or silently reuse stale state.
	dir := t.TempDir()
	catalogPath := createTestCatalog(t, dir)
	nodeIndexPath := writeNodeIndexFile(t, dir)

	s := &luminarSyncer{
		agentID:       "test-agent",
		catalogPath:   catalogPath,
		nodeIndexPath: nodeIndexPath,
		dryRun:        true,
		timeout:       10 * time.Second,
	}

	if _, err := s.Sync(context.Background()); err != nil {
		t.Fatalf("first Sync: %v", err)
	}
	if _, err := s.Sync(context.Background()); err != nil {
		t.Fatalf("second Sync: %v -- suggests the first call left the catalog handle open", err)
	}
}

// TestStartPeriodicVarReReadsInterval proves the interval is re-read
// LIVE on every check, not captured once at start -- the whole reason
// startPeriodicVar exists instead of reusing queueagent.go's startPeriodic
// (whose ticker DOES capture its interval once, which is why
// offline.drainIntervalSecs is documented config-file-only). Starts with
// interval()==0 ("manual only"/not yet configured), confirms nothing fires
// for a few check cycles, then flips interval() to a short positive value
// and confirms a fire follows -- all within one goroutine's lifetime, i.e.
// with no restart.
func TestStartPeriodicVarReReadsInterval(t *testing.T) {
	var mu sync.Mutex
	iv := time.Duration(0)
	getInterval := func() time.Duration {
		mu.Lock()
		defer mu.Unlock()
		return iv
	}
	setInterval := func(v time.Duration) {
		mu.Lock()
		defer mu.Unlock()
		iv = v
	}

	calls := make(chan struct{}, 10)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	go startPeriodicVar(ctx, 10*time.Millisecond, getInterval, time.Second, time.Time{}, func(_ context.Context) {
		select {
		case calls <- struct{}{}:
		default:
		}
	})

	select {
	case <-calls:
		t.Fatal("expected no fire while interval() returns 0")
	case <-time.After(100 * time.Millisecond):
		// Expected: several check ticks passed with interval()==0.
	}

	setInterval(20 * time.Millisecond)

	select {
	case <-calls:
		// Expected: interval() flipped positive and startPeriodicVar
		// picked it up on its next check, with no restart.
	case <-time.After(2 * time.Second):
		t.Fatal("expected startPeriodicVar to fire once interval() turned positive, without a restart")
	}
}

// TestStartPeriodicVarNoBackToBackAfterLongPass is the regression guard
// for a Hermes review discussion on this PR: a pass that runs LONGER than
// its own configured interval must not immediately re-fire the moment it
// finishes. fn blocks for longer than interval() itself, and the test
// asserts the second call lands no sooner than roughly interval() after
// the first one's completion, not back-to-back.
func TestStartPeriodicVarNoBackToBackAfterLongPass(t *testing.T) {
	const iv = 100 * time.Millisecond
	const passDuration = 150 * time.Millisecond // longer than iv itself

	var mu sync.Mutex
	var calls []time.Time
	record := func() {
		mu.Lock()
		calls = append(calls, time.Now())
		mu.Unlock()
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	go startPeriodicVar(ctx, 10*time.Millisecond, func() time.Duration { return iv }, time.Second, time.Time{}, func(_ context.Context) {
		record()
		time.Sleep(passDuration)
	})

	// Long enough for at least two passes if the cooldown is respected
	// (passDuration + iv per cycle, ~250ms), short enough that a
	// back-to-back bug (two calls ~10ms apart) would be caught well
	// before a third legitimate call could confuse the assertion.
	time.Sleep(600 * time.Millisecond)
	cancel()

	mu.Lock()
	defer mu.Unlock()
	if len(calls) < 2 {
		t.Fatalf("expected at least 2 calls in 600ms of a ~250ms cycle, got %d", len(calls))
	}
	gap := calls[1].Sub(calls[0])
	// Correct behavior (cooldown measured from pass END): second call at
	// roughly passDuration+iv (~250ms) after the first. A back-to-back
	// bug (cooldown measured from pass START) would instead show a gap of
	// roughly passDuration+checkInterval (~160ms) -- the threshold below
	// sits squarely between the two so it discriminates reliably; verified
	// by temporarily reverting the fix locally and confirming this
	// assertion fails against the buggy ordering.
	const wantMin = passDuration + iv/2 // 200ms: below the correct ~250ms, above the buggy ~160ms
	if gap < wantMin {
		t.Errorf("second call started %v after the first, want at least %v -- suggests a back-to-back re-fire with no cooldown (cooldown measured from pass start instead of pass end)", gap, wantMin)
	}
}

func TestStartPeriodicVarIdlesOnNonPositiveInterval(t *testing.T) {
	calls := make(chan struct{}, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	go startPeriodicVar(ctx, 10*time.Millisecond, func() time.Duration {
		return 0 // "manual only" / not configured
	}, time.Second, time.Time{}, func(_ context.Context) {
		select {
		case calls <- struct{}{}:
		default:
		}
	})

	select {
	case <-calls:
		t.Fatal("expected startPeriodicVar never to fire fn while interval() returns <= 0")
	case <-time.After(200 * time.Millisecond):
		// Expected: several checkInterval ticks passed with no fire.
	}
}

func TestStartPeriodicVarSeededYoungerThanInterval(t *testing.T) {
	const iv = 150 * time.Millisecond
	seed := time.Now()
	calls := make(chan time.Time, 5)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	go startPeriodicVar(ctx, 10*time.Millisecond, func() time.Duration { return iv }, time.Second, seed, func(_ context.Context) {
		select {
		case calls <- time.Now():
		default:
		}
	})

	// Must not fire before iv has elapsed since seed.
	select {
	case at := <-calls:
		t.Fatalf("fired too early at %v after seed (interval %v)", at.Sub(seed), iv)
	case <-time.After(80 * time.Millisecond):
	}

	// Must fire once iv has elapsed.
	select {
	case at := <-calls:
		if elapsed := at.Sub(seed); elapsed < iv {
			t.Errorf("fired at %v after seed, want >= %v", elapsed, iv)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("expected startPeriodicVar to fire once interval elapsed after seed")
	}
}

func TestStartPeriodicVarSeededFutureStampIgnored(t *testing.T) {
	const iv = 10 * time.Second
	future := time.Now().Add(time.Hour)
	calls := make(chan struct{}, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	go startPeriodicVar(ctx, 10*time.Millisecond, func() time.Duration { return iv }, time.Second, future, func(_ context.Context) {
		select {
		case calls <- struct{}{}:
		default:
		}
	})

	select {
	case <-calls:
		// Expected: future stamp ignored, so first pass ran after checkInterval.
	case <-time.After(2 * time.Second):
		t.Fatal("expected startPeriodicVar to ignore future stamp and run after checkInterval")
	}
}

// Apple Photos resolves both ends by content, so it needs no catalog path
// (the default library) and no node index, live or dry -- but it does need
// the server config, because even a dry run calls check-content.
func TestBuildIntegrationDepsApplePhotosReadiness(t *testing.T) {
	stubApplePhotosSupported(t, true)
	client := branchdam.New("http://localhost:8080", "0123456789abcdef0123456789abcdef")
	server := config.ServerConfig{BaseURL: "http://localhost:8080", APIKey: "0123456789abcdef0123456789abcdef"} // pragma: allowlist secret
	cases := []struct {
		name     string
		cfg      config.CatalogSyncConfig
		noServer bool
		want     bool
	}{
		{"disabled", config.CatalogSyncConfig{}, false, false},
		{"enabled, dry run, default library", config.CatalogSyncConfig{Enabled: true, DryRun: true}, false, true},
		{"enabled, live, no node index", config.CatalogSyncConfig{Enabled: true}, false, true},
		{"enabled, dry run, no server config", config.CatalogSyncConfig{Enabled: true, DryRun: true}, true, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.Config{AgentID: "agent-1", Server: server, Integrations: config.IntegrationsConfig{ApplePhotos: tc.cfg}}
			if tc.noServer {
				cfg.Server = config.ServerConfig{}
			}
			deps, _ := buildIntegrationDeps(cfg, client)
			s, got := deps[tray.IntegrationApplePhotos]
			if got != tc.want {
				t.Fatalf("registered = %v, want %v", got, tc.want)
			}
			if !got {
				return
			}
			as := s.(*applePhotosSyncer)
			if as.libraryPath == "" {
				t.Error("libraryPath is empty, want the default library")
			}
			if as.timeout != 30*time.Minute {
				t.Errorf("timeout = %v, want the 30m Apple Photos default", as.timeout)
			}
		})
	}
}

func TestApplePhotosIntervalDefaults(t *testing.T) {
	b, ok := builderFor(tray.IntegrationApplePhotos)
	if !ok {
		t.Fatal("no applephotos builder")
	}
	for _, tc := range []struct {
		minutes int
		want    time.Duration
	}{
		{0, 24 * time.Hour},
		{60, time.Hour},
		{-1, -time.Minute},
	} {
		cfg := config.Config{Integrations: config.IntegrationsConfig{ApplePhotos: config.CatalogSyncConfig{SyncIntervalMinutes: tc.minutes}}}
		if got := b.Interval(cfg); got != tc.want {
			t.Errorf("Interval(syncIntervalMinutes=%d) = %v, want %v", tc.minutes, got, tc.want)
		}
	}
}

// A library that can't be opened surfaces as the pass's error, not a panic
// or a silent no-op.
func TestApplePhotosSyncerMissingLibrary(t *testing.T) {
	s := &applePhotosSyncer{
		client:      branchdam.New("http://localhost:8080", "0123456789abcdef0123456789abcdef"),
		libraryPath: t.TempDir() + "/missing.photoslibrary",
		dryRun:      true,
		timeout:     time.Minute,
	}
	sum, err := s.Sync(context.Background())
	if err == nil {
		t.Fatal("Sync on a missing library succeeded, want an error")
	}
	if !sum.DryRun {
		t.Error("summary DryRun = false, want true")
	}
}

func stubApplePhotosSupported(t *testing.T, supported bool) {
	t.Helper()
	orig := applePhotosUnsupported
	applePhotosUnsupported = func() bool { return !supported }
	t.Cleanup(func() { applePhotosUnsupported = orig })
}

// Off macOS an enabled Apple Photos integration registers no syncer, and
// the Settings snapshot says why.
func TestApplePhotosUnsupportedOS(t *testing.T) {
	stubApplePhotosSupported(t, false)
	cfg := config.Config{Integrations: config.IntegrationsConfig{ApplePhotos: config.CatalogSyncConfig{Enabled: true}}}
	deps, _ := buildIntegrationDeps(cfg, branchdam.New("http://localhost:8080", "0123456789abcdef0123456789abcdef"))
	if _, ok := deps[tray.IntegrationApplePhotos]; ok {
		t.Error("registered on an unsupported OS")
	}
	s := &configSettings{cfg: cfg}
	iv, ok := s.Snapshot().Integration(tray.IntegrationApplePhotos)
	if !ok || !iv.Unsupported {
		t.Errorf("Snapshot IntegrationView = %+v, want Unsupported", iv)
	}
}

// The timer's outer bound must not cut an Apple Photos pass short of the
// longest timeout the Settings form offers (2 hours).
func TestApplePhotosPassTimeoutAboveSettingsMax(t *testing.T) {
	b, _ := builderFor(tray.IntegrationApplePhotos)
	if got := b.passTimeout(); got <= 2*time.Hour {
		t.Errorf("passTimeout = %v, want above 2h", got)
	}
	l, _ := builderFor(tray.IntegrationLuminar)
	if got := l.passTimeout(); got != integrationSyncTimeout {
		t.Errorf("luminar passTimeout = %v, want integrationSyncTimeout", got)
	}
}

// Every applephotos.Stats bucket lands in exactly one of Emitted, Skipped
// or Errors, so a new Stats bucket that the fold misses fails here.
func TestApplePhotosSummaryAccountsEveryBucket(t *testing.T) {
	st := applephotos.Stats{
		EditedAssets: 28, OriginalMissing: 1, RenderMissing: 2, RenderAmbiguous: 3,
		OriginalUnresolved: 4, RenderUnresolved: 5, Emitted: 6, Errors: 7,
		LivePhotos: 77, LiveStillMissing: 8, LiveVideoRowCount: 9, LiveVideoMissing: 10,
		LiveStillUnresolved: 11, LiveVideoUnresolved: 12, LiveEmitted: 13, LiveErrors: 14,
	}
	if st.Accounted() != st.EditedAssets || st.LiveAccounted() != st.LivePhotos {
		t.Fatalf("fixture is not fully accounted: %d/%d, %d/%d", st.Accounted(), st.EditedAssets, st.LiveAccounted(), st.LivePhotos)
	}
	sum := applePhotosSummary(st, true)
	if sum.PairsFound != sum.Emitted+sum.Skipped+sum.Errors {
		t.Errorf("PairsFound %d != Emitted %d + Skipped %d + Errors %d", sum.PairsFound, sum.Emitted, sum.Skipped, sum.Errors)
	}
	if sum.PairsFound != 105 || sum.Emitted != 19 || sum.Errors != 21 || !sum.DryRun {
		t.Errorf("summary = %+v", sum)
	}
}

func TestBuildNodeResolverDegradesGracefullyWhenQueueDBUnavailable(t *testing.T) {
	dir := t.TempDir()
	jsonPath := filepath.Join(dir, "node-index.json")
	if err := os.WriteFile(jsonPath, []byte(`{"/legacy/clip.mov": "uuid-legacy"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	dirAsDB := filepath.Join(dir, "dir-as-db")
	if err := os.Mkdir(dirAsDB, 0o700); err != nil {
		t.Fatal(err)
	}

	regularFile := filepath.Join(dir, "not-a-dir")
	if err := os.WriteFile(regularFile, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	statErrDB := filepath.Join(regularFile, "queue.db")

	validDB := filepath.Join(dir, "valid-queue.db")
	qStore, err := queue.Open(validDB)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := qStore.InsertPending(ctx, queue.NewRecord{
		NodeUUID:   "uuid-queue",
		Kind:       queue.KindMedia,
		SourcePath: "/card/clip.mov",
		LocalPath:  "/scratch/clip.mov",
		SizeBytes:  10,
	}); err != nil {
		t.Fatal(err)
	}
	if err := qStore.MarkNodeCreatedSubmitted(ctx, "uuid-queue", "evt-1", time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := qStore.MarkArchiveCopyDone(ctx, "uuid-queue"); err != nil {
		t.Fatal(err)
	}
	if err := qStore.Close(); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name        string
		queueDBPath string
		wantQueue   bool
	}{
		{name: "db missing", queueDBPath: filepath.Join(dir, "missing.db"), wantQueue: false},
		{name: "db unopenable directory", queueDBPath: dirAsDB, wantQueue: false},
		{name: "db stat error ENOTDIR", queueDBPath: statErrDB, wantQueue: false},
		{name: "db openable", queueDBPath: validDB, wantQueue: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fastIdx, fileIdx, _, closeFn, err := buildNodeResolver(ctx, tc.queueDBPath, jsonPath, nil)
			if err != nil {
				t.Fatalf("buildNodeResolver error = %v, want nil", err)
			}
			defer closeFn()

			if fileIdx == nil {
				t.Fatal("fileIdx = nil, want non-nil")
			}
			if uuid, ok, err := fastIdx.Resolve("/legacy/clip.mov"); err != nil || !ok || uuid != "uuid-legacy" {
				t.Fatalf("Resolve JSON hit = (%q, %v, %v), want (uuid-legacy, true, nil)", uuid, ok, err)
			}
			uuid, ok, err := fastIdx.Resolve("/scratch/clip.mov")
			if err != nil {
				t.Fatalf("Resolve queue path err = %v", err)
			}
			if ok != tc.wantQueue || (tc.wantQueue && uuid != "uuid-queue") {
				t.Fatalf("Resolve queue path = (%q, %v), want ok=%v", uuid, ok, tc.wantQueue)
			}
		})
	}
}

// fakeEdgeAttacher records the edges luminarSyncer emits, so a test can
// inspect the evidence without an HTTP server.
type fakeEdgeAttacher struct {
	payloads []branchdam.EdgeAttachedPayload
}

func (f *fakeEdgeAttacher) PostEdgeAttached(_ context.Context, _ string, p branchdam.EdgeAttachedPayload) (*branchdam.EventResponse, error) {
	f.payloads = append(f.payloads, p)
	return &branchdam.EventResponse{}, nil
}

// TestLuminarSyncerEvidenceCarriesCatalogPath guards against the tray's
// luminar.Syncer being built without CatalogPath, which left every edge's
// evidenceJson.catalogPath empty (the CLI luminar-sync fills it in).
func TestLuminarSyncerEvidenceCarriesCatalogPath(t *testing.T) {
	dir := t.TempDir()
	catalogPath := createTestCatalog(t, dir)
	nodeIndexPath := writeNodeIndexFile(t, dir)

	fake := &fakeEdgeAttacher{}
	s := &luminarSyncer{
		client:        fake,
		agentID:       "test-agent",
		catalogPath:   catalogPath,
		nodeIndexPath: nodeIndexPath,
		timeout:       10 * time.Second,
	}
	if _, err := s.Sync(context.Background()); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if len(fake.payloads) != 1 {
		t.Fatalf("emitted %d edges, want 1", len(fake.payloads))
	}
	var ev struct {
		CatalogPath string `json:"catalogPath"`
	}
	if err := json.Unmarshal(fake.payloads[0].EvidenceJSON, &ev); err != nil {
		t.Fatalf("unmarshal evidenceJson: %v", err)
	}
	if ev.CatalogPath != catalogPath {
		t.Errorf("evidence catalogPath = %q, want %q", ev.CatalogPath, catalogPath)
	}
}
