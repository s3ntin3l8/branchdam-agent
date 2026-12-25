package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
	"github.com/s3ntin3l8/branchdam-agent/internal/config"
	"github.com/s3ntin3l8/branchdam-agent/internal/ingest"
	"github.com/s3ntin3l8/branchdam-agent/internal/tray"
)

// testServerLocations is the handshake's storage-location list these
// tests use: one writable Tier-3, one read-only Tier-3, and two Tier-0
// locations, both read-only as the real server sends them (it flags every
// virtual location read-only).
func testServerLocations() []branchdam.StorageLocation {
	return []branchdam.StorageLocation{
		{ID: 3, Name: "Master Archive", Tier: branchdam.TierMasterArchive, RootPath: "/storage/archive"},
		{ID: 4, Name: "Old Archive", Tier: branchdam.TierMasterArchive, RootPath: "/storage/old", ReadOnly: true},
		{ID: 5, Name: "Staging", Tier: branchdam.TierLocalStaging, RootPath: "/storage/staging", ReadOnly: true},
		{ID: 6, Name: "Old Staging", Tier: branchdam.TierLocalStaging, RootPath: "/storage/old-staging", ReadOnly: true},
	}
}

// archiveMappingFixture is settingsTestFixture with the test locations
// seeded, the way runTrayCmd seeds them from its startup handshake.
func archiveMappingFixture(t *testing.T) (*configSettings, string) {
	t.Helper()
	path, cfg, runner := settingsTestFixture(t)
	s := newConfigSettings(path, cfg, runner)
	s.SetServerLocations(handshakeLocations{known: true, list: testServerLocations()})
	return s, path
}

func TestConfigSettingsSetArchiveMappingWritesRootAndMapping(t *testing.T) {
	s, path := archiveMappingFixture(t)
	if err := s.SetPathMappings([]tray.PathMappingEntry{{WorkstationPath: "/mnt/other", ContainerPath: "/storage/other"}}); err != nil {
		t.Fatalf("SetPathMappings: %v", err)
	}

	archive := filepath.Join(t.TempDir(), "nas", "archive")
	if err := s.SetArchiveMapping(archive, 3); err != nil {
		t.Fatalf("SetArchiveMapping: %v", err)
	}

	reloaded, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.Ingest.ArchiveRoot != archive {
		t.Errorf("archiveRoot = %q, want %q", reloaded.Ingest.ArchiveRoot, archive)
	}
	want := []config.PathMapping{
		{WorkstationPath: "/mnt/other", ContainerPath: "/storage/other"},
		{WorkstationPath: archive, ContainerPath: "/storage/archive"},
	}
	if len(reloaded.PathMappings) != len(want) {
		t.Fatalf("pathMappings = %+v, want %+v", reloaded.PathMappings, want)
	}
	for i := range want {
		if reloaded.PathMappings[i] != want[i] {
			t.Errorf("pathMappings[%d] = %+v, want %+v", i, reloaded.PathMappings[i], want[i])
		}
	}
	if got := s.Snapshot().ArchiveRoot; got != archive {
		t.Errorf("Snapshot().ArchiveRoot = %q, want %q (reload must have applied the save)", got, archive)
	}
}

func TestConfigSettingsSetArchiveMappingRejectsUnusableLocation(t *testing.T) {
	for _, tt := range []struct {
		name string
		id   int64
	}{
		{"unknown id", 9},
		{"read-only Tier-3", 4},
		{"Tier-0", 5},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s, path := archiveMappingFixture(t)
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := s.SetArchiveMapping(filepath.Join(t.TempDir(), "archive"), tt.id); err == nil {
				t.Fatalf("SetArchiveMapping(_, %d) succeeded, want an error", tt.id)
			}
			after, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if string(before) != string(after) {
				t.Errorf("config.yaml changed after a rejected SetArchiveMapping:\n%s", after)
			}
		})
	}
}

func TestConfigSettingsSetArchiveMappingRejectsEmptyPath(t *testing.T) {
	s, _ := archiveMappingFixture(t)
	if err := s.SetArchiveMapping("  ", 3); err == nil {
		t.Fatal("SetArchiveMapping with an empty path succeeded, want an error")
	}
}

// TestConfigSettingsSetArchiveMappingReplacesPreviousGeneratedEntry: a
// second save with a different folder replaces the first one's mapping
// instead of adding a second entry.
func TestConfigSettingsSetArchiveMappingReplacesPreviousGeneratedEntry(t *testing.T) {
	s, path := archiveMappingFixture(t)
	dir := t.TempDir()
	first := filepath.Join(dir, "first")
	second := filepath.Join(dir, "second")

	if err := s.SetArchiveMapping(first, 3); err != nil {
		t.Fatalf("first SetArchiveMapping: %v", err)
	}
	// A trailing separator on the stored root must still match.
	if err := s.SetPathMappings([]tray.PathMappingEntry{{WorkstationPath: first + string(filepath.Separator), ContainerPath: "/storage/archive"}}); err != nil {
		t.Fatalf("SetPathMappings: %v", err)
	}
	if err := s.SetArchiveMapping(second, 3); err != nil {
		t.Fatalf("second SetArchiveMapping: %v", err)
	}

	reloaded, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(reloaded.PathMappings) != 1 {
		t.Fatalf("pathMappings = %+v, want exactly one entry", reloaded.PathMappings)
	}
	if got := reloaded.PathMappings[0]; got.WorkstationPath != second || got.ContainerPath != "/storage/archive" {
		t.Errorf("pathMappings[0] = %+v, want %s -> /storage/archive", got, second)
	}

	// Saving the same folder again keeps one entry too.
	if err := s.SetArchiveMapping(second, 3); err != nil {
		t.Fatalf("repeat SetArchiveMapping: %v", err)
	}
	reloaded, err = config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(reloaded.PathMappings) != 1 {
		t.Errorf("pathMappings after a repeat save = %+v, want exactly one entry", reloaded.PathMappings)
	}
}

func TestConfigSettingsSetTier0Location(t *testing.T) {
	s, path := archiveMappingFixture(t)
	if err := s.SetTier0Location(3); err == nil {
		t.Error("SetTier0Location(3) (a Tier-3 location) succeeded, want an error")
	}
	if err := s.SetTier0Location(9); err == nil {
		t.Error("SetTier0Location(9) (unknown) succeeded, want an error")
	}
	if err := s.SetTier0Location(5); err != nil {
		t.Fatalf("SetTier0Location(5): %v", err)
	}
	reloaded, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.Offline.Tier0ContainerRoot != "/storage/staging" {
		t.Errorf("offline.tier0ContainerRoot = %q, want /storage/staging", reloaded.Offline.Tier0ContainerRoot)
	}
	if got := s.Snapshot().Tier0ContainerRoot; got != "/storage/staging" {
		t.Errorf("Snapshot().Tier0ContainerRoot = %q, want /storage/staging", got)
	}
}

// TestConfigSettingsReloadKeepsLocationsWhenHandshakeFails: the fixture's
// server is unreachable, so a reload's handshake fails and must not wipe
// the list the startup handshake seeded.
func TestConfigSettingsReloadKeepsLocationsWhenHandshakeFails(t *testing.T) {
	s, _ := archiveMappingFixture(t)
	if err := s.Reload(); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	got := s.Snapshot().ServerLocations
	if len(got) != len(testServerLocations()) || got[0].ID != 3 || got[0].RootPath != "/storage/archive" || got[0].Tier != tray.TierMasterArchive {
		t.Errorf("ServerLocations = %+v, want the seeded list", got)
	}
}

// fakeNASServer answers the handshake with testServerLocations and
// records every EVENT_NODE_CREATED payload. Every other route is a 404,
// which content dedup treats as "unavailable" and falls open on.
type fakeNASServer struct {
	mu    sync.Mutex
	nodes []branchdam.NodeCreatedPayload
}

func (f *fakeNASServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/api/v1/agent/handshake":
		_ = json.NewEncoder(w).Encode(branchdam.HandshakeResponse{
			OK:               true,
			ServerVersion:    "test",
			NamingTemplate:   "{original_name}",
			StorageLocations: testServerLocations(),
		})
	case "/api/v1/agent/events":
		var env branchdam.EventEnvelope
		if err := json.NewDecoder(r.Body).Decode(&env); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var p branchdam.NodeCreatedPayload
		if err := json.Unmarshal([]byte(env.Payload), &p); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		f.nodes = append(f.nodes, p)
		f.mu.Unlock()
		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(branchdam.EventResponse{EventID: "evt-" + p.NodeUUID})
	default:
		http.NotFound(w, r)
	}
}

// TestArchiveMappingOnlineNASIngestRegistersAtServerLocation is the
// end-to-end check: locations come from a real handshake on reload, the
// picker's save generates the mapping, and an online NAS-mode ingest with
// the resulting config registers its node under the location's root.
func TestArchiveMappingOnlineNASIngestRegistersAtServerLocation(t *testing.T) {
	fake := &fakeNASServer{}
	srv := httptest.NewServer(fake)
	defer srv.Close()

	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	content := "" +
		"server:\n" +
		"  baseUrl: " + yamlQuote(srv.URL) + "\n" +
		"  apiKey: \"0123456789abcdef0123456789abcdef\"\n" +
		"agentId: \"test-agent\"\n" +
		"ingest:\n" +
		"  localEditRoot: " + yamlQuote(filepath.Join(dir, "local")) + "\n" +
		"tray:\n" +
		"  statusAddr: \"127.0.0.1:38080\"\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	runner := tray.NewRunner(noopIngester{}, nil, cfg.Ingest.LocalEditRoot)
	s := newConfigSettings(path, cfg, runner)
	// No seeding: the reload's handshake must supply the locations.
	if err := s.Reload(); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	if got := s.Snapshot().ServerLocations; len(got) != len(testServerLocations()) {
		t.Fatalf("ServerLocations after reload = %+v, want the handshake's list", got)
	}

	archive := filepath.Join(dir, "nas", "archive")
	if err := os.MkdirAll(archive, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := s.SetArchiveMapping(archive, 3); err != nil {
		t.Fatalf("SetArchiveMapping: %v", err)
	}

	card := filepath.Join(dir, "card")
	if err := os.MkdirAll(card, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(card, "IMG_0001.jpg"), []byte("fake-jpeg-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}

	live := s.currentConfig()
	client := branchdam.New(live.Server.BaseURL, live.Server.APIKey)
	engine := ingest.NewEngine(client, live.AgentID, live.Ingest, live.PathMappings)
	defer engine.Close()

	res, err := engine.IngestCard(context.Background(), card)
	if err != nil {
		t.Fatalf("IngestCard: %v", err)
	}
	if len(res.Files) != 1 || res.Files[0].Err != nil {
		t.Fatalf("IngestCard files = %+v, want one successful file", res.Files)
	}

	fake.mu.Lock()
	defer fake.mu.Unlock()
	if len(fake.nodes) != 1 {
		t.Fatalf("server received %d node registrations, want 1", len(fake.nodes))
	}
	if got := fake.nodes[0].FilePath; got != "/storage/archive/IMG_0001.jpg" {
		t.Errorf("registered FilePath = %q, want /storage/archive/IMG_0001.jpg", got)
	}
	if !strings.HasPrefix(res.Files[0].ArchivePath, archive) {
		t.Errorf("archive copy at %q, want it under %q", res.Files[0].ArchivePath, archive)
	}
}

// TestConfigSettingsSetArchiveMappingKeepsPlaceholders: changing only the
// location must not write expanded values over ${VAR} placeholders --
// neither in archiveRoot nor in an unrelated mapping that the whole-list
// patch puts back.
func TestConfigSettingsSetArchiveMappingKeepsPlaceholders(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("BDA_TEST_NAS", filepath.Join(dir, "nas"))
	t.Setenv("BDA_TEST_PHOTOS", filepath.Join(dir, "photos"))
	path := filepath.Join(dir, "config.yaml")
	content := "" +
		"server:\n" +
		"  baseUrl: \"http://localhost:8080\"\n" +
		"  apiKey: \"0123456789abcdef0123456789abcdef\"\n" +
		"agentId: \"test-agent\"\n" +
		"ingest:\n" +
		"  archiveRoot: '${BDA_TEST_NAS}/archive'\n" +
		"  localEditRoot: " + yamlQuote(filepath.Join(dir, "local")) + "\n" +
		"pathMappings:\n" +
		"  - workstationPath: '${BDA_TEST_PHOTOS}'\n" +
		"    containerPath: \"/storage/photos\"\n" +
		"  - workstationPath: '${BDA_TEST_NAS}/archive'\n" +
		"    containerPath: \"/storage/old\"\n" +
		"tray:\n" +
		"  statusAddr: \"127.0.0.1:38080\"\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	s := newConfigSettings(path, cfg, tray.NewRunner(noopIngester{}, nil, cfg.Ingest.LocalEditRoot))
	s.SetServerLocations(handshakeLocations{known: true, list: testServerLocations()})

	// What the window sends: the expanded folder it was shown.
	if err := s.SetArchiveMapping(cfg.Ingest.ArchiveRoot, 3); err != nil {
		t.Fatalf("SetArchiveMapping: %v", err)
	}

	raw, err := config.LoadUnexpanded(path)
	if err != nil {
		t.Fatal(err)
	}
	if raw.Ingest.ArchiveRoot != "${BDA_TEST_NAS}/archive" {
		t.Errorf("raw archiveRoot = %q, want the placeholder kept", raw.Ingest.ArchiveRoot)
	}
	want := []config.PathMapping{
		{WorkstationPath: "${BDA_TEST_PHOTOS}", ContainerPath: "/storage/photos"},
		{WorkstationPath: "${BDA_TEST_NAS}/archive", ContainerPath: "/storage/archive"},
	}
	if len(raw.PathMappings) != len(want) {
		t.Fatalf("raw pathMappings = %+v, want %+v", raw.PathMappings, want)
	}
	for i := range want {
		if raw.PathMappings[i] != want[i] {
			t.Errorf("raw pathMappings[%d] = %+v, want %+v", i, raw.PathMappings[i], want[i])
		}
	}
}

// TestConfigSettingsSetArchiveMappingCleansPath: a typed path with a
// doubled separator or a trailing "." is stored in the clean form the
// engine's archive paths use, so the generated mapping matches them.
func TestConfigSettingsSetArchiveMappingCleansPath(t *testing.T) {
	s, path := archiveMappingFixture(t)
	dir := t.TempDir()
	clean := filepath.Join(dir, "nas", "archive")
	typed := dir + string(filepath.Separator) + string(filepath.Separator) + filepath.Join("nas", "archive", ".")
	if err := s.SetArchiveMapping(typed, 3); err != nil {
		t.Fatalf("SetArchiveMapping: %v", err)
	}
	reloaded, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.Ingest.ArchiveRoot != clean {
		t.Errorf("archiveRoot = %q, want %q", reloaded.Ingest.ArchiveRoot, clean)
	}
	got, err := ingest.ToContainerPath(reloaded.PathMappings, filepath.Join(clean, "IMG_0001.jpg"))
	if err != nil || got != "/storage/archive/IMG_0001.jpg" {
		t.Errorf("ToContainerPath = %q, %v; want /storage/archive/IMG_0001.jpg", got, err)
	}
}

// TestConfigSettingsReloadDropsLocationsOfAnotherServer: after the config
// names a different server and that reload's handshake fails, the old
// server's locations must not stay pickable.
func TestConfigSettingsReloadDropsLocationsOfAnotherServer(t *testing.T) {
	s, _ := archiveMappingFixture(t)
	if err := s.SetString("server.baseUrl", "http://127.0.0.1:1"); err != nil {
		t.Fatalf("SetString(server.baseUrl): %v", err)
	}
	if got := s.Snapshot().ServerLocations; len(got) != 0 {
		t.Errorf("ServerLocations after a server change with a failed handshake = %+v, want none", got)
	}
	if err := s.SetArchiveMapping(filepath.Join(t.TempDir(), "archive"), 3); err == nil {
		t.Error("SetArchiveMapping accepted the previous server's location id")
	}
}

// TestConfigSettingsSetIntUploadTarget: ingest.uploadTargetLocationId
// persists a writable Tier-3 id from the last handshake and the view
// reports it; an unknown, read-only or Tier-0 id is refused and leaves the
// file alone; 0 (server default) is always accepted.
func TestConfigSettingsSetIntUploadTarget(t *testing.T) {
	s, path := archiveMappingFixture(t)
	if err := s.SetInt("ingest.uploadTargetLocationId", 3); err != nil {
		t.Fatalf("SetInt known id: %v", err)
	}
	reloaded, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.Ingest.UploadTargetLocationID != 3 {
		t.Errorf("persisted target = %d, want 3", reloaded.Ingest.UploadTargetLocationID)
	}
	if got := s.Snapshot().UploadTargetLocationID; got != 3 {
		t.Errorf("view target = %d, want 3", got)
	}
	for _, id := range []int{99, 4, 5, -1} {
		if err := s.SetInt("ingest.uploadTargetLocationId", id); err == nil {
			t.Errorf("SetInt(%d) succeeded, want it refused", id)
		}
	}
	if got := s.Snapshot().UploadTargetLocationID; got != 3 {
		t.Errorf("target after refused saves = %d, want it kept at 3", got)
	}
	if err := s.SetInt("ingest.uploadTargetLocationId", 0); err != nil {
		t.Errorf("SetInt(0): %v", err)
	}
}

// TestConfigSettingsUploadTargetUnknownListAcceptsAnyId: with no Tier-3 list
// known (an older server, or no handshake yet) there is nothing to check
// against, so an id is accepted.
func TestConfigSettingsUploadTargetUnknownListAcceptsAnyId(t *testing.T) {
	path, cfg, runner := settingsTestFixture(t)
	s := newConfigSettings(path, cfg, runner)
	if err := s.SetInt("ingest.uploadTargetLocationId", 12); err != nil {
		t.Fatalf("SetInt with no known locations: %v", err)
	}
	if got := s.Snapshot().UploadTargetLocationID; got != 12 {
		t.Errorf("target = %d, want 12", got)
	}
}
