package branchdam

import (
	"context"
	"errors"
	"fmt"
	"net/http"
)

// The catalog.app values the agent sends; the server has an allow-list.
const (
	CatalogAppLuminarNeo = "luminar-neo"
	CatalogAppXMPSidecar = "xmp-sidecar"
)

// CatalogRef names one desktop photo catalog: the app and a stable key
// (a hash of the catalog path), 1 to 128 printable characters.
type CatalogRef struct {
	App string `json:"app"`
	Key string `json:"key"`
}

// CatalogSnapshot is one full read of a catalog's per-image annotations.
// Complete says Items is everything the catalog says: the server then drops
// this catalog's annotations of nodes Items does not name. Send false
// whenever any image could not be resolved to a node, so a partial read can
// never remove an annotation.
type CatalogSnapshot struct {
	Catalog  CatalogRef            `json:"catalog"`
	Complete bool                  `json:"complete"`
	Items    []CatalogSnapshotItem `json:"items"`
}

// CatalogSnapshotItem carries one node's annotation. Every field but
// NodeUUID is optional; the server reads absent and null alike as "none".
type CatalogSnapshotItem struct {
	NodeUUID   string               `json:"nodeUuid"`
	Rating     int                  `json:"rating,omitempty"`     // 1..5; 0 is none
	Pick       string               `json:"pick,omitempty"`       // "pick" or "reject"
	ColorLabel string               `json:"colorLabel,omitempty"` // Red, Yellow, Green, Blue or Purple
	Edit       *CatalogSnapshotEdit `json:"edit,omitempty"`
}

// CatalogSnapshotEdit is a node's edit state: editedAt in unix seconds, and
// the tools applied (at most 50, each 1 to 64 printable characters).
type CatalogSnapshotEdit struct {
	EditedAt int64    `json:"editedAt,omitempty"`
	Tools    []string `json:"tools"` // never null: an edit with no known tools sends []
}

// CatalogSnapshotResponse counts what the server did. SkippedUnknownNode and
// SkippedInvalid items keep their existing annotation; neither fails the
// request.
type CatalogSnapshotResponse struct {
	Applied            int `json:"applied"`
	SkippedUnknownNode int `json:"skippedUnknownNode"`
	SkippedInvalid     int `json:"skippedInvalid"`
	Removed            int `json:"removed"`
}

// MaxCatalogSnapshotItems is the server's cap; more is 413 PAYLOAD_TOO_LARGE
// and changes nothing.
const MaxCatalogSnapshotItems = 50000

// Catalog snapshot failures the caller can tell apart. Both are permanent
// for the same request: resending it unchanged cannot succeed.
var (
	// ErrCatalogSnapshotInvalid is a 400: the envelope was refused (unknown
	// catalog.app, bad catalog.key, missing field).
	ErrCatalogSnapshotInvalid = errors.New("branchdam: catalog snapshot refused as malformed (400)")
	// ErrCatalogSnapshotTooLarge is a 413: over MaxCatalogSnapshotItems
	// items, or over the signed-body limit. Nothing changed server-side.
	ErrCatalogSnapshotTooLarge = errors.New("branchdam: catalog snapshot too large (413)")
	// ErrCatalogSnapshotUnsupported is a 404 or 405: the server predates the
	// endpoint. Not a failure of the sync, so callers skip it quietly.
	ErrCatalogSnapshotUnsupported = errors.New("branchdam: server does not support catalog snapshots (404/405)")
)

// PostCatalogSnapshot sends one synchronous snapshot. A 200 means the server
// committed it. 400, 413 and 404/405 come back wrapping ErrCatalogSnapshotInvalid,
// ErrCatalogSnapshotTooLarge and ErrCatalogSnapshotUnsupported (and the
// *HTTPError, for errors.As).
func (c *Client) PostCatalogSnapshot(ctx context.Context, snapshot CatalogSnapshot) (*CatalogSnapshotResponse, error) {
	if snapshot.Catalog.App == "" || snapshot.Catalog.Key == "" {
		return nil, fmt.Errorf("branchdam: catalog snapshot requires catalog.app and catalog.key")
	}
	if snapshot.Items == nil {
		snapshot.Items = []CatalogSnapshotItem{} // the server requires the field; null is malformed
	}
	if len(snapshot.Items) > MaxCatalogSnapshotItems {
		return nil, fmt.Errorf("%w: %d items, limit %d", ErrCatalogSnapshotTooLarge, len(snapshot.Items), MaxCatalogSnapshotItems)
	}
	// The server reads "tools": null as malformed. Work on a copy so the
	// caller's items stay untouched.
	items := make([]CatalogSnapshotItem, len(snapshot.Items))
	copy(items, snapshot.Items)
	for i := range items {
		if e := items[i].Edit; e != nil && e.Tools == nil {
			cp := *e
			cp.Tools = []string{}
			items[i].Edit = &cp
		}
	}
	snapshot.Items = items
	if c.lacksCapability(CapabilityCatalogSnapshot) {
		return nil, fmt.Errorf("%w: not among the server's capabilities", ErrCatalogSnapshotUnsupported)
	}
	var out CatalogSnapshotResponse
	if err := c.post(ctx, "/api/v1/agent/catalog-snapshot", snapshot, &out); err != nil {
		var he *HTTPError
		if errors.As(err, &he) {
			switch he.StatusCode {
			case http.StatusBadRequest:
				return nil, fmt.Errorf("%w: %w", ErrCatalogSnapshotInvalid, err)
			case http.StatusNotFound, http.StatusMethodNotAllowed:
				return nil, fmt.Errorf("%w: %w", ErrCatalogSnapshotUnsupported, err)
			case http.StatusRequestEntityTooLarge:
				return nil, fmt.Errorf("%w: %w", ErrCatalogSnapshotTooLarge, err)
			}
		}
		return nil, err
	}
	return &out, nil
}
