package ingest

import (
	"context"
	"log/slog"
	"strings"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
)

// serverHeld reports whether a check-content match at containerPath proves
// the server holds those bytes itself: the path lies under a
// TIER3_MASTER_ARCHIVE location. A TIER0_LOCAL_STAGING node may be nothing
// but another workstation's unarchived scratch copy, so it proves nothing;
// neither does a path under no listed location, or any path when the list
// can't be had. Every "no" keeps the agent's copies and registers the file.
//
// The list comes from the handshake, asked for only once a match needs it
// and at most once per pass (dedup).
func (e *Engine) serverHeld(ctx context.Context, containerPath string, defaultTimeoutSecs int, dedup *dedupState) bool {
	if !dedup.locationsAsked {
		dedup.locationsAsked = true
		dedup.locations = e.storageLocations(ctx, defaultTimeoutSecs)
	}
	held := false
	for _, loc := range dedup.locations {
		if loc.RootPath == "" || !strings.HasPrefix(containerPath, strings.TrimRight(loc.RootPath, "/")+"/") {
			continue
		}
		switch loc.Tier {
		case branchdam.TierLocalStaging:
			return false
		case branchdam.TierMasterArchive:
			held = true
		}
	}
	return held
}

// storageLocations is the handshake's storageLocations, or nil when the
// client can't ask, the request fails, or the server predates the field.
func (e *Engine) storageLocations(ctx context.Context, defaultTimeoutSecs int) []branchdam.StorageLocation {
	client, ok := e.Client.(handshaker)
	if !ok {
		return nil
	}
	hCtx, cancel := context.WithTimeout(ctx, preflightTimeout(e.Ingest.PreflightTimeoutSecs, defaultTimeoutSecs))
	defer cancel()
	hs, err := client.Handshake(hCtx, branchdam.HandshakeRequest{AgentID: e.AgentID})
	if err != nil || hs == nil {
		slog.Warn("ingest: could not get the server's storage locations -- keeping copies of files it reports as known", "err", err)
		return nil
	}
	if len(hs.StorageLocations) == 0 {
		slog.Warn("ingest: the server lists no storage locations -- keeping copies of files it reports as known")
	}
	return hs.StorageLocations
}
