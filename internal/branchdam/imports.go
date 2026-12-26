package branchdam

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"
)

// ErrImportsUnsupported is ReportImport's answer, with no request sent, when
// the server's capability list omits imports.
var ErrImportsUnsupported = errors.New("branchdam: server does not support import progress reports")

// ImportState is the lifecycle state of an import run reported via
// PUT /api/v1/agent/imports/{runId}.
type ImportState string

const (
	ImportStateRunning   ImportState = "running"
	ImportStatePaused    ImportState = "paused"
	ImportStateFinished  ImportState = "finished"
	ImportStateCancelled ImportState = "cancelled"
	ImportStateFailed    ImportState = "failed"
)

const (
	maxImportRunIDLen = 64
	maxImportPathLen  = 1024
	maxImportPhaseLen = 32
)

// ImportSnapshot is the full, idempotent progress snapshot sent to
// PUT /api/v1/agent/imports/{runId}.
type ImportSnapshot struct {
	Source            string      `json:"source"`
	State             ImportState `json:"state"`
	StartedAt         time.Time   `json:"startedAt"`
	FilesDone         int         `json:"filesDone"`
	FilesTotal        int         `json:"filesTotal"`
	FilesFailed       int         `json:"filesFailed"`
	FilesQueued       int         `json:"filesQueued"`
	BytesDone         int64       `json:"bytesDone"`
	BytesTotal        int64       `json:"bytesTotal"`
	CurrentFile       string      `json:"currentFile"`
	CurrentPhase      string      `json:"currentPhase"`
	CurrentBytesDone  int64       `json:"currentBytesDone"`
	CurrentBytesTotal int64       `json:"currentBytesTotal"`
}

// ReportImport sends an idempotent import progress snapshot to
// PUT /api/v1/agent/imports/{runId}. Success is 204 (or any 2xx); an older
// server answers 404 or 405, returned as *HTTPError. A server whose capability
// list omits imports is not asked: the error wraps ErrImportsUnsupported.
func (c *Client) ReportImport(ctx context.Context, runID string, snap ImportSnapshot) error {
	if !isValidImportRunID(runID) {
		return fmt.Errorf("branchdam: invalid import runId %q", runID)
	}
	if c.lacksCapability(CapabilityImports) {
		return fmt.Errorf("%w: not among the server's capabilities", ErrImportsUnsupported)
	}
	snap.Source = truncateRunes(snap.Source, maxImportPathLen)
	snap.CurrentFile = truncateRunes(snap.CurrentFile, maxImportPathLen)
	snap.CurrentPhase = truncateRunes(snap.CurrentPhase, maxImportPhaseLen)
	if !snap.StartedAt.IsZero() {
		snap.StartedAt = snap.StartedAt.UTC()
	}

	if _, err := c.do(ctx, http.MethodPut, "/api/v1/agent/imports/"+runID, snap, nil); err != nil {
		return fmt.Errorf("branchdam: report import: %w", err)
	}
	return nil
}

func isValidImportRunID(id string) bool {
	if len(id) == 0 || len(id) > maxImportRunIDLen {
		return false
	}
	for i := 0; i < len(id); i++ {
		ch := id[i]
		if (ch >= 'A' && ch <= 'Z') || (ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9') || ch == '_' || ch == '-' {
			continue
		}
		return false
	}
	return true
}

func truncateRunes(s string, max int) string {
	if max <= 0 {
		return ""
	}
	count := 0
	for i := range s {
		if count == max {
			return s[:i]
		}
		count++
	}
	return s
}
