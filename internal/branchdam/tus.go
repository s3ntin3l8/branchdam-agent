package branchdam

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"
)

// tus 1.0.0 resumable uploads (branchDAM docs/agent-api.md §4.1).
//
// The client is hand-written rather than taken from a tus library so that
// every request goes through this package's upload transport (no proxy,
// no total deadline), the idle-stall watchdog, and the key-rotation
// bookkeeping (currentKey before the request, observeAuth after it). It
// deliberately mirrors branchdam-mobile's Go client: the same method split
// and error sentinels, so both behave the same against the same server.
//
// A caller drives it as: TusCreate once, persist the returned URL, then
// TusPatch from offset 0; after an interruption, TusOffset on the saved
// URL and TusPatch again from there. TusDelete abandons a partial upload.

const (
	tusPath      = "/api/v1/agent/uploads/tus"
	tusVersion   = "1.0.0"
	tusPatchType = "application/offset+octet-stream"
)

var (
	// ErrTusUnsupported is returned (wrapped) by TusCreate when the server
	// has no tus mount (404, 405 or 501 on create): a server older than
	// the feature. The caller falls back to Upload.
	ErrTusUnsupported = errors.New("branchdam: server does not support tus uploads")
	// ErrTusUploadGone is returned (wrapped) when the upload URL is no
	// longer usable: the server answered 404/410 (expired, another
	// device's, or deleted), or the URL is not on the configured server's
	// tus mount and was refused before any request. Start a fresh upload.
	ErrTusUploadGone = errors.New("branchdam: tus upload is gone")
	// ErrTusOffsetMismatch is returned (wrapped) on 409 (the server's
	// offset differs from the one sent, or the upload is already
	// complete), and when a PATCH answered 204 short of the full length.
	// Re-read the offset with TusOffset: if it is below the upload length,
	// resume from there. If it equals the upload length, the bytes are
	// already committed (a final PATCH retried after a lost 204 gets 409
	// ERR_UPLOAD_COMPLETE); do not resume -- a zero-byte PATCH at that
	// offset 409s again -- but look the node up by hash, as for
	// ErrTusResultUnknown.
	ErrTusOffsetMismatch = errors.New("branchdam: tus upload offset mismatch")
	// ErrTusUploadRejected is returned (wrapped) on 400, 403 or 413: the
	// server refused this upload for good (invalid metadata, filename or
	// hash; a read-only or non-Tier-3 target; too large). A tus 403 is a
	// target refusal, not a rejected API key.
	ErrTusUploadRejected = errors.New("branchdam: tus upload rejected")
	// ErrTusChecksumMismatch is returned (wrapped) when the server's ingest
	// found the bytes do not match the blake3 metadata
	// (ERR_CHECKSUM_MISMATCH). This upload can never complete: delete it and
	// send the file again in a new one.
	ErrTusChecksumMismatch = errors.New("branchdam: tus upload checksum mismatch")
	// ErrTusResultUnknown is returned by TusPatch when the final PATCH
	// committed every byte but the server sent no result headers (a
	// recovered upload whose first completion response was lost). The
	// caller must look the node up by hash (check-content).
	ErrTusResultUnknown = errors.New("branchdam: tus upload complete but the server reported no result")
)

// TusCreate starts a tus upload of sizeBytes bytes (POST with
// Upload-Length and Upload-Metadata) and returns the absolute upload URL
// to PATCH to. opts.Filename is required; CameraModel, CaptureTimestamp
// (> 0, as capturedAt), Blake3Hash (as blake3), SourcePathHash and
// SourceFolder are sent when set. opts.SizeBytes is ignored.
//
// The returned URL is checked like a saved one (see TusOffset): a
// Location on another origin, or outside the tus mount, is an error and
// is never contacted.
func (c *Client) TusCreate(ctx context.Context, sizeBytes int64, opts UploadOptions) (string, error) {
	if sizeBytes < 0 {
		return "", fmt.Errorf("branchdam: tus create: negative size %d", sizeBytes)
	}
	if opts.Filename == "" {
		return "", errors.New("branchdam: tus create: Filename is required")
	}
	opts, err := normalizeUploadHashes(opts)
	if err != nil {
		return "", err
	}

	if c.lacksCapability(CapabilityTusUpload) {
		return "", fmt.Errorf("branchdam: tus create: %w: not among the server's capabilities", ErrTusUnsupported)
	}

	base, err := url.Parse(c.baseURL)
	if err != nil {
		return "", fmt.Errorf("branchdam: tus create: parse base URL: %w", err)
	}
	resp, body, err := c.tusDo(ctx, http.MethodPost, c.baseURL+tusPath, func(h http.Header) {
		h.Set("Upload-Length", strconv.FormatInt(sizeBytes, 10))
		h.Set("Upload-Metadata", tusMetadata(opts))
	})
	if err != nil {
		return "", fmt.Errorf("branchdam: tus create: %w", err)
	}
	if resp.StatusCode != http.StatusCreated {
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return "", fmt.Errorf("branchdam: tus create: unexpected status %d", resp.StatusCode)
		}
		return "", fmt.Errorf("branchdam: tus create: %w", tusStatusError(true, resp.StatusCode, body))
	}
	loc := resp.Header.Get("Location")
	if loc == "" {
		return "", errors.New("branchdam: tus create: 201 without a Location")
	}
	ref, err := url.Parse(loc)
	if err != nil {
		return "", fmt.Errorf("branchdam: tus create: invalid Location: %w", err)
	}
	u, err := c.tusUploadURL(base.ResolveReference(ref).String())
	if err != nil {
		return "", fmt.Errorf("branchdam: tus create: server returned an upload URL outside %s: %w", tusPath, err)
	}
	return u.String(), nil
}

// TusOffset asks the server how many bytes of the upload it holds (HEAD,
// Upload-Offset). On an upload whose bytes are all staged but not yet
// ingested the server ingests before it answers, which can take minutes;
// the upload transport's response-header timeout bounds that wait.
//
// uploadURL must be on the configured server's scheme and host and under
// /api/v1/agent/uploads/tus/; any other URL is refused with
// ErrTusUploadGone without sending a request, so the API key never leaves
// for another host.
func (c *Client) TusOffset(ctx context.Context, uploadURL string) (int64, error) {
	u, err := c.tusUploadURL(uploadURL)
	if err != nil {
		return 0, fmt.Errorf("branchdam: tus offset: %w", err)
	}
	resp, body, err := c.tusDo(ctx, http.MethodHead, u.String(), nil)
	if err != nil {
		return 0, fmt.Errorf("branchdam: tus offset: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// A HEAD answer has no body, so a 403 cannot say whether the upload
		// is refused or the account is disabled: ask, rather than give up
		// an upload that only has to wait.
		if resp.StatusCode == http.StatusForbidden && len(body) == 0 {
			if _, herr := c.Hello(ctx); errors.Is(herr, ErrAccountDisabled) {
				return 0, fmt.Errorf("branchdam: tus offset: %w", herr)
			}
		}
		return 0, fmt.Errorf("branchdam: tus offset: %w", tusStatusError(false, resp.StatusCode, body))
	}
	off, err := parseUploadOffset(resp.Header)
	if err != nil {
		return 0, fmt.Errorf("branchdam: tus offset: %w", err)
	}
	return off, nil
}

// TusDelete abandons a partial upload so the server frees its data. A 404
// (or 410) counts as success: the upload is already gone. uploadURL is
// checked as in TusOffset.
func (c *Client) TusDelete(ctx context.Context, uploadURL string) error {
	u, err := c.tusUploadURL(uploadURL)
	if err != nil {
		return fmt.Errorf("branchdam: tus delete: %w", err)
	}
	resp, body, err := c.tusDo(ctx, http.MethodDelete, u.String(), nil)
	if err != nil {
		return fmt.Errorf("branchdam: tus delete: %w", err)
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	serr := tusStatusError(false, resp.StatusCode, body)
	if errors.Is(serr, ErrTusUploadGone) {
		return nil
	}
	return fmt.Errorf("branchdam: tus delete: %w", serr)
}

// TusPatch streams body -- already positioned at offset -- as one PATCH of
// exactly sizeBytes-offset bytes (fixed Content-Length, never chunked).
// uploadURL is checked as in TusOffset.
//
// The PATCH that reaches sizeBytes makes the server ingest the file
// before it answers 204 with the result headers, which TusPatch returns
// as an *UploadResponse (BytesWritten is the bytes this call sent). It
// returns ErrTusResultUnknown when the server committed every byte but
// sent no X-Node-Uuid (look the node up by hash), ErrTusOffsetMismatch on
// a 204 short of sizeBytes, and ErrUploadHashMismatch when opts.Blake3Hash
// is set, X-Upload-Status is not DEDUPLICATED, and X-Blake3-Hash is missing
// or differs.
//
// Like Upload, the body and the response read are guarded by the idle
// watchdog (ErrUploadStalled). After ErrUploadStalled or a cancelled ctx,
// body may still be read by an abandoned goroutine and must not be
// reused (the readPrefix caveat); after any other return TusPatch first
// waits (up to the idle timeout) for that goroutine to stop reading, so
// the caller can seek body and resume. A refused rotated key is not
// retried here: the body cannot be replayed. observeAuth still reverts the key,
// so the caller's resume goes out with the previous one.
func (c *Client) TusPatch(ctx context.Context, uploadURL string, body io.Reader, offset, sizeBytes int64, opts UploadOptions) (*UploadResponse, error) {
	if offset < 0 || sizeBytes < 0 || offset > sizeBytes {
		return nil, fmt.Errorf("branchdam: tus patch: invalid offset %d for size %d", offset, sizeBytes)
	}
	opts, err := normalizeUploadHashes(opts)
	if err != nil {
		return nil, err
	}
	u, err := c.tusUploadURL(uploadURL)
	if err != nil {
		return nil, fmt.Errorf("branchdam: tus patch: %w", err)
	}
	remaining := sizeBytes - offset
	if body == nil {
		body = http.NoBody
	}

	upCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	idle := c.uploadIdleTimeout
	if idle <= 0 {
		idle = DefaultUploadIdleTimeout
	}
	onIdle := func() {
		cancel(fmt.Errorf("%w: no bytes sent for %s", ErrUploadStalled, idle))
	}
	stalled := func() error {
		if cause := context.Cause(upCtx); cause != nil && errors.Is(cause, ErrUploadStalled) {
			return cause
		}
		return nil
	}

	// The body reaches the transport through a pipe fed by its own
	// goroutine. A source Read that blocks (a hung mount) ignores ctx and
	// would hold the transport's body write -- and so Do -- forever;
	// closing the pipe when upCtx ends (the idle watchdog included)
	// unblocks the transport instead. The pump is then abandoned until its
	// Read returns, the accepted cost readPrefix documents. The pipe also
	// keeps req.GetBody nil, so the transport can never replay the body.
	//
	// On a normal return (any response, including a refusal) TusPatch
	// waits for the pump to stop reading body, so the caller can seek it
	// and resume. After a stall or a cancelled ctx it does not wait: the
	// pump may still be blocked in body's Read, and body must not be
	// reused.
	stopBody := func() {}
	var reqBody io.Reader = http.NoBody
	if remaining > 0 {
		watched := newIdleReader(io.LimitReader(body, remaining), idle, onIdle)
		stopBody = watched.stop
		defer watched.stop()
		pr, pw := io.Pipe()
		pumpDone := make(chan struct{})
		defer func() {
			_ = pr.Close()
			if upCtx.Err() != nil {
				return
			}
			select {
			case <-pumpDone:
			case <-time.After(idle):
			}
		}()
		stopClose := context.AfterFunc(upCtx, func() { _ = pr.CloseWithError(context.Cause(upCtx)) })
		defer stopClose()
		go func() {
			defer close(pumpDone)
			_, err := io.Copy(pw, watched)
			_ = pw.CloseWithError(err)
		}()
		reqBody = pr
	}
	req, err := http.NewRequestWithContext(upCtx, http.MethodPatch, u.String(), reqBody)
	if err != nil {
		return nil, fmt.Errorf("branchdam: tus patch: build request: %w", err)
	}
	// Fixed length, never chunked; 0 goes out as NoBody.
	req.ContentLength = remaining
	apiKey := c.currentKey()
	req.Header.Set("X-API-Key", apiKey)
	req.Header.Set("Tus-Resumable", tusVersion)
	req.Header.Set("Upload-Offset", strconv.FormatInt(offset, 10))
	req.Header.Set("Content-Type", tusPatchType)

	resp, err := c.uploadClient.Do(req)
	if err != nil {
		if cause := stalled(); cause != nil {
			return nil, fmt.Errorf("branchdam: tus patch: %w", cause)
		}
		return nil, fmt.Errorf("branchdam: tus patch: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if err := redirectError(resp); err != nil {
		return nil, fmt.Errorf("branchdam: tus patch: %w", err)
	}
	c.observeAuth(ctx, apiKey, resp.StatusCode)
	// From here only the response read is outstanding; it gets its own
	// watchdog, as in Upload.
	stopBody()
	respWatched := newIdleReader(io.LimitReader(resp.Body, maxUploadResponseBytes), idle, onIdle)
	defer respWatched.stop()
	respBody, err := io.ReadAll(respWatched)
	if err != nil {
		if cause := stalled(); cause != nil {
			return nil, fmt.Errorf("branchdam: tus patch: read response: %w", cause)
		}
		return nil, fmt.Errorf("branchdam: tus patch: read response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("branchdam: tus patch: %w", tusStatusError(false, resp.StatusCode, respBody))
	}

	got, err := parseUploadOffset(resp.Header)
	if err != nil {
		return nil, fmt.Errorf("branchdam: tus patch: %w", err)
	}
	switch {
	case got < sizeBytes:
		return nil, fmt.Errorf("%w: server holds %d of %d bytes", ErrTusOffsetMismatch, got, sizeBytes)
	case got > sizeBytes:
		return nil, fmt.Errorf("branchdam: tus patch: server reports offset %d beyond the upload length %d", got, sizeBytes)
	}
	out := &UploadResponse{
		NodeUUID:     resp.Header.Get("X-Node-Uuid"),
		Status:       resp.Header.Get("X-Upload-Status"),
		Blake3Hash:   resp.Header.Get("X-Blake3-Hash"),
		BytesWritten: remaining,
		// X-Lifecycle-State: TRASHED marks a DEDUPLICATED answer whose
		// only match is a trashed node.
		LifecycleState: resp.Header.Get("X-Lifecycle-State"),
	}
	if out.NodeUUID == "" {
		return nil, ErrTusResultUnknown
	}
	if !strings.EqualFold(out.Status, "DEDUPLICATED") && opts.Blake3Hash != "" && !strings.EqualFold(out.Blake3Hash, opts.Blake3Hash) {
		reported := out.Blake3Hash
		if reported == "" {
			reported = "no hash"
		}
		return nil, fmt.Errorf("%w: sent %s, server reports %s for node %s",
			ErrUploadHashMismatch, opts.Blake3Hash, reported, out.NodeUUID)
	}
	if raw := resp.Header.Get("X-Relative-Path"); raw != "" {
		rel, err := decodeRelativePathHeader(raw)
		if err != nil {
			return nil, fmt.Errorf("branchdam: tus patch: node %s: %w", out.NodeUUID, err)
		}
		out.RelativePath = rel
	}
	return out, nil
}

// tusDo sends one bodiless tus request (POST create, HEAD, DELETE) on the
// upload client and returns the response with its body read (bounded).
// Auth follows Upload: the key is read once, sent as X-API-Key (no
// signing -- the server exempts this path), and reported to observeAuth.
// No retry with a reverted key happens here; the caller retries.
//
// The response read runs under the idle watchdog, as in Upload and
// TusPatch: the upload client has no total deadline and
// ResponseHeaderTimeout bounds only the header wait, so a peer that sends
// headers and then stalls the body ends the request with a wrapped
// ErrUploadStalled instead of holding it until ctx ends.
func (c *Client) tusDo(ctx context.Context, method, target string, set func(http.Header)) (*http.Response, []byte, error) {
	upCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	idle := c.uploadIdleTimeout
	if idle <= 0 {
		idle = DefaultUploadIdleTimeout
	}
	onIdle := func() {
		cancel(fmt.Errorf("%w: no response bytes for %s", ErrUploadStalled, idle))
	}
	req, err := http.NewRequestWithContext(upCtx, method, target, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("build request: %w", err)
	}
	apiKey := c.currentKey()
	req.Header.Set("X-API-Key", apiKey)
	req.Header.Set("Tus-Resumable", tusVersion)
	if set != nil {
		set(req.Header)
	}
	resp, err := c.uploadClient.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if err := redirectError(resp); err != nil {
		return nil, nil, err
	}
	c.observeAuth(ctx, apiKey, resp.StatusCode)
	watched := newIdleReader(io.LimitReader(resp.Body, maxUploadResponseBytes), idle, onIdle)
	defer watched.stop()
	body, err := io.ReadAll(watched)
	if err != nil {
		if cause := context.Cause(upCtx); cause != nil && errors.Is(cause, ErrUploadStalled) {
			return nil, nil, fmt.Errorf("read response: %w", cause)
		}
		return nil, nil, fmt.Errorf("read response: %w", err)
	}
	return resp, body, nil
}

// tusUploadURL parses raw and accepts it only if it is on c.baseURL's
// scheme and host and names one upload under the tus mount: no userinfo,
// a clean path with a non-empty id after /api/v1/agent/uploads/tus/. A
// refusal wraps ErrTusUploadGone so a caller holding a saved URL starts a
// fresh upload.
func (c *Client) tusUploadURL(raw string) (*url.URL, error) {
	refuse := func(why string) error {
		return fmt.Errorf("%w: upload URL refused: %s", ErrTusUploadGone, why)
	}
	base, err := url.Parse(c.baseURL)
	if err != nil {
		return nil, refuse("base URL does not parse")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, refuse("does not parse")
	}
	if u.Opaque != "" || u.User != nil || u.Fragment != "" {
		return nil, refuse("not a plain upload URL")
	}
	if !strings.EqualFold(u.Scheme, base.Scheme) || !strings.EqualFold(u.Host, base.Host) {
		return nil, refuse("not on the configured server")
	}
	prefix := strings.TrimRight(base.Path, "/") + tusPath + "/"
	if !strings.HasPrefix(u.Path, prefix) || len(u.Path) == len(prefix) || path.Clean(u.Path) != u.Path {
		return nil, refuse("not under " + tusPath + "/")
	}
	return u, nil
}

// tusStatusError maps a non-2xx tus response to its sentinel, wrapping the
// *HTTPError so errors.As still reaches StatusCode and Body. create
// selects the create-time mapping (404/405/501 mean no tus mount).
func tusStatusError(create bool, status int, body []byte) error {
	httpErr := &HTTPError{StatusCode: status, Body: string(bytes.TrimSpace(body))}
	switch {
	case errors.Is(httpErr, ErrAccountDisabled):
		return httpErr // not a refusal of this upload: its URL stays good
	case create && (status == http.StatusNotFound || status == http.StatusMethodNotAllowed || status == http.StatusNotImplemented):
		return fmt.Errorf("%w: %w", ErrTusUnsupported, httpErr)
	case !create && (status == http.StatusNotFound || status == http.StatusGone):
		return fmt.Errorf("%w: %w", ErrTusUploadGone, httpErr)
	case status == http.StatusConflict:
		return fmt.Errorf("%w: %w", ErrTusOffsetMismatch, httpErr)
	case httpErr.tusCode() == codeTusChecksumMismatch:
		return fmt.Errorf("%w: %w", ErrTusChecksumMismatch, httpErr)
	case status == http.StatusBadRequest || status == http.StatusForbidden || status == http.StatusRequestEntityTooLarge:
		return fmt.Errorf("%w: %w", ErrTusUploadRejected, httpErr)
	}
	return httpErr
}

// tusMetadata renders Upload-Metadata: comma-separated "key base64(value)"
// pairs (standard base64), empty values omitted.
func tusMetadata(opts UploadOptions) string {
	pairs := []struct{ k, v string }{
		{"filename", opts.Filename},
		{"cameraModel", opts.CameraModel},
		{"blake3", opts.Blake3Hash},
		{"sourcePathHash", opts.SourcePathHash},
		{"sourceFolder", opts.SourceFolder},
	}
	if opts.CaptureTimestamp > 0 {
		pairs = append(pairs, struct{ k, v string }{"capturedAt", strconv.FormatInt(opts.CaptureTimestamp, 10)})
	}
	if opts.StorageLocationID > 0 {
		pairs = append(pairs, struct{ k, v string }{"storageLocationId", strconv.FormatInt(opts.StorageLocationID, 10)})
	}
	parts := make([]string, 0, len(pairs))
	for _, p := range pairs {
		if p.v != "" {
			parts = append(parts, p.k+" "+base64.StdEncoding.EncodeToString([]byte(p.v)))
		}
	}
	return strings.Join(parts, ",")
}

func parseUploadOffset(h http.Header) (int64, error) {
	raw := h.Get("Upload-Offset")
	if raw == "" {
		return 0, errors.New("response has no Upload-Offset")
	}
	off, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || off < 0 {
		return 0, fmt.Errorf("invalid Upload-Offset %q", raw)
	}
	return off, nil
}

// decodeRelativePathHeader reverses the server's X-Relative-Path encoding
// (each "/"-separated segment url.PathEscape'd). It is strict: a segment
// that does not unescape, that is empty, "." or "..", or that decodes to
// something containing "/" (an escaped separator that would change the
// path's shape) is an error, never passed through.
func decodeRelativePathHeader(raw string) (string, error) {
	segs := strings.Split(raw, "/")
	for i, s := range segs {
		d, err := url.PathUnescape(s)
		if err != nil {
			return "", fmt.Errorf("undecodable X-Relative-Path: %w", err)
		}
		if d == "" || d == "." || d == ".." || strings.Contains(d, "/") {
			return "", fmt.Errorf("invalid X-Relative-Path segment %q", s)
		}
		segs[i] = d
	}
	return strings.Join(segs, "/"), nil
}

// normalizeUploadHashes validates and lower-cases Blake3Hash and
// SourcePathHash exactly as Upload does.
func normalizeUploadHashes(opts UploadOptions) (UploadOptions, error) {
	if opts.SourcePathHash != "" {
		h := strings.ToLower(strings.TrimSpace(opts.SourcePathHash))
		if len(h) != 64 || !isHex(h) {
			return opts, fmt.Errorf("branchdam: invalid SourcePathHash: must be 64 lowercase hex characters")
		}
		opts.SourcePathHash = h
	}
	if opts.Blake3Hash != "" {
		h := strings.ToLower(strings.TrimSpace(opts.Blake3Hash))
		if len(h) != 64 || !isHex(h) {
			return opts, fmt.Errorf("branchdam: invalid Blake3Hash: must be 64 lowercase hex characters")
		}
		opts.Blake3Hash = h
	}
	return opts, nil
}
