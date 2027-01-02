package applephotos

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"testing"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
)

// fakeChecker answers check-content from a map of BLAKE3 hex -> result. An
// unknown hash is "not found".
type fakeChecker struct {
	results map[string]branchdam.ContentCheckResult
	err     error
	calls   int
}

func (f *fakeChecker) CheckContent(_ context.Context, q branchdam.ContentCheckQuery) (branchdam.ContentCheckResult, error) {
	f.calls++
	if f.err != nil {
		return branchdam.ContentCheckResult{}, f.err
	}
	if q.FastHash != "" || q.SizeBytes != 0 || q.FullHash == "" {
		return branchdam.ContentCheckResult{}, errors.New("fakeChecker: want a fullHash-only query")
	}
	return f.results[q.FullHash], nil
}

type fakeAttacher struct {
	payloads []branchdam.EdgeAttachedPayload
	agentIDs []string
	err      error
}

func (f *fakeAttacher) PostEdgeAttached(_ context.Context, agentID string, p branchdam.EdgeAttachedPayload) (*branchdam.EventResponse, error) {
	if f.err != nil {
		return nil, f.err
	}
	f.payloads = append(f.payloads, p)
	f.agentIDs = append(f.agentIDs, agentID)
	return &branchdam.EventResponse{}, nil
}

func quietLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func hashOf(t *testing.T, path string) string {
	t.Helper()
	h, _, err := fileBLAKE3(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func found(uuid string) branchdam.ContentCheckResult {
	return branchdam.ContentCheckResult{Found: true, NodeUUID: uuid}
}

const (
	origNode   = "0198f2c1-2e3a-7c9e-8b1a-0000000000a1"
	renderNode = "0198f2c1-2e3a-7c9e-8b1a-0000000000b2"
)

// resolvedLibrary builds a library with the edited asset, its original and
// a single render on disk, and a checker that resolves both.
func resolvedLibrary(t *testing.T) (string, *fakeChecker) {
	t.Helper()
	lib := newLibrary(t, "", edited)
	writeFile(t, originalPath(lib, edited), "original bytes")
	writeFile(t, renderPath(lib, edited, "jpeg"), "rendered bytes")
	// The adjustment plist next to the render is not a media file.
	writeFile(t, plistPath(lib, edited), "plist")
	checker := &fakeChecker{results: map[string]branchdam.ContentCheckResult{
		hashOf(t, originalPath(lib, edited)):       found(origNode),
		hashOf(t, renderPath(lib, edited, "jpeg")): found(renderNode),
	}}
	return lib, checker
}

func runSync(t *testing.T, lib string, checker ContentChecker, attacher EdgeAttacher, dryRun bool) Stats {
	t.Helper()
	s := &Syncer{
		Library: mustOpen(t, lib),
		Checker: checker,
		Client:  attacher,
		AgentID: "agent-1",
		DryRun:  dryRun,
		Logger:  quietLogger(),
	}
	stats, err := s.Sync(context.Background())
	if err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if stats.Accounted() != stats.EditedAssets {
		t.Errorf("Stats identity broken: %+v accounts for %d of %d edited assets", stats, stats.Accounted(), stats.EditedAssets)
	}
	return stats
}

func TestSyncEmitsOneEdgeWhenBothResolve(t *testing.T) {
	lib, checker := resolvedLibrary(t)
	att := &fakeAttacher{}
	stats := runSync(t, lib, checker, att, false)

	if stats.EditedAssets != 1 || stats.Emitted != 1 || len(att.payloads) != 1 {
		t.Fatalf("stats = %+v, payloads = %d; want exactly one emitted edge", stats, len(att.payloads))
	}
	p := att.payloads[0]
	if err := branchdam.ValidateEdgeAttached(p); err != nil {
		t.Errorf("emitted payload fails validation: %v", err)
	}
	if p.SourceNodeUUID != origNode || p.TargetNodeUUID != renderNode {
		t.Errorf("source/target = %s/%s, want original %s -> render %s", p.SourceNodeUUID, p.TargetNodeUUID, origNode, renderNode)
	}
	if p.RelationshipType != branchdam.RelationshipDerivedFrom || p.Tier != 2 || p.Confidence != 0.89 || p.Resolver != "apple_photos_library" {
		t.Errorf("payload = %+v", p)
	}
	if att.agentIDs[0] != "agent-1" {
		t.Errorf("agentID = %q", att.agentIDs[0])
	}

	var ev map[string]any
	if err := json.Unmarshal(p.EvidenceJSON, &ev); err != nil {
		t.Fatalf("evidence is not a JSON object: %v", err)
	}
	want := map[string]any{
		"schemaMapping":    "photos-model19607",
		"libraryPath":      lib,
		"assetUuid":        edited.uuid,
		"originalFilename": "IMG_0001.JPG",
		"originalPath":     originalPath(lib, edited),
		"renderPath":       renderPath(lib, edited, "jpeg"),
		"matchRule":        "photos-adjustment",
		"editorBundleId":   "com.apple.Photos",
		"dateCreatedUnix":  float64(786000000 + appleEpochOffset),
		"trashed":          false,
		"hidden":           false,
	}
	for k, v := range want {
		if ev[k] != v {
			t.Errorf("evidence[%q] = %v, want %v", k, ev[k], v)
		}
	}
	if len(ev) != len(want) {
		t.Errorf("evidence has %d fields, want %d: %v", len(ev), len(want), ev)
	}
}

func TestSyncDryRunPostsNothing(t *testing.T) {
	lib, checker := resolvedLibrary(t)
	stats := runSync(t, lib, checker, nil, true)
	if stats.Emitted != 1 {
		t.Errorf("dry run stats = %+v, want 1 would-be edge", stats)
	}
	if checker.calls != 2 {
		t.Errorf("dry run made %d check-content calls, want 2 (it still resolves)", checker.calls)
	}
}

func TestSyncTrashedHiddenRideInEvidence(t *testing.T) {
	a := edited
	a.trashed, a.hidden, a.editor = 1, 1, "com.example.editor"
	lib := newLibrary(t, "", a)
	writeFile(t, originalPath(lib, a), "o")
	writeFile(t, renderPath(lib, a, "heic"), "r")
	checker := &fakeChecker{results: map[string]branchdam.ContentCheckResult{
		hashOf(t, originalPath(lib, a)):       found(origNode),
		hashOf(t, renderPath(lib, a, "heic")): found(renderNode),
	}}
	att := &fakeAttacher{}
	if stats := runSync(t, lib, checker, att, false); stats.Emitted != 1 {
		t.Fatalf("stats = %+v, want trashed/hidden asset still emitted", stats)
	}
	var ev map[string]any
	_ = json.Unmarshal(att.payloads[0].EvidenceJSON, &ev)
	if ev["trashed"] != true || ev["hidden"] != true || ev["editorBundleId"] != "com.example.editor" {
		t.Errorf("evidence = %v", ev)
	}
}

func TestSyncSkips(t *testing.T) {
	tests := []struct {
		name  string
		setup func(t *testing.T) (string, *fakeChecker)
		want  Stats
	}{
		{
			name: "render file missing",
			setup: func(t *testing.T) (string, *fakeChecker) {
				lib := newLibrary(t, "", edited)
				writeFile(t, originalPath(lib, edited), "o")
				return lib, &fakeChecker{}
			},
			want: Stats{EditedAssets: 1, RenderMissing: 1},
		},
		{
			name: "render directory exists but holds only the plist",
			setup: func(t *testing.T) (string, *fakeChecker) {
				lib := newLibrary(t, "", edited)
				writeFile(t, originalPath(lib, edited), "o")
				writeFile(t, plistPath(lib, edited), "p")
				return lib, &fakeChecker{}
			},
			want: Stats{EditedAssets: 1, RenderMissing: 1},
		},
		{
			name: "render row not local",
			setup: func(t *testing.T) (string, *fakeChecker) {
				a := edited
				a.renderLocal = 0
				lib := newLibrary(t, "", a)
				writeFile(t, originalPath(lib, a), "o")
				writeFile(t, renderPath(lib, a, "jpeg"), "r")
				return lib, &fakeChecker{}
			},
			want: Stats{EditedAssets: 1, RenderMissing: 1},
		},
		{
			name: "two render files",
			setup: func(t *testing.T) (string, *fakeChecker) {
				lib := newLibrary(t, "", edited)
				writeFile(t, originalPath(lib, edited), "o")
				writeFile(t, renderPath(lib, edited, "jpeg"), "r1")
				writeFile(t, renderPath(lib, edited, "heic"), "r2")
				return lib, &fakeChecker{}
			},
			want: Stats{EditedAssets: 1, RenderAmbiguous: 1},
		},
		{
			name: "two render rows",
			setup: func(t *testing.T) (string, *fakeChecker) {
				a := edited
				a.renderRows = 1
				lib := newLibrary(t, "", a)
				writeFile(t, originalPath(lib, a), "o")
				writeFile(t, renderPath(lib, a, "jpeg"), "r")
				return lib, &fakeChecker{}
			},
			want: Stats{EditedAssets: 1, RenderAmbiguous: 1},
		},
		{
			name: "original file missing",
			setup: func(t *testing.T) (string, *fakeChecker) {
				lib := newLibrary(t, "", edited)
				writeFile(t, renderPath(lib, edited, "jpeg"), "r")
				return lib, &fakeChecker{}
			},
			want: Stats{EditedAssets: 1, OriginalMissing: 1},
		},
		{
			name: "original master not local",
			setup: func(t *testing.T) (string, *fakeChecker) {
				a := edited
				a.masterLocal = 0
				lib := newLibrary(t, "", a)
				writeFile(t, originalPath(lib, a), "o")
				writeFile(t, renderPath(lib, a, "jpeg"), "r")
				return lib, &fakeChecker{}
			},
			want: Stats{EditedAssets: 1, OriginalMissing: 1},
		},
		{
			name: "no master row",
			setup: func(t *testing.T) (string, *fakeChecker) {
				a := edited
				a.masterLocal = -1
				lib := newLibrary(t, "", a)
				return lib, &fakeChecker{}
			},
			want: Stats{EditedAssets: 1, OriginalMissing: 1},
		},
		{
			name: "original unresolved",
			setup: func(t *testing.T) (string, *fakeChecker) {
				lib, c := resolvedLibrary(t)
				delete(c.results, hashOf(t, originalPath(lib, edited)))
				return lib, c
			},
			want: Stats{EditedAssets: 1, OriginalUnresolved: 1},
		},
		{
			name: "render unresolved",
			setup: func(t *testing.T) (string, *fakeChecker) {
				lib, c := resolvedLibrary(t)
				delete(c.results, hashOf(t, renderPath(lib, edited, "jpeg")))
				return lib, c
			},
			want: Stats{EditedAssets: 1, RenderUnresolved: 1},
		},
		{
			name: "PossibleMatch alone never resolves",
			setup: func(t *testing.T) (string, *fakeChecker) {
				lib, c := resolvedLibrary(t)
				c.results[hashOf(t, originalPath(lib, edited))] = branchdam.ContentCheckResult{PossibleMatch: true, NodeUUID: origNode}
				return lib, c
			},
			want: Stats{EditedAssets: 1, OriginalUnresolved: 1},
		},
		{
			name: "Found without a node UUID never resolves",
			setup: func(t *testing.T) (string, *fakeChecker) {
				lib, c := resolvedLibrary(t)
				c.results[hashOf(t, renderPath(lib, edited, "jpeg"))] = branchdam.ContentCheckResult{Found: true}
				return lib, c
			},
			want: Stats{EditedAssets: 1, RenderUnresolved: 1},
		},
		{
			name: "render resolves to the original's own node",
			setup: func(t *testing.T) (string, *fakeChecker) {
				lib, c := resolvedLibrary(t)
				c.results[hashOf(t, renderPath(lib, edited, "jpeg"))] = found(origNode)
				return lib, c
			},
			want: Stats{EditedAssets: 1, RenderUnresolved: 1},
		},
		{
			name: "check-content error is an error, not unresolved",
			setup: func(t *testing.T) (string, *fakeChecker) {
				lib, c := resolvedLibrary(t)
				c.err = errors.New("server down")
				return lib, c
			},
			want: Stats{EditedAssets: 1, Errors: 1},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			lib, checker := tt.setup(t)
			att := &fakeAttacher{}
			got := runSync(t, lib, checker, att, false)
			if got != tt.want {
				t.Errorf("stats = %+v, want %+v", got, tt.want)
			}
			if len(att.payloads) != 0 {
				t.Errorf("emitted %d edge(s), want none", len(att.payloads))
			}
		})
	}
}

func TestSyncPostErrorCounted(t *testing.T) {
	lib, checker := resolvedLibrary(t)
	stats := runSync(t, lib, checker, &fakeAttacher{err: errors.New("503")}, false)
	if stats.Errors != 1 || stats.Emitted != 0 {
		t.Errorf("stats = %+v, want one error and nothing emitted", stats)
	}
}

// TestSyncMixedIdentity runs several assets with different outcomes in one
// pass and checks every one lands in exactly one bucket.
func TestSyncMixedIdentity(t *testing.T) {
	missingRender := edited
	missingRender.pk, missingRender.uuid = 2, "B0000000-0000-4000-8000-000000000002"
	unresolved := edited
	unresolved.pk, unresolved.uuid = 3, "C0000000-0000-4000-8000-000000000003"

	lib := newLibrary(t, "", edited, missingRender, unresolved)
	for _, a := range []asset{edited, missingRender, unresolved} {
		writeFile(t, originalPath(lib, a), "orig "+a.uuid)
	}
	writeFile(t, renderPath(lib, edited, "jpeg"), "render 1")
	writeFile(t, renderPath(lib, unresolved, "jpeg"), "render 3")
	checker := &fakeChecker{results: map[string]branchdam.ContentCheckResult{
		hashOf(t, originalPath(lib, edited)):       found(origNode),
		hashOf(t, renderPath(lib, edited, "jpeg")): found(renderNode),
	}}
	att := &fakeAttacher{}
	got := runSync(t, lib, checker, att, false)
	want := Stats{EditedAssets: 3, Emitted: 1, RenderMissing: 1, OriginalUnresolved: 1}
	if got != want {
		t.Errorf("stats = %+v, want %+v", got, want)
	}
}

// TestFileBLAKE3KnownVector pins the digest format check-content expects
// (lowercase hex of the 32-byte BLAKE3) against the published empty-input
// vector, independently of the code under test.
func TestFileBLAKE3KnownVector(t *testing.T) {
	path := filepath.Join(t.TempDir(), "empty")
	writeFile(t, path, "")
	const want = "af1349b9f5f9a1a6a0404dea36dcc9499bcb25c9adc112b7cc9a93cae41f3262" // pragma: allowlist secret
	if got := hashOf(t, path); got != want {
		t.Errorf("fileBLAKE3(empty) = %s, want %s", got, want)
	}
}

func TestIsPathElement(t *testing.T) {
	for s, want := range map[string]bool{
		"A": true, "A.jpeg": true, "": false, ".": false, "..": false, "a/b": false, `a\b`: false,
	} {
		if got := isPathElement(s); got != want {
			t.Errorf("isPathElement(%q) = %v, want %v", s, got, want)
		}
	}
}

type cancelingAttacher struct {
	cancel context.CancelFunc
}

func (c *cancelingAttacher) PostEdgeAttached(ctx context.Context, _ string, _ branchdam.EdgeAttachedPayload) (*branchdam.EventResponse, error) {
	c.cancel()
	return nil, ctx.Err()
}

func TestSyncSurfacesContextCancellationOnLastAsset(t *testing.T) {
	lib, checker := resolvedLibrary(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	s := &Syncer{
		Library: mustOpen(t, lib),
		Checker: checker,
		Client:  &cancelingAttacher{cancel: cancel},
		AgentID: "agent-1",
		Logger:  quietLogger(),
	}
	if _, err := s.Sync(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Sync err = %v, want context.Canceled", err)
	}
}
