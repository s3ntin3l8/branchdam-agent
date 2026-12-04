package applephotos

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
)

// live is an unedited Live Photo in the user's own library, laid out as
// verified (docs/apple-photos-library.md, "Live Photos"): ZKIND=0,
// ZKINDSUBTYPE=2, ZMEDIAGROUPUUID set, one local still master and one local
// video-half row (type 3, subtype 18, version 0).
var live = asset{
	pk: 10, uuid: "L0000000-0000-4000-8000-000000000010", ext: "heic",
	kind: 0, kindSubtype: 2, scope: 0, adjusted: 0, origName: "IMG_0010.HEIC",
	mediaGroup:  "M0000000-0000-4000-8000-0000000000aa",
	masterLocal: 1, renderLocal: -1,
	videoRows: 1, videoLocal: 1,
}

const (
	stillNode = "0198f2c1-2e3a-7c9e-8b1a-0000000000c3"
	videoNode = "0198f2c1-2e3a-7c9e-8b1a-0000000000d4"
)

// resolvedLiveLibrary builds a library with the Live Photo, both halves on
// disk, and a checker that resolves both.
func resolvedLiveLibrary(t *testing.T) (string, *fakeChecker) {
	t.Helper()
	lib := newLibrary(t, "", live)
	writeFile(t, originalPath(lib, live), "still bytes")
	writeFile(t, videoPath(lib, live), "video bytes")
	checker := &fakeChecker{results: map[string]branchdam.ContentCheckResult{
		hashOf(t, originalPath(lib, live)): found(stillNode),
		hashOf(t, videoPath(lib, live)):    found(videoNode),
	}}
	return lib, checker
}

// runLiveSync runs a Sync with Live Photo pairing on and checks both Stats
// identities.
func runLiveSync(t *testing.T, lib string, checker ContentChecker, attacher EdgeAttacher, dryRun bool) Stats {
	t.Helper()
	s := &Syncer{
		Library:    mustOpen(t, lib),
		Checker:    checker,
		Client:     attacher,
		AgentID:    "agent-1",
		DryRun:     dryRun,
		LivePhotos: true,
		Logger:     quietLogger(),
	}
	stats, err := s.Sync(context.Background())
	if err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if stats.Accounted() != stats.EditedAssets {
		t.Errorf("edit Stats identity broken: %+v accounts for %d of %d edited assets", stats, stats.Accounted(), stats.EditedAssets)
	}
	if stats.LiveAccounted() != stats.LivePhotos {
		t.Errorf("Live Photo Stats identity broken: %+v accounts for %d of %d Live Photos", stats, stats.LiveAccounted(), stats.LivePhotos)
	}
	return stats
}

func TestLivePhotoAssetsFilters(t *testing.T) {
	regular := live
	regular.pk, regular.uuid, regular.kindSubtype, regular.mediaGroup = 11, "B0000000-0000-4000-8000-000000000011", 0, ""
	shared := live
	shared.pk, shared.uuid, shared.scope = 12, "D0000000-0000-4000-8000-000000000012", 2
	video := live
	video.pk, video.uuid, video.kind = 13, "C0000000-0000-4000-8000-000000000013", 1
	twoVideos := live
	twoVideos.pk, twoVideos.uuid, twoVideos.videoRows, twoVideos.trashed, twoVideos.hidden = 14, "E0000000-0000-4000-8000-000000000014", 2, 1, 1
	noResources := live
	noResources.pk, noResources.uuid, noResources.masterLocal, noResources.videoRows = 15, "F0000000-0000-4000-8000-000000000015", -1, 0

	lib := newLibrary(t, "", live, regular, shared, video, twoVideos, noResources)
	got, err := mustOpen(t, lib).LivePhotoAssets(context.Background())
	if err != nil {
		t.Fatalf("LivePhotoAssets: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("got %d rows, want 3 (live, twoVideos, noResources): %+v", len(got), got)
	}
	a := got[0]
	if a.UUID != live.uuid || a.Directory != "L" || a.FileName != live.uuid+".heic" ||
		a.OriginalFileName != "IMG_0010.HEIC" || a.MediaGroupUUID != live.mediaGroup {
		t.Errorf("row 0 path parts = %+v", a)
	}
	// The subtype 6/7 derivative rows must not count as the video half.
	if a.StillCount != 1 || !a.StillLocal || a.VideoCount != 1 || !a.VideoLocal || a.Trashed || a.Hidden {
		t.Errorf("row 0 resource facts = %+v", a)
	}
	if b := got[1]; b.UUID != twoVideos.uuid || b.VideoCount != 2 || !b.Trashed || !b.Hidden {
		t.Errorf("row 1 = %+v, want two video rows, trashed and hidden", b)
	}
	if c := got[2]; c.UUID != noResources.uuid || c.StillCount != 0 || c.VideoCount != 0 {
		t.Errorf("row 2 = %+v, want zero resource counts", c)
	}
}

// TestLivePhotoAssetsSeesLiveWAL repeats TestOpenModeROSeesLiveWAL for
// LivePhotoQuery: a Live Photo that exists only in the -wal file is visible.
func TestLivePhotoAssetsSeesLiveWAL(t *testing.T) {
	ctx := context.Background()
	lib := newLibrary(t, "")
	writer, err := sql.Open("sqlite", DatabasePath(lib))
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
	for _, s := range live.inserts() {
		if _, err := conn.ExecContext(ctx, s); err != nil {
			t.Fatalf("exec %q: %v", s, err)
		}
	}
	if fi, err := os.Stat(DatabasePath(lib) + "-wal"); err != nil || fi.Size() == 0 {
		t.Fatalf("expected a non-empty -wal file (stat err %v)", err)
	}
	got, err := mustOpen(t, lib).LivePhotoAssets(ctx)
	if err != nil {
		t.Fatalf("LivePhotoAssets: %v", err)
	}
	if len(got) != 1 || got[0].UUID != live.uuid {
		t.Fatalf("LivePhotoAssets = %+v, want the one Live Photo still in the WAL", got)
	}
}

func TestOpenMissingLivePhotoColumn(t *testing.T) {
	for _, col := range []string{"ZASSET.ZKINDSUBTYPE", "ZASSET.ZMEDIAGROUPUUID"} {
		lib := newLibrary(t, col)
		_, err := Open(context.Background(), lib)
		if err == nil || !strings.Contains(err.Error(), col) {
			t.Errorf("Open without %s: err = %v, want one naming the column", col, err)
		}
	}
}

func TestSyncLivePhotoEmitsOneEdge(t *testing.T) {
	lib, checker := resolvedLiveLibrary(t)
	att := &fakeAttacher{}
	stats := runLiveSync(t, lib, checker, att, false)

	want := Stats{LivePhotos: 1, LiveEmitted: 1}
	if stats != want || len(att.payloads) != 1 {
		t.Fatalf("stats = %+v, payloads = %d; want %+v and exactly one edge", stats, len(att.payloads), want)
	}
	p := att.payloads[0]
	if err := branchdam.ValidateEdgeAttached(p); err != nil {
		t.Errorf("emitted payload fails validation: %v", err)
	}
	if p.SourceNodeUUID != stillNode || p.TargetNodeUUID != videoNode {
		t.Errorf("source/target = %s/%s, want still %s -> video %s", p.SourceNodeUUID, p.TargetNodeUUID, stillNode, videoNode)
	}
	if p.RelationshipType != branchdam.RelationshipDerivedFrom || p.Tier != 1 || p.Confidence != 1.00 ||
		p.Resolver != "apple_photos_live_photo" {
		t.Errorf("payload = %+v", p)
	}
	if att.agentIDs[0] != "agent-1" {
		t.Errorf("agentID = %q", att.agentIDs[0])
	}

	var ev map[string]any
	if err := json.Unmarshal(p.EvidenceJSON, &ev); err != nil {
		t.Fatalf("evidence is not a JSON object: %v", err)
	}
	wantEv := map[string]any{
		"schemaMapping":    "photos-model19607",
		"libraryPath":      lib,
		"assetUuid":        live.uuid,
		"originalFilename": "IMG_0010.HEIC",
		"stillPath":        originalPath(lib, live),
		"videoPath":        videoPath(lib, live),
		"matchRule":        "photos-live-pair",
		"mediaGroupUuid":   live.mediaGroup,
		"trashed":          false,
		"hidden":           false,
	}
	for k, v := range wantEv {
		if ev[k] != v {
			t.Errorf("evidence[%q] = %v, want %v", k, ev[k], v)
		}
	}
	if len(ev) != len(wantEv) {
		t.Errorf("evidence has %d fields, want %d: %v", len(ev), len(wantEv), ev)
	}
}

func TestSyncLivePhotoDryRunPostsNothing(t *testing.T) {
	lib, checker := resolvedLiveLibrary(t)
	stats := runLiveSync(t, lib, checker, nil, true)
	if stats.LiveEmitted != 1 {
		t.Errorf("dry run stats = %+v, want 1 would-be Live Photo edge", stats)
	}
	if checker.calls != 2 {
		t.Errorf("dry run made %d check-content calls, want 2 (it still resolves)", checker.calls)
	}
}

func TestSyncLivePhotosOffSkipsPairing(t *testing.T) {
	lib, checker := resolvedLiveLibrary(t)
	att := &fakeAttacher{}
	stats := runSync(t, lib, checker, att, false) // LivePhotos unset
	if stats != (Stats{}) || len(att.payloads) != 0 || checker.calls != 0 {
		t.Errorf("stats = %+v, payloads = %d, checks = %d; want nothing counted or emitted", stats, len(att.payloads), checker.calls)
	}
}

func TestSyncLivePhotoTrashedHiddenRideInEvidence(t *testing.T) {
	a := live
	a.trashed, a.hidden = 1, 1
	lib := newLibrary(t, "", a)
	writeFile(t, originalPath(lib, a), "s")
	writeFile(t, videoPath(lib, a), "v")
	checker := &fakeChecker{results: map[string]branchdam.ContentCheckResult{
		hashOf(t, originalPath(lib, a)): found(stillNode),
		hashOf(t, videoPath(lib, a)):    found(videoNode),
	}}
	att := &fakeAttacher{}
	if stats := runLiveSync(t, lib, checker, att, false); stats.LiveEmitted != 1 {
		t.Fatalf("stats = %+v, want trashed/hidden Live Photo still emitted", stats)
	}
	var ev map[string]any
	_ = json.Unmarshal(att.payloads[0].EvidenceJSON, &ev)
	if ev["trashed"] != true || ev["hidden"] != true {
		t.Errorf("evidence = %v", ev)
	}
}

// TestSyncRegularPhotoNeverLivePhoto gives a regular photo (ZKINDSUBTYPE=0)
// everything a Live Photo has -- a video-half row and a _3.mov on disk --
// and checks it is never paired.
func TestSyncRegularPhotoNeverLivePhoto(t *testing.T) {
	regular := live
	regular.kindSubtype = 0
	lib := newLibrary(t, "", regular)
	writeFile(t, originalPath(lib, regular), "s")
	writeFile(t, videoPath(lib, regular), "v")
	checker := &fakeChecker{results: map[string]branchdam.ContentCheckResult{
		hashOf(t, originalPath(lib, regular)): found(stillNode),
		hashOf(t, videoPath(lib, regular)):    found(videoNode),
	}}
	att := &fakeAttacher{}
	stats := runLiveSync(t, lib, checker, att, false)
	if stats != (Stats{}) || len(att.payloads) != 0 || checker.calls != 0 {
		t.Errorf("stats = %+v, payloads = %d, checks = %d; want a regular photo never treated as a Live Photo",
			stats, len(att.payloads), checker.calls)
	}
}

func TestSyncLivePhotoSkips(t *testing.T) {
	// variant builds a library from a modified Live Photo with both halves
	// on disk and a checker resolving both.
	variant := func(t *testing.T, mod func(*asset)) (string, *fakeChecker) {
		a := live
		mod(&a)
		lib := newLibrary(t, "", a)
		writeFile(t, originalPath(lib, a), "still bytes")
		writeFile(t, videoPath(lib, a), "video bytes")
		return lib, &fakeChecker{results: map[string]branchdam.ContentCheckResult{
			hashOf(t, originalPath(lib, a)): found(stillNode),
			hashOf(t, videoPath(lib, a)):    found(videoNode),
		}}
	}
	tests := []struct {
		name  string
		setup func(t *testing.T) (string, *fakeChecker)
		want  Stats
	}{
		{
			name: "video .mov missing",
			setup: func(t *testing.T) (string, *fakeChecker) {
				lib, c := resolvedLiveLibrary(t)
				if err := os.Remove(videoPath(lib, live)); err != nil {
					t.Fatal(err)
				}
				return lib, c
			},
			want: Stats{LivePhotos: 1, LiveVideoMissing: 1},
		},
		{
			name:  "video row not local",
			setup: func(t *testing.T) (string, *fakeChecker) { return variant(t, func(a *asset) { a.videoLocal = 0 }) },
			want:  Stats{LivePhotos: 1, LiveVideoMissing: 1},
		},
		{
			name:  "no video row",
			setup: func(t *testing.T) (string, *fakeChecker) { return variant(t, func(a *asset) { a.videoRows = 0 }) },
			want:  Stats{LivePhotos: 1, LiveVideoRowCount: 1},
		},
		{
			name:  "two video rows",
			setup: func(t *testing.T) (string, *fakeChecker) { return variant(t, func(a *asset) { a.videoRows = 2 }) },
			want:  Stats{LivePhotos: 1, LiveVideoRowCount: 1},
		},
		{
			name: "still file missing",
			setup: func(t *testing.T) (string, *fakeChecker) {
				lib, c := resolvedLiveLibrary(t)
				if err := os.Remove(originalPath(lib, live)); err != nil {
					t.Fatal(err)
				}
				return lib, c
			},
			want: Stats{LivePhotos: 1, LiveStillMissing: 1},
		},
		{
			name:  "still master not local",
			setup: func(t *testing.T) (string, *fakeChecker) { return variant(t, func(a *asset) { a.masterLocal = 0 }) },
			want:  Stats{LivePhotos: 1, LiveStillMissing: 1},
		},
		{
			name:  "no still master row",
			setup: func(t *testing.T) (string, *fakeChecker) { return variant(t, func(a *asset) { a.masterLocal = -1 }) },
			want:  Stats{LivePhotos: 1, LiveStillMissing: 1},
		},
		{
			name: "still unresolved",
			setup: func(t *testing.T) (string, *fakeChecker) {
				lib, c := resolvedLiveLibrary(t)
				delete(c.results, hashOf(t, originalPath(lib, live)))
				return lib, c
			},
			want: Stats{LivePhotos: 1, LiveStillUnresolved: 1},
		},
		{
			name: "video unresolved",
			setup: func(t *testing.T) (string, *fakeChecker) {
				lib, c := resolvedLiveLibrary(t)
				delete(c.results, hashOf(t, videoPath(lib, live)))
				return lib, c
			},
			want: Stats{LivePhotos: 1, LiveVideoUnresolved: 1},
		},
		{
			name: "PossibleMatch alone never resolves the still",
			setup: func(t *testing.T) (string, *fakeChecker) {
				lib, c := resolvedLiveLibrary(t)
				c.results[hashOf(t, originalPath(lib, live))] = branchdam.ContentCheckResult{PossibleMatch: true, NodeUUID: stillNode}
				return lib, c
			},
			want: Stats{LivePhotos: 1, LiveStillUnresolved: 1},
		},
		{
			name: "PossibleMatch alone never resolves the video",
			setup: func(t *testing.T) (string, *fakeChecker) {
				lib, c := resolvedLiveLibrary(t)
				c.results[hashOf(t, videoPath(lib, live))] = branchdam.ContentCheckResult{PossibleMatch: true, NodeUUID: videoNode}
				return lib, c
			},
			want: Stats{LivePhotos: 1, LiveVideoUnresolved: 1},
		},
		{
			name: "video resolves to the still's own node",
			setup: func(t *testing.T) (string, *fakeChecker) {
				lib, c := resolvedLiveLibrary(t)
				c.results[hashOf(t, videoPath(lib, live))] = found(stillNode)
				return lib, c
			},
			want: Stats{LivePhotos: 1, LiveVideoUnresolved: 1},
		},
		{
			name: "check-content error is an error, not unresolved",
			setup: func(t *testing.T) (string, *fakeChecker) {
				lib, c := resolvedLiveLibrary(t)
				c.err = errors.New("server down")
				return lib, c
			},
			want: Stats{LivePhotos: 1, LiveErrors: 1},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			lib, checker := tt.setup(t)
			att := &fakeAttacher{}
			got := runLiveSync(t, lib, checker, att, false)
			if got != tt.want {
				t.Errorf("stats = %+v, want %+v", got, tt.want)
			}
			if len(att.payloads) != 0 {
				t.Errorf("emitted %d edge(s), want none", len(att.payloads))
			}
		})
	}
}

func TestSyncLivePhotoPostErrorCounted(t *testing.T) {
	lib, checker := resolvedLiveLibrary(t)
	stats := runLiveSync(t, lib, checker, &fakeAttacher{err: errors.New("503")}, false)
	if stats.LiveErrors != 1 || stats.LiveEmitted != 0 || stats.Errors != 0 {
		t.Errorf("stats = %+v, want one Live Photo error and nothing emitted", stats)
	}
}

// TestSyncEditsAndLivePhotosOnePass runs an edited photo and a Live Photo in
// the same pass: each is counted only in its own identity, and both edges
// are emitted with their own tier.
func TestSyncEditsAndLivePhotosOnePass(t *testing.T) {
	lib := newLibrary(t, "", edited, live)
	writeFile(t, originalPath(lib, edited), "original bytes")
	writeFile(t, renderPath(lib, edited, "jpeg"), "rendered bytes")
	writeFile(t, originalPath(lib, live), "still bytes")
	writeFile(t, videoPath(lib, live), "video bytes")
	checker := &fakeChecker{results: map[string]branchdam.ContentCheckResult{
		hashOf(t, originalPath(lib, edited)):       found(origNode),
		hashOf(t, renderPath(lib, edited, "jpeg")): found(renderNode),
		hashOf(t, originalPath(lib, live)):         found(stillNode),
		hashOf(t, videoPath(lib, live)):            found(videoNode),
	}}
	att := &fakeAttacher{}
	got := runLiveSync(t, lib, checker, att, false)
	want := Stats{EditedAssets: 1, Emitted: 1, LivePhotos: 1, LiveEmitted: 1}
	if got != want {
		t.Fatalf("stats = %+v, want %+v", got, want)
	}
	if len(att.payloads) != 2 || att.payloads[0].Tier != 2 || att.payloads[1].Tier != 1 {
		t.Errorf("payloads = %+v, want the tier-2 edit edge then the tier-1 Live Photo edge", att.payloads)
	}
}
