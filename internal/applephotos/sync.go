package applephotos

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/zeebo/blake3"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
	"github.com/s3ntin3l8/branchdam-agent/internal/nodeindex"
)

// Tier, Confidence and the relationship are the same conservative values
// luminar-sync uses: Confidence sits below branchDAM's tier-2 auto-accept
// threshold (0.90), so every edge lands in the human audit queue. Changing
// them needs a server-side data-correction migration for edges already
// written.
const (
	Tier             = 2
	Confidence       = 0.89
	RelationshipType = branchdam.RelationshipDerivedFrom
	ResolverName     = "apple_photos_library"
	// MatchRule records that the pair comes from Photos' own adjustment
	// state (ZADJUSTMENTSSTATE plus the render resource row), not from a
	// filename guess.
	MatchRule = "photos-adjustment"
)

// renderSuffix is the full-size render's file-name stem after the asset
// UUID: resources/renders/<ZDIRECTORY>/<ZUUID>_1_201_a.<ext>. The
// extension is deliberately not fixed (a JPEG original rendered to .jpeg;
// a HEIC original's render extension is unobserved).
const renderSuffix = "_1_201_a."

// Variables so a test can count directory listings and file reads.
var (
	readDir  = os.ReadDir
	openFile = os.Open
)

// EdgeAttacher is the subset of *branchdam.Client Syncer posts edges with.
type EdgeAttacher interface {
	PostEdgeAttached(ctx context.Context, agentID string, payload branchdam.EdgeAttachedPayload) (*branchdam.EventResponse, error)
}

// ContentChecker is the subset of *branchdam.Client Syncer resolves a file's
// node with (GET /api/v1/agent/check-content?fullHash=...).
type ContentChecker interface {
	CheckContent(ctx context.Context, q branchdam.ContentCheckQuery) (branchdam.ContentCheckResult, error)
}

// Stats summarizes one Sync run. Every edited asset lands in exactly one
// bucket, so
//
//	EditedAssets == Emitted + OriginalMissing + RenderMissing + RenderAmbiguous
//	              + OriginalUnresolved + RenderUnresolved + Errors
//
// holds after a complete Sync (Accounted returns the right-hand side).
// Likewise every Live Photo lands in exactly one Live* bucket, so
//
//	LivePhotos == LiveEmitted + LiveStillMissing + LiveVideoRowCount
//	            + LiveVideoMissing + LiveStillUnresolved + LiveVideoUnresolved
//	            + LiveErrors
//
// (LiveAccounted returns the right-hand side). The Live* fields stay zero
// when Syncer.LivePhotos is off. A Sync stopped early by its context
// returns partial counts.
type Stats struct {
	EditedAssets       int // rows DefaultLibraryQuery returned
	OriginalMissing    int // no single local master resource, or the originals/ file is absent
	RenderMissing      int // no local render resource row, or no <UUID>_1_201_a.* file on disk
	RenderAmbiguous    int // more than one render resource row or more than one render file
	OriginalUnresolved int // branchDAM holds no live node with the original's BLAKE3
	RenderUnresolved   int // branchDAM holds no live node with the render's BLAKE3
	Emitted            int // edges posted (or, in a dry run, that would have been)
	Errors             int // I/O, check-content, validation or post failures

	LivePhotos          int // rows LivePhotoQuery returned
	LiveStillMissing    int // no single local still master row, or the originals/ still is absent
	LiveVideoRowCount   int // not exactly one video-half resource row
	LiveVideoMissing    int // the video row is not local, or no <UUID>_3.mov on disk
	LiveStillUnresolved int // branchDAM holds no live node with the still's BLAKE3
	LiveVideoUnresolved int // branchDAM holds no live node with the video's BLAKE3
	LiveEmitted         int // Live Photo edges posted (or, in a dry run, that would have been)
	LiveErrors          int // I/O, check-content, validation or post failures on a Live Photo
}

// Accounted returns the sum of every outcome bucket, which equals
// EditedAssets after a complete Sync.
func (s Stats) Accounted() int {
	return s.Emitted + s.OriginalMissing + s.RenderMissing + s.RenderAmbiguous +
		s.OriginalUnresolved + s.RenderUnresolved + s.Errors
}

// LiveAccounted returns the sum of every Live Photo outcome bucket, which
// equals LivePhotos after a complete Sync.
func (s Stats) LiveAccounted() int {
	return s.LiveEmitted + s.LiveStillMissing + s.LiveVideoRowCount + s.LiveVideoMissing +
		s.LiveStillUnresolved + s.LiveVideoUnresolved + s.LiveErrors
}

// evidence is the evidenceJson object stamped onto every emitted edge.
type evidence struct {
	SchemaMapping    string `json:"schemaMapping"`
	LibraryPath      string `json:"libraryPath"`
	AssetUUID        string `json:"assetUuid"`
	OriginalFilename string `json:"originalFilename"`
	OriginalPath     string `json:"originalPath"`
	RenderPath       string `json:"renderPath"`
	MatchRule        string `json:"matchRule"`
	EditorBundleID   string `json:"editorBundleId"`
	DateCreatedUnix  int64  `json:"dateCreatedUnix"` // ZDATECREATED as Unix seconds
	Trashed          bool   `json:"trashed"`
	Hidden           bool   `json:"hidden"`
}

// Syncer links each edited photo's full-size render to its original. Both
// files are hashed (BLAKE3) and resolved by content through check-content;
// an edge is emitted only when BOTH resolve to a live node, because
// branchDAM's applyEdgeAttached resolves both node UUIDs and an unknown one
// silently burns the event's retry budget (docs/luminar-catalog.md, "Node
// resolution scope").
//
// With LivePhotos set, the same run also links each Live Photo's video half
// to its still (see syncLivePhoto).
//
// Trashed and hidden assets are not filtered out; their state rides in the
// evidence, as luminar-sync's sourceTrashed/editTrashed does.
type Syncer struct {
	Library    *Library
	Checker    ContentChecker
	Client     EdgeAttacher // unused (may be nil) when DryRun
	AgentID    string
	DryRun     bool
	LivePhotos bool // also pair Live Photo stills with their video halves
	Logger     *slog.Logger
	// Hashes carries file digests between passes, so an unchanged file is
	// read once. Nil hashes every file each time it is resolved.
	Hashes *nodeindex.HashCache
}

func (s *Syncer) logger() *slog.Logger {
	if s.Logger != nil {
		return s.Logger
	}
	return slog.Default()
}

// Sync reads every edited asset and emits one DERIVED_FROM edge per asset
// whose original and render both resolve; then, with LivePhotos set, it
// reads every Live Photo and emits one DERIVED_FROM edge per Live Photo
// whose still and video half both resolve. Every skip is counted and
// logged. A per-asset failure is counted in Stats.Errors (or
// Stats.LiveErrors) and the run continues; the returned error is only for a
// failure that stops the run (a query, or a canceled context).
func (s *Syncer) Sync(ctx context.Context) (Stats, error) {
	assets, err := s.Library.EditedAssets(ctx)
	if err != nil {
		return Stats{}, err
	}
	stats := Stats{EditedAssets: len(assets)}
	renders := make(renderDirs)
	for _, a := range assets {
		if err := ctx.Err(); err != nil {
			return stats, err
		}
		s.syncOne(ctx, a, renders, &stats)
	}
	if err := ctx.Err(); err != nil {
		return stats, err
	}
	if !s.LivePhotos {
		return stats, nil
	}
	live, err := s.Library.LivePhotoAssets(ctx)
	if err != nil {
		return stats, err
	}
	stats.LivePhotos = len(live)
	for _, a := range live {
		if err := ctx.Err(); err != nil {
			return stats, err
		}
		s.syncLivePhoto(ctx, a, &stats)
	}
	if err := ctx.Err(); err != nil {
		return stats, err
	}
	return stats, nil
}

// syncOne puts asset a into exactly one Stats bucket.
func (s *Syncer) syncOne(ctx context.Context, a EditedAsset, renders renderDirs, stats *Stats) {
	log := s.logger().With("assetUuid", a.UUID)
	lib := s.Library.Path()

	if !isPathElement(a.Directory) || !isPathElement(a.FileName) || !isPathElement(a.UUID) {
		stats.Errors++
		log.Error("applephotos-sync: asset has an unusable directory, filename or UUID",
			"directory", a.Directory, "fileName", a.FileName)
		return
	}

	// 1. The original.
	if a.MasterCount != 1 || !a.MasterLocal {
		stats.OriginalMissing++
		log.Info("applephotos-sync: skipping asset, original is not a single local master",
			"masterRows", a.MasterCount, "local", a.MasterLocal)
		return
	}
	originalPath := filepath.Join(lib, "originals", a.Directory, a.FileName)
	if fi, err := os.Stat(originalPath); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			stats.OriginalMissing++
			log.Info("applephotos-sync: skipping asset, original file is missing", "originalPath", originalPath)
			return
		}
		stats.Errors++
		log.Error("applephotos-sync: stat original", "originalPath", originalPath, "err", err)
		return
	} else if !fi.Mode().IsRegular() {
		stats.OriginalMissing++
		log.Info("applephotos-sync: skipping asset, original is not a regular file", "originalPath", originalPath)
		return
	}

	// 2. The render.
	if a.RenderCount > 1 {
		stats.RenderAmbiguous++
		log.Info("applephotos-sync: skipping asset, more than one full-size render row", "renderRows", a.RenderCount)
		return
	}
	if a.RenderCount == 0 || !a.RenderLocal {
		stats.RenderMissing++
		log.Info("applephotos-sync: skipping asset, no local full-size render row",
			"renderRows", a.RenderCount, "local", a.RenderLocal)
		return
	}
	renderDir := filepath.Join(lib, "resources", "renders", a.Directory)
	matches, err := renders.find(renderDir, a.UUID)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			stats.RenderMissing++
			log.Info("applephotos-sync: skipping asset, render directory is missing", "renderDir", renderDir)
			return
		}
		stats.Errors++
		log.Error("applephotos-sync: list render directory", "renderDir", renderDir, "err", err)
		return
	}
	switch len(matches) {
	case 0:
		stats.RenderMissing++
		log.Info("applephotos-sync: skipping asset, render file is missing",
			"renderDir", renderDir, "pattern", a.UUID+renderSuffix+"*")
		return
	case 1:
	default:
		stats.RenderAmbiguous++
		log.Info("applephotos-sync: skipping asset, more than one render file", "renders", matches)
		return
	}
	renderPath := matches[0]
	// The listing may be as old as the pass, so Photos may have removed the
	// render since.
	if fi, err := os.Stat(renderPath); errors.Is(err, fs.ErrNotExist) {
		stats.RenderMissing++
		log.Info("applephotos-sync: skipping asset, render file is missing", "renderPath", renderPath)
		return
	} else if err == nil && a.RenderLength > 0 && fi.Size() != a.RenderLength {
		log.Warn("applephotos-sync: render file size differs from its resource row's ZDATALENGTH",
			"renderPath", renderPath, "size", fi.Size(), "dataLength", a.RenderLength)
	}

	// 3. Resolve the original by content. The render is hashed only if the
	// original resolves: without it no edge can be emitted.
	originalUUID, ok, err := s.resolve(ctx, originalPath)
	if err != nil {
		stats.Errors++
		log.Error("applephotos-sync: resolve original", "originalPath", originalPath, "err", err)
		return
	}
	if !ok {
		stats.OriginalUnresolved++
		log.Info("applephotos-sync: skipping asset, branchDAM has no live node with the original's content", "originalPath", originalPath)
		return
	}

	// 4. Resolve the render by content.
	renderUUID, ok, err := s.resolve(ctx, renderPath)
	if err != nil {
		stats.Errors++
		log.Error("applephotos-sync: resolve render", "renderPath", renderPath, "err", err)
		return
	}
	if !ok {
		stats.RenderUnresolved++
		log.Info("applephotos-sync: skipping asset, branchDAM has no live node with the render's content", "renderPath", renderPath)
		return
	}

	// An original and render with identical content resolve to the same
	// node; a DERIVED_FROM edge from a node to itself is meaningless.
	if renderUUID == originalUUID {
		stats.RenderUnresolved++
		log.Info("applephotos-sync: skipping asset, render resolves to the original's own node",
			"nodeUuid", originalUUID, "renderPath", renderPath)
		return
	}

	// 5. Emit.
	evJSON, err := json.Marshal(evidence{
		SchemaMapping:    SchemaMappingVersion,
		LibraryPath:      lib,
		AssetUUID:        a.UUID,
		OriginalFilename: a.OriginalFileName,
		OriginalPath:     originalPath,
		RenderPath:       renderPath,
		MatchRule:        MatchRule,
		EditorBundleID:   a.EditorBundleID,
		DateCreatedUnix:  a.CreatedUnix(),
		Trashed:          a.Trashed,
		Hidden:           a.Hidden,
	})
	if err != nil {
		stats.Errors++
		log.Error("applephotos-sync: marshal evidence", "err", err)
		return
	}
	payload := branchdam.EdgeAttachedPayload{
		// Source = the original (graph parent), target = the render (graph
		// child): branchDAM's DERIVED_FROM convention.
		SourceNodeUUID:   originalUUID,
		TargetNodeUUID:   renderUUID,
		RelationshipType: RelationshipType,
		Confidence:       Confidence,
		Tier:             Tier,
		Resolver:         ResolverName,
		EvidenceJSON:     evJSON,
	}
	if err := branchdam.ValidateEdgeAttached(payload); err != nil {
		stats.Errors++
		log.Error("applephotos-sync: edge payload failed validation", "err", err)
		return
	}
	if s.DryRun {
		stats.Emitted++
		log.Info("applephotos-sync: (dry run) would emit edge",
			"sourceNodeUuid", originalUUID, "targetNodeUuid", renderUUID,
			"originalPath", originalPath, "renderPath", renderPath)
		return
	}
	if _, err := s.Client.PostEdgeAttached(ctx, s.AgentID, payload); err != nil {
		stats.Errors++
		log.Error("applephotos-sync: PostEdgeAttached failed",
			"sourceNodeUuid", originalUUID, "targetNodeUuid", renderUUID, "err", err)
		return
	}
	stats.Emitted++
	log.Info("applephotos-sync: emitted edge",
		"sourceNodeUuid", originalUUID, "targetNodeUuid", renderUUID,
		"originalPath", originalPath, "renderPath", renderPath)
}

// resolve hashes path with BLAKE3 and asks branchDAM for a node with that
// content. Only Found with a non-empty NodeUUID in a live lifecycle state
// resolves; PossibleMatch alone never does. The server is asked on every
// pass, even for a cached digest, because a node's state can change.
func (s *Syncer) resolve(ctx context.Context, path string) (string, bool, error) {
	hash, err := s.digest(ctx, path)
	if err != nil {
		return "", false, err
	}
	res, err := s.Checker.CheckContent(ctx, branchdam.ContentCheckQuery{FullHash: hash})
	if err != nil {
		return "", false, fmt.Errorf("check-content for %s: %w", path, err)
	}
	if !res.Found || res.NodeUUID == "" || !nodeindex.IsLiveLifecycleState(res.LifecycleState) {
		return "", false, nil
	}
	return res.NodeUUID, true, nil
}

// digest returns path's BLAKE3, from Hashes while the file keeps the size and
// mtime it was hashed with.
func (s *Syncer) digest(ctx context.Context, path string) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if hash, ok := s.Hashes.Digest(path, info); ok {
		return hash, nil
	}
	hash, info, err := fileBLAKE3(ctx, path)
	if err != nil {
		return "", err
	}
	if info != nil {
		s.Hashes.PutDigest(path, info, hash)
	}
	return hash, nil
}

// fileBLAKE3 returns the lowercase hex BLAKE3 of the file at path, the same
// digest internal/ingest records as fullHash, and the stat of the file it
// read. The stat is nil when the file changed during the read, so the digest
// must not be cached. A done ctx stops the read.
func fileBLAKE3(ctx context.Context, path string) (string, fs.FileInfo, error) {
	f, err := openFile(path)
	if err != nil {
		return "", nil, err
	}
	defer func() { _ = f.Close() }()
	before, err := f.Stat()
	if err != nil {
		return "", nil, err
	}
	h := blake3.New()
	if _, err := io.Copy(h, ctxReader{ctx: ctx, r: f}); err != nil {
		return "", nil, fmt.Errorf("read %s: %w", path, err)
	}
	hash := hex.EncodeToString(h.Sum(nil))
	after, err := f.Stat()
	if err != nil || after.Size() != before.Size() || !after.ModTime().Equal(before.ModTime()) {
		return hash, nil, nil
	}
	return hash, after, nil
}

// ctxReader fails with ctx's error once ctx is done.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// renderDirs holds the render directory listings of one pass, so each shard
// directory is read once however many edited assets it holds.
type renderDirs map[string]renderListing

type renderListing struct {
	entries []os.DirEntry
	err     error
}

// find returns the regular files in dir named <uuid>_1_201_a.<ext>. It lists
// the directory rather than using filepath.Glob, which would misread glob
// metacharacters in the library path.
func (d renderDirs) find(dir, uuid string) ([]string, error) {
	listing, ok := d[dir]
	if !ok {
		listing.entries, listing.err = readDir(dir)
		d[dir] = listing
	}
	if listing.err != nil {
		return nil, listing.err
	}
	prefix := uuid + renderSuffix
	var out []string
	for _, e := range listing.entries {
		name := e.Name()
		if !strings.HasPrefix(name, prefix) || len(name) == len(prefix) || !e.Type().IsRegular() {
			continue
		}
		out = append(out, filepath.Join(dir, name))
	}
	return out, nil
}

// isPathElement reports whether s is a single, non-empty path element, so a
// value read from the database can never walk out of the library bundle.
func isPathElement(s string) bool {
	return s != "" && s != "." && s != ".." && !strings.ContainsAny(s, `/\`) && filepath.Base(s) == s
}
