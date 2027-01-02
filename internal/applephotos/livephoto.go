package applephotos

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
)

// Live Photo edges match branchdam-mobile's existing convention
// (iOS resolver ios_apple_live_photo_video; Android Motion Photos through
// MOTION_PHOTO_CONTAINS -> DERIVED_FROM): the video is DERIVED_FROM the
// still at confidence 1.00. branchDAM's media_edges table is unique on
// (source, target, relationship) with an upsert, so when mobile and the
// agent report the same pair the two edges merge into one.
//
// Tier 1 at 1.00 is not a heuristic: Photos records both files as resources
// of the one asset, and branchDAM auto-accepts tier 1 at >= 0.90. The edit
// edges (Tier, Confidence above) stay at tier 2 / 0.89.
const (
	LiveTier             = 1
	LiveConfidence       = 1.00
	LiveRelationshipType = branchdam.RelationshipDerivedFrom
	LiveResolverName     = "apple_photos_live_photo"
	// LiveMatchRule records that the pair comes from Photos' own resource
	// rows for one Live Photo asset, not from a filename guess.
	LiveMatchRule = "photos-live-pair"
)

// liveVideoSuffix is the video half's file name after the asset UUID:
// originals/<ZDIRECTORY>/<ZUUID>_3.mov.
const liveVideoSuffix = "_3.mov"

// liveEvidence is the evidenceJson object stamped onto every Live Photo
// edge.
type liveEvidence struct {
	SchemaMapping    string `json:"schemaMapping"`
	LibraryPath      string `json:"libraryPath"`
	AssetUUID        string `json:"assetUuid"`
	OriginalFilename string `json:"originalFilename"`
	StillPath        string `json:"stillPath"`
	VideoPath        string `json:"videoPath"`
	MatchRule        string `json:"matchRule"`
	MediaGroupUUID   string `json:"mediaGroupUuid"`
	Trashed          bool   `json:"trashed"`
	Hidden           bool   `json:"hidden"`
}

// statRegular reports whether path is an existing regular file. A missing
// file or a non-regular one is (false, nil); any other stat failure is an
// error.
func statRegular(path string) (bool, error) {
	fi, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	return fi.Mode().IsRegular(), nil
}

// syncLivePhoto puts Live Photo a into exactly one Live* Stats bucket. The
// checks run in a fixed order: still, video row count, video on disk, still
// resolution, video resolution, emit.
func (s *Syncer) syncLivePhoto(ctx context.Context, a LivePhotoAsset, stats *Stats) {
	log := s.logger().With("assetUuid", a.UUID, "kind", "livePhoto")
	lib := s.Library.Path()

	if !isPathElement(a.Directory) || !isPathElement(a.FileName) || !isPathElement(a.UUID) {
		stats.LiveErrors++
		log.Error("applephotos-sync: Live Photo has an unusable directory, filename or UUID",
			"directory", a.Directory, "fileName", a.FileName)
		return
	}

	// 1. The still.
	if a.StillCount != 1 || !a.StillLocal {
		stats.LiveStillMissing++
		log.Info("applephotos-sync: skipping Live Photo, still is not a single local master",
			"stillRows", a.StillCount, "local", a.StillLocal)
		return
	}
	stillPath := filepath.Join(lib, "originals", a.Directory, a.FileName)
	if ok, err := statRegular(stillPath); err != nil {
		stats.LiveErrors++
		log.Error("applephotos-sync: stat Live Photo still", "stillPath", stillPath, "err", err)
		return
	} else if !ok {
		stats.LiveStillMissing++
		log.Info("applephotos-sync: skipping Live Photo, still is missing or not a regular file", "stillPath", stillPath)
		return
	}

	// 2. The video half's resource row: exactly one, never a guess.
	if a.VideoCount != 1 {
		stats.LiveVideoRowCount++
		log.Info("applephotos-sync: skipping Live Photo, not exactly one video-half resource row",
			"videoRows", a.VideoCount)
		return
	}

	// 3. The video half on disk.
	if !a.VideoLocal {
		stats.LiveVideoMissing++
		log.Info("applephotos-sync: skipping Live Photo, video half is not local")
		return
	}
	videoPath := filepath.Join(lib, "originals", a.Directory, a.UUID+liveVideoSuffix)
	if ok, err := statRegular(videoPath); err != nil {
		stats.LiveErrors++
		log.Error("applephotos-sync: stat Live Photo video", "videoPath", videoPath, "err", err)
		return
	} else if !ok {
		stats.LiveVideoMissing++
		log.Info("applephotos-sync: skipping Live Photo, video half is missing or not a regular file", "videoPath", videoPath)
		return
	}
	if a.VideoLength > 0 {
		if fi, err := os.Stat(videoPath); err == nil && fi.Size() != a.VideoLength {
			log.Warn("applephotos-sync: video half's size differs from its resource row's ZDATALENGTH",
				"videoPath", videoPath, "size", fi.Size(), "dataLength", a.VideoLength)
		}
	}

	// 4. Resolve the still by content. The video is hashed only if the
	// still resolves: without it no edge can be emitted.
	stillUUID, ok, err := s.resolve(ctx, stillPath)
	if err != nil {
		stats.LiveErrors++
		log.Error("applephotos-sync: resolve Live Photo still", "stillPath", stillPath, "err", err)
		return
	}
	if !ok {
		stats.LiveStillUnresolved++
		log.Info("applephotos-sync: skipping Live Photo, branchDAM has no live node with the still's content", "stillPath", stillPath)
		return
	}

	// 5. Resolve the video half by content.
	videoUUID, ok, err := s.resolve(ctx, videoPath)
	if err != nil {
		stats.LiveErrors++
		log.Error("applephotos-sync: resolve Live Photo video", "videoPath", videoPath, "err", err)
		return
	}
	if !ok {
		stats.LiveVideoUnresolved++
		log.Info("applephotos-sync: skipping Live Photo, branchDAM has no live node with the video's content", "videoPath", videoPath)
		return
	}
	if videoUUID == stillUUID {
		stats.LiveVideoUnresolved++
		log.Info("applephotos-sync: skipping Live Photo, video resolves to the still's own node",
			"nodeUuid", stillUUID, "videoPath", videoPath)
		return
	}

	// 6. Emit.
	evJSON, err := json.Marshal(liveEvidence{
		SchemaMapping:    SchemaMappingVersion,
		LibraryPath:      lib,
		AssetUUID:        a.UUID,
		OriginalFilename: a.OriginalFileName,
		StillPath:        stillPath,
		VideoPath:        videoPath,
		MatchRule:        LiveMatchRule,
		MediaGroupUUID:   a.MediaGroupUUID,
		Trashed:          a.Trashed,
		Hidden:           a.Hidden,
	})
	if err != nil {
		stats.LiveErrors++
		log.Error("applephotos-sync: marshal Live Photo evidence", "err", err)
		return
	}
	payload := branchdam.EdgeAttachedPayload{
		// Source = the still (graph parent), target = the video half (graph
		// child), as branchdam-mobile emits it.
		SourceNodeUUID:   stillUUID,
		TargetNodeUUID:   videoUUID,
		RelationshipType: LiveRelationshipType,
		Confidence:       LiveConfidence,
		Tier:             LiveTier,
		Resolver:         LiveResolverName,
		EvidenceJSON:     evJSON,
	}
	if err := branchdam.ValidateEdgeAttached(payload); err != nil {
		stats.LiveErrors++
		log.Error("applephotos-sync: Live Photo edge payload failed validation", "err", err)
		return
	}
	if s.DryRun {
		stats.LiveEmitted++
		log.Info("applephotos-sync: (dry run) would emit Live Photo edge",
			"sourceNodeUuid", stillUUID, "targetNodeUuid", videoUUID,
			"stillPath", stillPath, "videoPath", videoPath)
		return
	}
	if _, err := s.Client.PostEdgeAttached(ctx, s.AgentID, payload); err != nil {
		stats.LiveErrors++
		log.Error("applephotos-sync: PostEdgeAttached failed for Live Photo",
			"sourceNodeUuid", stillUUID, "targetNodeUuid", videoUUID, "err", err)
		return
	}
	stats.LiveEmitted++
	log.Info("applephotos-sync: emitted Live Photo edge",
		"sourceNodeUuid", stillUUID, "targetNodeUuid", videoUUID,
		"stillPath", stillPath, "videoPath", videoPath)
}
