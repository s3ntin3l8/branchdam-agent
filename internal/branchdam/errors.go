package branchdam

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"syscall"
)

// Sentinel validation errors, checked client-side before a request is ever
// sent -- the server does not validate an EVENT_EDGE_ATTACHED payload at
// enqueue time (202 regardless), so this package is the only place these
// can be caught before they burn retries and land FAILED with no feedback
// channel (plan gap 3).
var (
	ErrConfidenceOutOfRange  = errors.New("branchdam: confidence must be in (0,1] and >= 0.50")
	ErrInvalidTier           = errors.New("branchdam: tier must be 1, 2, or 3")
	ErrInvalidRelationship   = errors.New("branchdam: relationshipType is not one of the five accepted values")
	ErrReviewStateNotAllowed = errors.New("branchdam: reviewState must never be set by an agent")
)

// validTiers/validRelationships back ValidateEdgeAttached.
var validTiers = map[int64]bool{1: true, 2: true, 3: true}

var validRelationships = map[string]bool{
	RelationshipDerivedFrom:    true,
	RelationshipFinalExport:    true,
	RelationshipProxyOf:        true,
	RelationshipProjectSidecar: true,
	RelationshipDuplicateOf:    true,
}

// minConfidence matches the server's hard gate on EdgeAttachedPayload.Confidence.
const minConfidence = 0.50

// ValidateEdgeAttached checks the hard gates branchDAM's server enforces on
// EVENT_EDGE_ATTACHED, so a caller catches a bad payload before POSTing it
// rather than after: confidence must be in (0,1] AND >= 0.50 (a value
// outside that range is fatal server-side, zero retries), tier must be in
// {1,2,3}, relationshipType must be one of the five accepted values (not
// validated in Go server-side -- an unrecognized value hits a SQLite CHECK
// and is fatal), and reviewState must never be set (CONFIRMED/REJECTED is an
// outright error -- a human review decision is never the agent's to make).
func ValidateEdgeAttached(p EdgeAttachedPayload) error {
	if p.Confidence <= 0 || p.Confidence > 1 || p.Confidence < minConfidence {
		return ErrConfidenceOutOfRange
	}
	if !validTiers[p.Tier] {
		return ErrInvalidTier
	}
	if !validRelationships[p.RelationshipType] {
		return ErrInvalidRelationship
	}
	if p.ReviewState != "" {
		return ErrReviewStateNotAllowed
	}
	return nil
}

// Classification is the retry disposition for a failed agent API call:
// whether resending the same request later can succeed (Transient) or the
// server has refused it for a reason that will not change on its own
// (Fatal). The offline drainer (internal/ingest/drain.go) marks a rebase
// row terminally FAILED on ClassificationFatal (or on a capped run of
// CodeNodeNotFound) and retries everything else with backoff, so the
// default here is deliberately Transient: an
// error wrongly called fatal strands a row until an operator resets it
// (`queue-drain -retry-failed`), while one wrongly called transient merely
// costs a request every few minutes.
type Classification int

const (
	// ClassificationUnknown is the zero value. HTTPError.Classification
	// never returns it; it remains for callers that classify a non-HTTP
	// error themselves and want to say "can't tell" -- treat it as
	// transient.
	ClassificationUnknown Classification = iota
	ClassificationFatal
	ClassificationTransient
	// ClassificationAccountDisabled: the key is valid but the person who
	// paired the device is disabled (CodeAccountDisabled). Neither a
	// resend nor a re-pairing helps until an admin re-enables them, and
	// nothing is wrong with the request, so queued work is held, not failed.
	ClassificationAccountDisabled
)

// fatalCodes / transientCodes map the machine-readable `code` field of the
// server's problem+json error envelope (the table under "Errors" in
// branchDAM's docs/agent-api.md, constants in its internal/apierr) to a
// Classification. A recognized code wins over every other signal; an
// unrecognized or absent code falls through to the body hints and status
// rules below, so this package works against servers that predate the
// field and keeps working if a new code appears. Only codes whose HTTP
// status would give the wrong answer, or whose verdict should not depend on
// the status, are listed.
var fatalCodes = map[string]bool{
	"HASH_CONFLICT":     true, // node already has a different fullHash
	"NOT_NODE_OWNER":    true, // node was created by a different device
	"AGENT_ID_MISMATCH": true, // the request's agentId is not this device's
	"VALIDATION_FAILED": true, // request itself is malformed
	"READ_ONLY_TARGET":  true, // target resolves to a read-only, non-Tier-3 location
	CodePathReserved:    true, // target is in .trash/ or is a *.part file
	CodePathConflict:    true, // another live node already holds the target path

	CodeEventUUIDConflict: true, // the eventUuid is taken; this event can never be accepted under it

	// The tus routes' plain-text codes (tusCode), classed as their
	// single-request equivalents.
	"ERR_FORBIDDEN":                true,
	"ERR_INVALID_METADATA":         true,
	"ERR_INVALID_FILENAME":         true,
	"ERR_INVALID_CAMERA_MODEL":     true,
	"ERR_INVALID_PATH":             true,
	"ERR_INVALID_STORAGE_LOCATION": true,
	"ERR_SKIPPED_FILE":             true,
	"ERR_READ_ONLY_TARGET":         true,
	"ERR_UPLOAD_SIZE_EXCEEDED":     true,
}

var transientCodes = map[string]bool{
	"AUTH_INVALID_KEY":         true, // fixed by re-pairing or a config change, not by dropping the row
	"AUTH_INVALID_SIGNATURE":   true,
	"AUTH_NOT_CONFIGURED":      true, // server-side key misconfiguration
	CodeNodeNotFound:           true, // may be EVENT_NODE_CREATED not applied yet; Drain caps the retries
	"ARCHIVE_FILE_NOT_PRESENT": true, // NAS view on the server lags the agent's copy
	"STORAGE_NOT_CONFIGURED":   true, // server-side fix; also answered as 409
	"RATE_LIMITED":             true,
	CodeStorageFull:            true, // the server's disk is full: clears when space is freed, not by dropping the row
	"CHECKSUM_MISMATCH":        true, // the bytes were damaged on the way: send them again

	"ERR_TUS_UNAVAILABLE":        true,
	"ERR_UNAUTHORIZED":           true, // as AUTH_INVALID_KEY
	codeTusChecksumMismatch:      true,
	"ERR_STORAGE_NOT_CONFIGURED": true,
	"ERR_TOO_MANY_UPLOADS":       true,
	"ERR_UPLOAD_COMPLETE":        true, // the file is committed; it is looked up, not failed
	"ERR_INTERNAL_SERVER_ERROR":  true,
}

// CodePathReserved and CodePathConflict are the `code`s of the refusals
// POST /api/v1/agent/rebase gives for a target path it will never accept:
// 400 for a reserved path, 409 for one another live node holds.
const (
	CodePathReserved = "PATH_RESERVED"
	CodePathConflict = "PATH_CONFLICT"
)

// CodeEventUUIDConflict is the `code` of the 409 POST /api/v1/agent/events
// gives an eventUuid another device, or another event type, already used.
const CodeEventUUIDConflict = "EVENT_UUID_CONFLICT"

// codeTusChecksumMismatch is the tus routes' code for bytes that do not match
// the upload's blake3 metadata.
const codeTusChecksumMismatch = "ERR_CHECKSUM_MISMATCH"

// tusCode returns the ERR_* code of a tus route's plain-text "<code>:
// <message>" body, or "" for any other body.
func (e *HTTPError) tusCode() string {
	code, _, ok := strings.Cut(strings.TrimSpace(e.Body), ":")
	if !ok || !strings.HasPrefix(code, "ERR_") {
		return ""
	}
	return code
}

// CodeNodeNotFound is the `code` of a 404 for a UUID with no live node. The
// server marks it not retryable, but it also answers it for a node whose
// EVENT_NODE_CREATED has not been applied, so it classifies as transient and
// the caller bounds the retries.
const CodeNodeNotFound = "NODE_NOT_FOUND"

// CodeStorageFull is the `code` of a 507 answer: the server is out of disk
// space or quota. On a tus route the body is plain text starting with this
// code instead of a problem document.
const CodeStorageFull = "STORAGE_FULL"

// CodeAccountDisabled is the `code` of the 403 every agent route gives a
// valid device key whose pairing owner is disabled.
const CodeAccountDisabled = "ACCOUNT_DISABLED"

// ErrAccountDisabled matches, with errors.Is, any *HTTPError carrying
// CodeAccountDisabled.
var ErrAccountDisabled = errors.New("branchdam: the device owner's account is disabled")

// Is makes errors.Is(err, ErrAccountDisabled) work on an *HTTPError.
func (e *HTTPError) Is(target error) bool {
	return target == ErrAccountDisabled && e.Code() == CodeAccountDisabled
}

// transientBodyHints are messages from handleAgentRebase (branchDAM's
// internal/httpapi/routes.go) and the auth middleware that arrive as 400
// but describe a condition that clears by itself. Matched
// case-insensitively against the raw body, before the status rules, so
// each entry must be specific to its 400 source: a generic phrase here
// would override a genuine fatal refusal that happened to contain it.
var transientBodyHints = []string{
	// 400: Tier-3 target the server cannot see yet (archive mount lag).
	"no file exists there yet",
	"file does not exist there yet",
	// 400: the server's own stat of the target failed (I/O, mount down).
	"checking whether rebase target",
	// 400 from the auth middleware: the request body was cut off in transit.
	"failed to read request body",
}

// IsArchiveFileAbsent reports whether a rebase was refused because the server
// sees no file at the target path.
func (e *HTTPError) IsArchiveFileAbsent() bool {
	if e.Code() == "ARCHIVE_FILE_NOT_PRESENT" {
		return true
	}
	lower := strings.ToLower(e.Body)
	return strings.Contains(lower, "no file exists there yet") ||
		strings.Contains(lower, "file does not exist there yet")
}

// fatalBodyHints are server messages that name an explicit, permanent
// refusal arriving with a status that is otherwise transient.
var fatalBodyHints = []string{
	// 403 from handleAgentRebase's ownership check: this device's key did
	// not create the node, and retrying with the same key never will.
	"node was not created by this device",
}

// HTTPError is returned by client methods for any non-2xx response.
// 401/503 bodies from the auth middleware are plain text ("invalid or
// missing X-API-Key", "agent authentication is not configured"), not JSON --
// Body is always the raw response body, never assumed to be a parsed error
// struct.
//
// Body is preserved as a field so HTTPError.Classification() can read the
// server's error code and message, but Error() deliberately
// does NOT echo the body verbatim (audit S-7): a server that reflects
// the request payload back, or names the X-API-Key in its debug output,
// would otherwise be re-leaked into slog/crash-dump paths. The body is
// always available to callers via the Body field for structured logging
// or replay-driven debugging.
//
// IMPORTANT: callers logging this error MUST log err.Error() (the
// status-only message) rather than the *HTTPError struct via %+v or
// %#v -- both of those would dump the raw Body field verbatim,
// re-introducing the S-7 leak that Error()'s sanitization exists to
// prevent. To capture the body for diagnostic purposes, read httpErr.Body
// explicitly under a redactor-aware logger, never via the error's own
// formatted representation.
type HTTPError struct {
	StatusCode int
	Body       string
}

// Error returns a short, status-only message. The body is intentionally
// omitted -- see HTTPError's doc comment. Callers that need the body
// for logging or Classification read the Body field directly.
func (e *HTTPError) Error() string {
	return fmt.Sprintf("branchdam: server returned HTTP %d", e.StatusCode)
}

// problemDoc is the subset of an RFC 9457 problem+json body (Huma v2's
// error model) this package reads.
type problemDoc struct {
	Code   string `json:"code"`
	Title  string `json:"title"`
	Detail string `json:"detail"`
	Status int    `json:"status"`
}

// problem parses Body as a problem document. ok is false for a plain-text
// body (the auth middleware, Go's mux, a reverse proxy) or a JSON body with
// none of the problem fields.
func (e *HTTPError) problem() (problemDoc, bool) {
	var p problemDoc
	if err := json.Unmarshal([]byte(e.Body), &p); err != nil {
		return problemDoc{}, false
	}
	return p, p.Code != "" || p.Title != "" || p.Detail != "" || p.Status != 0
}

// Code returns the machine-readable error code from a problem+json body, or
// "" when the server sent none (every server before the uniform error
// envelope, and every plain-text body).
func (e *HTTPError) Code() string {
	p, _ := e.problem()
	return p.Code
}

// Reason returns the server's own explanation from a problem+json body (its
// detail, else its title), or "" for a plain-text body. It never returns the
// raw Body, so the S-7 sanitisation of Error() is kept for everything else.
func (e *HTTPError) Reason() string {
	p, _ := e.problem()
	if p.Detail != "" {
		return p.Detail
	}
	return p.Title
}

// IsStorageFull reports whether the server refused the request because its
// disk is full: the STORAGE_FULL code, or a 507 whose plain-text body (a tus
// route) starts with it. Resending cannot succeed until space is freed, but
// nothing is wrong with the request itself.
func (e *HTTPError) IsStorageFull() bool {
	if e.Code() == CodeStorageFull {
		return true
	}
	return e.StatusCode == http.StatusInsufficientStorage &&
		strings.HasPrefix(strings.TrimSpace(e.Body), CodeStorageFull)
}

// IsStorageFull reports whether err is (or wraps) a STORAGE_FULL answer.
func IsStorageFull(err error) bool {
	var httpErr *HTTPError
	return errors.As(err, &httpErr) && httpErr.IsStorageFull()
}

// Retryable reports whether resending the request later can succeed --
// i.e. Classification() is neither ClassificationFatal nor
// ClassificationAccountDisabled.
func (e *HTTPError) Retryable() bool {
	c := e.Classification()
	return c != ClassificationFatal && c != ClassificationAccountDisabled
}

// Classification decides, in order:
//
//  1. a recognized `code` in a problem+json body, or else a tus route's
//     plain-text ERR_* code (CodeAccountDisabled, fatalCodes /
//     transientCodes);
//  2. transientBodyHints, then fatalBodyHints, against the raw body;
//  3. the status. Only 400, 404, 409, 410, 413 and 422 are fatal, and only
//     when the body is a problem document -- i.e. the route's own handler
//     refused the request (Huma renders every handler error as one). For
//     POST /api/v1/agent/rebase (branchDAM's handleAgentRebase) those are:
//     400 for a malformed nodeUuid/fullHash/targetPath, a target no storage
//     location covers, a read-only non-Tier-3 target, or a reserved
//     .trash/ or *.part target (PATH_RESERVED); 404 "asset not found" for
//     an ARCHIVED node (rebasing would resurrect a superseded version; a
//     server that sends a code calls it NODE_NOT_FOUND, which step 1
//     decides); 409 for a fullHash that differs from the server's, or a
//     target path another live node holds (PATH_CONFLICT); 422 for a schema
//     violation. The same statuses in plain text come from the
//     auth middleware, Go's mux (a route an older server lacks) or a proxy,
//     and say nothing permanent about the request.
//
// Everything else is transient: 401/403 (key rejected or not yet accepted
// -- fixed by re-pairing or a config change, after which the queued rows
// must still go through), 408, 429, every 5xx including 503 "agent
// authentication is not configured", and any status this list does not
// name.
func (e *HTTPError) Classification() Classification {
	p, isProblem := e.problem()
	if p.Code == CodeAccountDisabled {
		return ClassificationAccountDisabled
	}
	code := p.Code
	if !isProblem {
		code = e.tusCode()
	}
	if fatalCodes[code] {
		return ClassificationFatal
	}
	if transientCodes[code] {
		return ClassificationTransient
	}

	lower := strings.ToLower(e.Body)
	for _, h := range transientBodyHints {
		if strings.Contains(lower, h) {
			return ClassificationTransient
		}
	}
	for _, h := range fatalBodyHints {
		if strings.Contains(lower, h) {
			return ClassificationFatal
		}
	}

	switch e.StatusCode {
	case http.StatusBadRequest, http.StatusNotFound, http.StatusConflict,
		http.StatusGone, http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity:
		if isProblem {
			return ClassificationFatal
		}
	}
	return ClassificationTransient
}

// IsTransportError reports whether err means the server could not be
// reached or stopped answering -- as opposed to a server that answered and
// refused. Upload mode queues a file on such an error instead of failing it
// (the verified local copy waits for the drain), and a drain pass stops
// sending further rows after one.
//
// It is a positive match, so an error it does not recognise is NOT
// transport-class:
//
//   - no HTTP response at all: a *url.Error from the HTTP client (dial,
//     DNS, TLS, connection reset or refused, a body cut off in transit),
//     a *net.OpError or *net.DNSError, ECONNRESET/ECONNREFUSED/EPIPE, an unexpected EOF, the
//     upload idle watchdog (ErrUploadStalled), or a deadline
//     (context.DeadlineExceeded);
//   - an *HTTPError with status 502, 503 or 504 (a proxy or the server
//     itself saying it is not there right now);
//   - a *RedirectError: server.baseUrl points somewhere that only forwards.
//
// A 502/503/504 whose body classifies as fatal (Classification) is not
// transport-class either: the server answered with a permanent refusal.
// context.Canceled is never transport-class (the operator or shutdown
// stopped the call), nor is ErrUploadHashMismatch, any other *HTTPError
// (401/403, 429, other 4xx and 5xx), or a plain error the agent raised
// itself (a server BLAKE3 that differs, a local copy that cannot be
// opened).
func IsTransportError(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, ErrUploadHashMismatch) {
		return false
	}
	var redirect *RedirectError
	if errors.As(err, &redirect) {
		return true
	}
	var httpErr *HTTPError
	if errors.As(err, &httpErr) {
		if httpErr.Classification() == ClassificationFatal {
			return false // an explicit refusal, whatever the status
		}
		switch httpErr.StatusCode {
		case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
			return true
		}
		return false
	}
	if errors.Is(err, ErrUploadStalled) || errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.EPIPE) {
		return true
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return true
	}
	// Not net.Error: a bare syscall.Errno satisfies it, so a local file
	// error (an EACCES opening the local copy) would read as transport.
	var opErr *net.OpError
	var dnsErr *net.DNSError
	return errors.As(err, &opErr) || errors.As(err, &dnsErr)
}
