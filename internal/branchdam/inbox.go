package branchdam

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
)

const inboxPath = "/api/v1/agent/inbox"

// Inbox item states (InboxItem.State).
const (
	InboxStateWaiting   = "WAITING"
	InboxStateHeld      = "HELD"
	InboxStateFiled     = "FILED"
	InboxStateDismissed = "DISMISSED"
	InboxStateFailed    = "FAILED"
)

// CodeInboxNotConfigured is the error code of an inbox upload to a server
// with no inbox.
const CodeInboxNotConfigured = "INBOX_NOT_CONFIGURED"

// InboxUploadOptions are the headers of one POST /api/v1/agent/inbox.
type InboxUploadOptions struct {
	Filename   string // base name, required
	MtimeUnix  int64  // required
	Blake3Hash string // optional; the server checks the body against it
	SizeBytes  int64  // sent as Content-Length when > 0
}

// InboxUploadResponse is the answer to an inbox upload: "RECEIVED" for a new
// item, "DEDUPLICATED" when the server already had the bytes.
type InboxUploadResponse struct {
	Status         string `json:"status"`
	ItemID         int64  `json:"itemId,omitempty"`
	State          string `json:"state"`
	Reason         string `json:"reason,omitempty"`
	NodeUUID       string `json:"nodeUuid,omitempty"`
	LifecycleState string `json:"lifecycleState,omitempty"`
	Blake3Hash     string `json:"blake3Hash"`
	BytesWritten   int64  `json:"bytesWritten"`
}

// InboxItem is one of this device's inbox items.
type InboxItem struct {
	ItemID     int64  `json:"itemId"`
	FileName   string `json:"fileName"`
	SizeBytes  int64  `json:"sizeBytes"`
	Blake3Hash string `json:"blake3Hash"`
	State      string `json:"state"`
	Reason     string `json:"reason,omitempty"`
	NodeUUID   string `json:"nodeUuid,omitempty"`
	CreatedAt  int64  `json:"createdAt"`
	UpdatedAt  int64  `json:"updatedAt"`
}

// InboxList is GET /api/v1/agent/inbox's body.
type InboxList struct {
	Items []InboxItem `json:"items"`
}

// UploadInbox streams one file into the server's inbox. It has Upload's
// timeouts (no total deadline, idle watchdog) and signing rule.
func (c *Client) UploadInbox(ctx context.Context, body io.Reader, opts InboxUploadOptions) (*InboxUploadResponse, error) {
	status, respBody, err := c.streamRaw(ctx, inboxPath, body, opts.SizeBytes, func(h http.Header) {
		h.Set("X-Filename", opts.Filename)
		h.Set("X-File-Mtime", strconv.FormatInt(opts.MtimeUnix, 10))
		if opts.Blake3Hash != "" {
			h.Set("X-Blake3-Hash", opts.Blake3Hash)
		}
	})
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, &HTTPError{StatusCode: status, Body: string(bytes.TrimSpace(respBody))}
	}
	var out InboxUploadResponse
	if err := json.Unmarshal(respBody, &out); err != nil {
		return nil, fmt.Errorf("branchdam: decode inbox upload response: %w", err)
	}
	// As in Upload: a 2xx body naming no item state is not an inbox answer, and
	// the file must not be remembered as sent.
	if out.State == "" {
		return nil, fmt.Errorf("branchdam: inbox upload: HTTP %d response has no state", status)
	}
	// DEDUPLICATED may report another hash.
	if !strings.EqualFold(out.Status, "DEDUPLICATED") && opts.Blake3Hash != "" && !strings.EqualFold(out.Blake3Hash, opts.Blake3Hash) {
		reported := out.Blake3Hash
		if reported == "" {
			reported = "no hash"
		}
		return nil, fmt.Errorf("%w: sent %s, server reports %s for inbox item %d",
			ErrUploadHashMismatch, opts.Blake3Hash, reported, out.ItemID)
	}
	return &out, nil
}

// ListInbox returns this device's inbox items.
func (c *Client) ListInbox(ctx context.Context) ([]InboxItem, error) {
	var out InboxList
	if err := c.get(ctx, inboxPath, &out); err != nil {
		return nil, err
	}
	return out.Items, nil
}
