package resolve

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
	"github.com/s3ntin3l8/branchdam-agent/internal/nodeindex"
)

type snapshotMembershipKey struct {
	path       string
	timelineID string
}

type snapshotPlacement struct {
	ItemID     string `json:"itemId"`
	ClipName   string `json:"clipName"`
	InPoint    string `json:"inPoint,omitempty"`
	StartFrame string `json:"startFrame,omitempty"`
	Duration   string `json:"duration,omitempty"`
}

type snapshotEvidence struct {
	SchemaMapping  string              `json:"schemaMapping"`
	DatabaseURL    string              `json:"databaseUrl"`
	TimelineID     string              `json:"timelineId"`
	TimelineName   string              `json:"timelineName"`
	MediaFilePath  string              `json:"mediaFilePath"`
	RewrittenPath  string              `json:"rewrittenPath"`
	MediaFilePaths []string            `json:"mediaFilePaths,omitempty"`
	RewrittenPaths []string            `json:"rewrittenPaths,omitempty"`
	Placements     []snapshotPlacement `json:"placements"`
}

type resolvedSnapshotKey struct {
	timelineID     string
	sourceNodeUUID string
}

// snapshotPostTimeout bounds posting a snapshot after the pass deadline
// already expired.
const snapshotPostTimeout = 30 * time.Second

// ScopeID is a credential-free, stable hash of the database identity used
// for virtual timeline UUIDs. The raw local path or server host is never
// sent as the server-side ownership key.
func ScopeID(databaseURL string) string {
	h := sha256.Sum256([]byte(databaseIdentity(databaseURL)))
	return hex.EncodeToString(h[:])
}

// syncSnapshot submits a complete database read. For a server that matches
// clips itself (serverMatchesClips), clips no index knows carry a fast hash
// instead of being looked up by content, and a dry run is posted as one.
//
// When the pass deadline expires while paths are being resolved, the rest stay
// in the snapshot as unresolved members (an absent member would detach its
// edge) and the snapshot is still posted. No baseline is advanced on transport
// failure or a server-side rollback; the next pass retries the same
// authoritative snapshot.
func (s *Syncer) syncSnapshot(ctx context.Context, clips []TimelineClip, jobs []renderJob) (Stats, error) {
	groups := make(map[snapshotMembershipKey][]TimelineClip, len(clips))
	timelineNames := make(map[string]string)
	uniquePaths := make(map[string]bool)
	for _, clip := range clips {
		if clip.TimelineID == "" || clip.ItemID == "" {
			return Stats{}, fmt.Errorf("resolve: empty timeline/item ID in database row %q", clip.MediaFilePath)
		}
		if name, ok := timelineNames[clip.TimelineID]; ok && name != clip.TimelineName {
			return Stats{}, fmt.Errorf("resolve: inconsistent timeline name for ID %q", clip.TimelineID)
		}
		timelineNames[clip.TimelineID] = clip.TimelineName
		uniquePaths[clip.MediaFilePath] = true
		key := snapshotMembershipKey{path: clip.MediaFilePath, timelineID: clip.TimelineID}
		groups[key] = append(groups[key], clip)
	}
	stats := Stats{ClipsFound: len(uniquePaths), VirtualNodes: len(timelineNames)}
	virtualRoot := s.VirtualRoot
	if virtualRoot == "" {
		virtualRoot = "/virtual/resolve"
	}
	scopeID := ScopeID(s.DatabaseURL)
	snapshot := branchdam.ResolveSnapshot{AgentID: s.AgentID, ScopeID: scopeID,
		Timelines:               make([]branchdam.ResolveSnapshotTimeline, 0, len(timelineNames)),
		Memberships:             make([]branchdam.ResolveSnapshotMembership, 0, len(groups)),
		LegacyTimelineNodeUUIDs: append([]string(nil), s.LegacyTimelineNodeUUIDs...),
		RetireScopeID:           s.RetireScopeID,
	}
	legacySeen := make(map[string]bool)
	for _, id := range snapshot.LegacyTimelineNodeUUIDs {
		legacySeen[id] = true
	}
	for _, timelineID := range s.LegacyTimelineIDs {
		id := legacyVirtualNodeUUID(s.AgentID, timelineID, s.DatabaseURL)
		if !legacySeen[id] {
			snapshot.LegacyTimelineNodeUUIDs = append(snapshot.LegacyTimelineNodeUUIDs, id)
			legacySeen[id] = true
		}
	}
	sort.Strings(snapshot.LegacyTimelineNodeUUIDs)
	ids := make([]string, 0, len(timelineNames))
	for id := range timelineNames {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		nodeUUID := VirtualNodeUUID(s.AgentID, id, s.DatabaseURL)
		ev, err := json.Marshal(struct {
			SchemaMapping string `json:"schemaMapping"`
			DatabaseURL   string `json:"databaseUrl"`
			TimelineName  string `json:"timelineName"`
			TimelineID    string `json:"timelineId"`
		}{SchemaMappingVersion, schemeOnly(s.DatabaseURL), timelineNames[id], id})
		if err != nil {
			return stats, err
		}
		snapshot.Timelines = append(snapshot.Timelines, branchdam.ResolveSnapshotTimeline{
			TimelineID: id, NodeUUID: nodeUUID,
			FilePath:    virtualFilePath(virtualRoot, nodeUUID),
			DisplayName: virtualDisplayName(timelineNames[id]), EvidenceJSON: ev,
		})
	}
	keys := make([]snapshotMembershipKey, 0, len(groups))
	for key := range groups {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].timelineID != keys[j].timelineID {
			return keys[i].timelineID < keys[j].timelineID
		}
		return keys[i].path < keys[j].path
	})
	resolved := make(map[resolvedSnapshotKey][]string) // media paths
	// lookup treats a lookup cut short by the pass deadline as a miss.
	// A cancelled pass is still an error.
	lookup := func(r nodeindex.Resolver, path string) (string, bool, error) {
		nodeUUID, found, err := r.Resolve(path)
		if err == nil {
			return nodeUUID, found, nil
		}
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return "", false, nil
		}
		return "", false, err
	}
	match := s.serverMatchesClips()
	// Clips and rendered files left unread, logged together when the pass ends.
	onlineOnly := make(map[string]bool)
	defer s.logOnlineOnly(onlineOnly)
	// evidence builds the evidenceJson of one membership from the clips at
	// paths in one timeline.
	evidence := func(timelineID string, paths []string) ([]byte, error) {
		var rewrittenPaths []string
		var placements []snapshotPlacement
		for _, path := range paths {
			rewritten, _ := rewritePath(s.PathRewrites, path)
			rewrittenPaths = append(rewrittenPaths, rewritten)
			for _, clip := range groups[snapshotMembershipKey{path: path, timelineID: timelineID}] {
				placements = append(placements, snapshotPlacement{
					ItemID: clip.ItemID, ClipName: clip.ClipName,
					InPoint: clip.InPoint.String, StartFrame: clip.StartFrame.String,
					Duration: clip.Duration.String,
				})
			}
		}
		sort.Slice(placements, func(i, j int) bool {
			a, b := placements[i], placements[j]
			return a.ItemID+"\x00"+a.ClipName+"\x00"+a.InPoint+"\x00"+a.StartFrame+"\x00"+a.Duration <
				b.ItemID+"\x00"+b.ClipName+"\x00"+b.InPoint+"\x00"+b.StartFrame+"\x00"+b.Duration
		})
		return json.Marshal(snapshotEvidence{
			SchemaMapping: SchemaMappingVersion, DatabaseURL: schemeOnly(s.DatabaseURL),
			TimelineID: timelineID, TimelineName: timelineNames[timelineID],
			MediaFilePath: paths[0], RewrittenPath: rewrittenPaths[0],
			MediaFilePaths: paths, RewrittenPaths: rewrittenPaths,
			Placements: placements,
		})
	}
	for _, key := range keys {
		member := branchdam.ResolveSnapshotMembership{TimelineID: key.timelineID, MediaFilePath: key.path}
		// Resolve's original path is a workstation-native path only on
		// the OS where filepath.IsAbs recognizes it. The rewritten path
		// is container-absolute and must never be Lstat'd locally.
		if filepath.IsAbs(key.path) {
			if _, err := os.Lstat(key.path); errors.Is(err, fs.ErrNotExist) {
				stats.FileMissing++
				s.logger().Warn("resolve-sync: original clip path missing on workstation", "mediaFilePath", key.path)
			}
		}
		rewritten, hasRewrite := rewritePath(s.PathRewrites, key.path)

		var nodeUUID string
		var found bool
		if s.Index != nil {
			var err error
			nodeUUID, found, err = lookup(s.Index, key.path)
			if err != nil {
				return stats, fmt.Errorf("resolve: node index lookup %q: %w", key.path, err)
			}
		}
		if !found && hasRewrite {
			var fallback nodeindex.Resolver
			if s.RewrittenIndex != nil {
				fallback = s.RewrittenIndex
			} else if _, isChain := s.Index.(nodeindex.Chain); !isChain {
				// Preserve legacy single-resolver callers (e.g. unit tests)
				// that pass a FileIndex-like Resolver as Index alone.
				fallback = s.Index
			}
			if fallback != nil {
				var err error
				nodeUUID, found, err = lookup(fallback, rewritten)
				if err != nil {
					return stats, fmt.Errorf("resolve: node index lookup %q: %w", rewritten, err)
				}
			}
		}
		if !found && !match && s.ContentIndex != nil {
			var err error
			nodeUUID, found, err = lookup(s.ContentIndex, key.path)
			if err != nil {
				return stats, fmt.Errorf("resolve: content hash lookup %q: %w", key.path, err)
			}
		}
		if !found {
			if !hasRewrite {
				stats.NoRewrite++
			} else {
				stats.Unresolved++
			}
			snapshot.Memberships = append(snapshot.Memberships, member)
			continue
		}
		resolvedKey := resolvedSnapshotKey{timelineID: key.timelineID, sourceNodeUUID: nodeUUID}
		resolved[resolvedKey] = append(resolved[resolvedKey], key.path)
	}
	// Only unresolved members are in the snapshot so far. Reading files comes
	// after every index lookup, so it cannot use up their time.
	if match {
		if err := s.addFastHashes(ctx, snapshot.Memberships, evidence, onlineOnly); err != nil {
			return stats, err
		}
	}
	resolvedKeys := make([]resolvedSnapshotKey, 0, len(resolved))
	for key := range resolved {
		resolvedKeys = append(resolvedKeys, key)
	}
	sort.Slice(resolvedKeys, func(i, j int) bool {
		if resolvedKeys[i].timelineID != resolvedKeys[j].timelineID {
			return resolvedKeys[i].timelineID < resolvedKeys[j].timelineID
		}
		return resolvedKeys[i].sourceNodeUUID < resolvedKeys[j].sourceNodeUUID
	})
	for _, key := range resolvedKeys {
		// The source groups were traversed in timeline/path order, so aliases
		// are already deterministic and each rewritten path is paired by index
		// with its workstation-native media path.
		paths := resolved[key]
		ev, err := evidence(key.timelineID, paths)
		if err != nil {
			return stats, err
		}
		snapshot.Memberships = append(snapshot.Memberships, branchdam.ResolveSnapshotMembership{
			TimelineID: key.timelineID, MediaFilePath: paths[0], SourceNodeUUID: key.sourceNodeUUID,
			EvidenceJSON: ev,
		})
	}
	sort.Slice(snapshot.Memberships, func(i, j int) bool {
		if snapshot.Memberships[i].TimelineID != snapshot.Memberships[j].TimelineID {
			return snapshot.Memberships[i].TimelineID < snapshot.Memberships[j].TimelineID
		}
		if snapshot.Memberships[i].MediaFilePath != snapshot.Memberships[j].MediaFilePath {
			return snapshot.Memberships[i].MediaFilePath < snapshot.Memberships[j].MediaFilePath
		}
		return snapshot.Memberships[i].SourceNodeUUID < snapshot.Memberships[j].SourceNodeUUID
	})
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		s.logger().Warn("resolve-sync: pass timeout reached while resolving clips; keeping the rest unresolved",
			"unresolved", stats.Unresolved+stats.NoRewrite)
	}
	if s.DryRun && !match {
		stats.Emitted = len(snapshot.Memberships) - stats.Unresolved - stats.NoRewrite
		stats.EvidenceOnly = stats.Emitted
		s.logger().Info("resolve-sync: dry-run snapshot", "scopeId", scopeID,
			"timelines", len(snapshot.Timelines), "memberships", len(snapshot.Memberships),
			"resolvable", stats.Emitted)
		return stats, nil
	}
	if s.SnapshotClient == nil {
		return stats, fmt.Errorf("resolve: snapshot client unavailable")
	}
	// Rendered files are read last, so they cannot use up the clips' time.
	renders, err := s.buildRenders(ctx, jobs, clips, timelineNames, onlineOnly)
	if err != nil {
		return stats, err
	}
	snapshot.Renders = renders
	if s.DryRun {
		// The server does the whole reconciliation and rolls it back.
		snapshot.DryRun = true
		snapshot.RetireScopeID = ""
	}
	// The pass deadline may expire before or during the post.
	postCtx, cancel := branchdam.DetachDeadline(ctx, snapshotPostTimeout)
	defer cancel()
	response, err := s.SnapshotClient.PostResolveSnapshot(postCtx, snapshot)
	if err != nil {
		return stats, fmt.Errorf("resolve: synchronous snapshot reconciliation: %w", err)
	}
	stats.EdgesAttached = response.Created
	stats.Refreshed = response.Refreshed
	stats.Emitted = response.Created + response.Refreshed
	stats.Removed = response.Removed
	stats.Unchanged = response.Unchanged
	stats.ReviewedConflicts = response.ReviewedConflicts
	stats.FilmsLinked = response.FilmsLinked
	if len(snapshot.Renders) > 0 {
		s.logger().Info("resolve-sync: render jobs sent", "scopeId", scopeID, "dryRun", s.DryRun,
			"jobs", len(snapshot.Renders), "filmsLinked", response.FilmsLinked, "usedInCreated", response.UsedInCreated)
	}
	if match {
		// The server's count: it may have identified clips this pass could not.
		stats.Unresolved, stats.NoRewrite = response.Unresolved, 0
		s.logger().Info("resolve-sync: snapshot matched by the server", "scopeId", scopeID, "dryRun", s.DryRun,
			"matchedByFastHash", response.MatchedByFastHash,
			"matchedByPath", response.MatchedByPath, "matchedByName", response.MatchedByName, "unresolved", response.Unresolved)
	}
	if response.ReviewedConflicts > 0 {
		s.logger().Warn("resolve-sync: human-reviewed edges need manual resolution",
			"count", response.ReviewedConflicts, "scopeId", scopeID)
	}
	if s.DryRun {
		stats.EvidenceOnly = stats.Emitted
		return stats, nil
	}
	if s.OnSuccessfulSnapshot != nil {
		if saveErr := s.OnSuccessfulSnapshot(scopeID); saveErr != nil {
			s.logger().Warn("resolve-sync: graph committed but runtime state save failed",
				"scopeId", scopeID, "err", saveErr)
		}
	}
	return stats, nil
}
