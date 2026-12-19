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
	ID        string `json:"id"`
	NodeUUID  string `json:"nodeUuid"`
	FileName  string `json:"fileName"`
	TrashedAt string `json:"trashedAt"`
}

// RemovalsResponse is the body of GET /api/v1/agent/removals.
type RemovalsResponse struct {
	Removals []Removal `json:"removals"`
}

// RemovalResult is one entry of an ack.
type RemovalResult struct {
	ID     string `json:"id"`
	Result string `json:"result"`
}

// RemovalAck is the body of POST /api/v1/agent/removals/ack.
type RemovalAck struct {
	Results []RemovalResult `json:"results"`
}

// ListRemovals calls GET /api/v1/agent/removals for one page of up to limit
// pending removals (limit <= 0 leaves the server's default). Acked removals
// leave the list, so the next call returns the following page.
func (c *Client) ListRemovals(ctx context.Context, limit int) ([]Removal, error) {
	path := "/api/v1/agent/removals"
	if limit > 0 {
		q := url.Values{}
		q.Set("limit", strconv.Itoa(limit))
		path += "?" + q.Encode()
	}
	var out RemovalsResponse
	if err := c.get(ctx, path, &out); err != nil {
		return nil, err
	}
	return out.Removals, nil
}

// AckRemovals calls POST /api/v1/agent/removals/ack with one result per
// removal handled.
func (c *Client) AckRemovals(ctx context.Context, results []RemovalResult) error {
	return c.post(ctx, "/api/v1/agent/removals/ack", RemovalAck{Results: results}, nil)
}
