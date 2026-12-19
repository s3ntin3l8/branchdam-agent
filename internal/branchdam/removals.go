package branchdam

import (
	"context"
	"net/url"
	"strconv"
)

// Removal results an agent acks with (AckRemovals).
const (
	// RemovalRemoved: the local copy was removed.
	RemovalRemoved = "removed"
	// RemovalDeclined: the agent will not touch the path (outside its scope).
	RemovalDeclined = "declined"
	// RemovalNotFound: no row or no file for the node.
	RemovalNotFound = "not_found"
	// RemovalKeptModified: the copy changed since ingest and was kept.
	RemovalKeptModified = "kept_modified"
)

// Removal is one pending removal the server queued for this device after an
// "everywhere" trash (branchdam#1261).
type Removal struct {
	ID        int64  `json:"id"`
	NodeUUID  string `json:"nodeUuid"`
	FileName  string `json:"fileName"`
	TrashedAt int64  `json:"trashedAt"` // unix seconds
}

// RemovalsResponse is the body of GET /api/v1/agent/removals.
type RemovalsResponse struct {
	Items []Removal `json:"items"`
	// NextCursor is the opaque cursor of the next page; empty on the last.
	NextCursor string `json:"nextCursor,omitempty"`
}

// RemovalResult is one entry of an ack.
type RemovalResult struct {
	ID     int64  `json:"id"`
	Result string `json:"result"`
}

// RemovalAck is the body of POST /api/v1/agent/removals/ack.
type RemovalAck struct {
	Results []RemovalResult `json:"results"`
}

// ListRemovals calls GET /api/v1/agent/removals for one page of up to limit
// pending removals, starting after cursor ("" for the first page; limit <= 0
// leaves the server's default). Follow RemovalsResponse.NextCursor for the
// next page.
func (c *Client) ListRemovals(ctx context.Context, cursor string, limit int) (RemovalsResponse, error) {
	path := "/api/v1/agent/removals"
	q := url.Values{}
	if cursor != "" {
		q.Set("cursor", cursor)
	}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	if len(q) > 0 {
		path += "?" + q.Encode()
	}
	var out RemovalsResponse
	if err := c.get(ctx, path, &out); err != nil {
		return RemovalsResponse{}, err
	}
	return out, nil
}

// AckRemovals calls POST /api/v1/agent/removals/ack with one result per
// removal handled.
func (c *Client) AckRemovals(ctx context.Context, results []RemovalResult) error {
	return c.post(ctx, "/api/v1/agent/removals/ack", RemovalAck{Results: results}, nil)
}
