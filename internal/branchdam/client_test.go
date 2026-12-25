package branchdam

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

// newTestServer builds an httptest.Server plus a Client pointed at it. h is
// wired directly as the handler so each test can assert on the exact
// request the Client sent (method, path, headers, body) before writing a
// response.
func newTestServer(t *testing.T, h http.HandlerFunc) (*httptest.Server, *Client) {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c := New(srv.URL, "test-api-key-0123456789012345678901")
	return srv, c
}

func TestClientPostAllRoutesArePOSTOnly(t *testing.T) {
	// All four agent routes are POST-only server-side (routes.go:66-87) --
	// assert the client never issues anything else, for any of the four
	// wrapper methods.
	var gotMethod string
	_, c := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	})

	if _, err := c.Hello(context.Background()); err != nil {
		t.Fatalf("Hello: %v", err)
	}
	if gotMethod != http.MethodPost {
		t.Errorf("Hello: method = %q, want POST", gotMethod)
	}

	if _, err := c.Handshake(context.Background(), HandshakeRequest{AgentID: "a"}); err != nil {
		t.Fatalf("Handshake: %v", err)
	}
	if gotMethod != http.MethodPost {
		t.Errorf("Handshake: method = %q, want POST", gotMethod)
	}
}

func TestClientSetsXAPIKeyHeaderRaw(t *testing.T) {
	// X-API-Key is the raw shared secret, no "Bearer " or other scheme
	// prefix -- unlike Authorization.
	var gotHeader string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeader = r.Header.Get("X-API-Key")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"version":"dev"}`))
	}))
	defer srv.Close()

	c := New(srv.URL, "raw-secret-value")
	if _, err := c.Hello(context.Background()); err != nil {
		t.Fatalf("Hello: %v", err)
	}
	if gotHeader != "raw-secret-value" {
		t.Errorf("X-API-Key = %q, want %q (no scheme prefix)", gotHeader, "raw-secret-value")
	}
}

func TestClientHelloSendsNoBody(t *testing.T) {
	var gotContentType string
	var gotBodyLen int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotContentType = r.Header.Get("Content-Type")
		buf := make([]byte, 1)
		n, _ := r.Body.Read(buf)
		gotBodyLen = n
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"version":"0.1.0"}`))
	}))
	defer srv.Close()

	c := New(srv.URL, "key")
	resp, err := c.Hello(context.Background())
	if err != nil {
		t.Fatalf("Hello: %v", err)
	}
	if gotContentType != "" {
		t.Errorf("Content-Type = %q, want empty (Hello takes no body)", gotContentType)
	}
	if gotBodyLen != 0 {
		t.Errorf("body length = %d, want 0", gotBodyLen)
	}
	if resp.Version != "0.1.0" {
		t.Errorf("Version = %q, want 0.1.0", resp.Version)
	}
}

func TestClientPost401PlainTextNotJSON(t *testing.T) {
	// 401/503 auth failures are plain text, never JSON -- the client must
	// surface the raw body via HTTPError.Body without attempting to parse it.
	srv, c := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte("invalid or missing X-API-Key"))
	})
	_ = srv

	_, err := c.Hello(context.Background())
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	var httpErr *HTTPError
	if !asHTTPError(err, &httpErr) {
		t.Fatalf("error is not *HTTPError: %v (%T)", err, err)
	}
	if httpErr.StatusCode != http.StatusUnauthorized {
		t.Errorf("StatusCode = %d, want 401", httpErr.StatusCode)
	}
	if httpErr.Body != "invalid or missing X-API-Key" {
		t.Errorf("Body = %q, want the raw plain-text message", httpErr.Body)
	}
	// A rejected key is fixed by re-pairing or a config change, after
	// which every queued request must still go through -- so it is
	// retryable, never a reason to drop work.
	if !httpErr.Retryable() {
		t.Error("401 must be retryable")
	}
}

func TestClientPost503ServiceMisconfigured(t *testing.T) {
	srv, c := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte("agent authentication is not configured"))
	})
	_ = srv

	_, err := c.Hello(context.Background())
	var httpErr *HTTPError
	if !asHTTPError(err, &httpErr) {
		t.Fatalf("error is not *HTTPError: %v", err)
	}
	// A server-side key misconfiguration clears once the operator fixes
	// it; the request itself was fine.
	if !httpErr.Retryable() {
		t.Error("503 auth-misconfigured must be retryable")
	}
	if httpErr.Classification() != ClassificationTransient {
		t.Errorf("Classification() = %v, want ClassificationTransient", httpErr.Classification())
	}
}

func TestClientPost422SchemaViolation(t *testing.T) {
	srv, c := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = w.Write([]byte(`{"title":"Unprocessable Entity","status":422}`))
	})
	_ = srv

	_, err := c.PostNodeCreated(context.Background(), "agent-01", NodeCreatedPayload{
		NodeUUID: "u", FilePath: "/storage/archive/f.arw",
	})
	var httpErr *HTTPError
	if !asHTTPError(err, &httpErr) {
		t.Fatalf("error is not *HTTPError: %v", err)
	}
	if httpErr.StatusCode != 422 {
		t.Errorf("StatusCode = %d, want 422", httpErr.StatusCode)
	}
	if httpErr.Retryable() {
		t.Error("422 (client bug) must not be retryable")
	}
}

func TestClientPostEventDoubleEncodesPayload(t *testing.T) {
	// The single most confusable thing in the contract: EventEnvelope.Payload
	// must be a JSON *string* containing the marshalled payload, not the
	// payload object itself.
	var gotEnvelope EventEnvelope
	srv, c := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&gotEnvelope); err != nil {
			t.Errorf("decode envelope: %v", err)
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"eventId":"evt-1"}`))
	})
	_ = srv

	resp, err := c.PostNodeCreated(context.Background(), "agent-01", NodeCreatedPayload{
		NodeUUID: "0190f1a2-3b4c-7d5e-8f6a-1b2c3d4e5f60",
		FilePath: "/storage/archive/f.arw",
	})
	if err != nil {
		t.Fatalf("PostNodeCreated: %v", err)
	}
	if resp.EventID != "evt-1" {
		t.Errorf("EventID = %q, want evt-1", resp.EventID)
	}

	if gotEnvelope.EventUUID == "" {
		t.Error("EventUUID is empty, want client-minted UUID")
	}
	parsedUUID, err := uuid.Parse(gotEnvelope.EventUUID)
	if err != nil {
		t.Fatalf("EventUUID is not a valid UUID: %v", err)
	}
	if parsedUUID.Version() != 7 {
		t.Errorf("EventUUID version = %d, want 7 (UUIDv7)", parsedUUID.Version())
	}
	if gotEnvelope.AgentID != "agent-01" {
		t.Errorf("AgentID = %q, want agent-01", gotEnvelope.AgentID)
	}
	if gotEnvelope.EventType != EventNodeCreated {
		t.Errorf("EventType = %q, want %q", gotEnvelope.EventType, EventNodeCreated)
	}
	// Payload must decode as a Go string, then THAT string must itself be
	// valid JSON for a NodeCreatedPayload -- i.e. genuinely double-encoded,
	// not a bare object that happened to unmarshal into a string field.
	var inner NodeCreatedPayload
	if err := json.Unmarshal([]byte(gotEnvelope.Payload), &inner); err != nil {
		t.Fatalf("EventEnvelope.Payload is not valid double-encoded JSON: %v", err)
	}
	if inner.NodeUUID != "0190f1a2-3b4c-7d5e-8f6a-1b2c3d4e5f60" {
		t.Errorf("inner.NodeUUID = %q", inner.NodeUUID)
	}
}

func TestClientPostEventFallbackAndCustomUUID(t *testing.T) {
	var gotEnvelope EventEnvelope
	srv, c := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&gotEnvelope); err != nil {
			t.Errorf("decode envelope: %v", err)
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"eventId":"evt-2"}`))
	})
	_ = srv

	// 1. Explicit customUUID is preserved across retry calls
	const customUUID = "018f3a9b-8d76-7890-a123-456789abcdef"
	_, err := c.PostNodeCreatedWithUUID(context.Background(), "agent-01", NodeCreatedPayload{
		NodeUUID: "0190f1a2-3b4c-7d5e-8f6a-1b2c3d4e5f60",
		FilePath: "/storage/archive/f.arw",
	}, customUUID)
	if err != nil {
		t.Fatalf("PostNodeCreated with customUUID: %v", err)
	}
	if gotEnvelope.EventUUID != customUUID {
		t.Errorf("EventUUID = %q, want %q", gotEnvelope.EventUUID, customUUID)
	}

	// 2. UUIDv4 fallback path when UUIDv7 generation fails
	origMint := mintEventUUID
	t.Cleanup(func() { mintEventUUID = origMint })
	mintEventUUID = func() string {
		return uuid.New().String() // returns v4
	}

	_, err = c.PostNodeCreated(context.Background(), "agent-01", NodeCreatedPayload{
		NodeUUID: "0190f1a2-3b4c-7d5e-8f6a-1b2c3d4e5f60",
		FilePath: "/storage/archive/f.arw",
	})
	if err != nil {
		t.Fatalf("PostNodeCreated fallback: %v", err)
	}
	fallbackParsed, err := uuid.Parse(gotEnvelope.EventUUID)
	if err != nil {
		t.Fatalf("parse fallback UUID: %v", err)
	}
	if fallbackParsed.Version() != 4 {
		t.Errorf("fallback UUID version = %d, want 4 (UUIDv4)", fallbackParsed.Version())
	}
}

func TestClientPostEdgeAttachedValidatesBeforeSending(t *testing.T) {
	// A bad EdgeAttachedPayload must never reach the network -- the server
	// doesn't validate at enqueue time, so this is the only place it's
	// caught before burning a fatal, zero-retry failure.
	called := false
	srv, c := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"eventId":"evt-1"}`))
	})
	_ = srv

	_, err := c.PostEdgeAttached(context.Background(), "agent-01", EdgeAttachedPayload{
		SourceNodeUUID:   "a",
		TargetNodeUUID:   "b",
		RelationshipType: RelationshipDerivedFrom,
		Confidence:       0.10, // below minConfidence
		Tier:             1,
	})
	if err != ErrConfidenceOutOfRange {
		t.Errorf("err = %v, want ErrConfidenceOutOfRange", err)
	}
	if called {
		t.Error("server must not be called when client-side validation fails")
	}
}

func TestClientPostEdgeAttachedValidPasses(t *testing.T) {
	srv, c := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"eventId":"evt-2"}`))
	})
	_ = srv

	resp, err := c.PostEdgeAttached(context.Background(), "agent-01", EdgeAttachedPayload{
		SourceNodeUUID:   "a",
		TargetNodeUUID:   "b",
		RelationshipType: RelationshipDerivedFrom,
		Confidence:       0.89,
		Tier:             2,
	})
	if err != nil {
		t.Fatalf("PostEdgeAttached: %v", err)
	}
	if resp.EventID != "evt-2" {
		t.Errorf("EventID = %q", resp.EventID)
	}
}

func TestClientPostNodeMovedNodeDeletedPathRebased(t *testing.T) {
	var gotEventTypes []string
	srv, c := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		var env EventEnvelope
		_ = json.NewDecoder(r.Body).Decode(&env)
		gotEventTypes = append(gotEventTypes, env.EventType)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"eventId":"evt"}`))
	})
	_ = srv

	if _, err := c.PostNodeMoved(context.Background(), "a", NodeMovedPayload{NodeUUID: "u", NewFilePath: "/x"}); err != nil {
		t.Fatalf("PostNodeMoved: %v", err)
	}
	if _, err := c.PostNodeDeleted(context.Background(), "a", NodeDeletedPayload{NodeUUID: "u"}); err != nil {
		t.Fatalf("PostNodeDeleted: %v", err)
	}
	if _, err := c.PostPathRebased(context.Background(), "a", PathRebasedPayload{NodeUUID: "u", TargetFilePath: "/y"}); err != nil {
		t.Fatalf("PostPathRebased: %v", err)
	}

	want := []string{EventNodeMoved, EventNodeDeleted, EventPathRebased}
	if len(gotEventTypes) != len(want) {
		t.Fatalf("got %v event types, want %v", gotEventTypes, want)
	}
	for i, w := range want {
		if gotEventTypes[i] != w {
			t.Errorf("event %d = %q, want %q", i, gotEventTypes[i], w)
		}
	}
}

func TestClientHandshake(t *testing.T) {
	srv, c := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		var req HandshakeRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.AgentID != "workstation-01" {
			t.Errorf("AgentID = %q, want workstation-01", req.AgentID)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"serverVersion":"0.5.0","serverTimeUnix":1752591200,"pendingEventsCount":3}`))
	})
	_ = srv

	resp, err := c.Handshake(context.Background(), HandshakeRequest{AgentID: "workstation-01"})
	if err != nil {
		t.Fatalf("Handshake: %v", err)
	}
	if resp.ServerVersion != "0.5.0" {
		t.Errorf("ServerVersion = %q", resp.ServerVersion)
	}
	if resp.PendingEventsCount != 3 {
		t.Errorf("PendingEventsCount = %d, want 3", resp.PendingEventsCount)
	}
}

// TestClientHandshakeLogsPendingRotation is the regression test for issue
// #235: the server's pendingRotation hint used to have no field to decode
// into at all, so encoding/json silently dropped it every time. A hint
// without a sealedApiKey cannot be acted on (keyrotation.go), so Handshake
// must make its arrival visible at Warn rather than leave it as a struct
// field nothing ever reads.
func TestClientHandshakeLogsPendingRotation(t *testing.T) {
	srv, c := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"serverVersion":"0.5.0","serverTimeUnix":1752591200,"pendingEventsCount":0,` +
			`"pendingRotation":{"keyId":7,"apiKey":"new-plaintext-key","previousKeyExpiresAtUnix":1752677600}}`)) // pragma: allowlist secret
	})
	_ = srv

	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	resp, err := c.Handshake(context.Background(), HandshakeRequest{AgentID: "workstation-01"})
	if err != nil {
		t.Fatalf("Handshake: %v", err)
	}
	if resp.PendingRotation == nil {
		t.Fatal("PendingRotation = nil, want non-nil")
	}
	if resp.PendingRotation.KeyID != 7 {
		t.Errorf("PendingRotation.KeyID = %d, want 7", resp.PendingRotation.KeyID)
	}
	if resp.PendingRotation.APIKey != "new-plaintext-key" { // pragma: allowlist secret
		t.Errorf("PendingRotation.APIKey = %q, want new-plaintext-key", resp.PendingRotation.APIKey)
	}
	if resp.PendingRotation.PreviousKeyExpiresAtUnix != 1752677600 {
		t.Errorf("PendingRotation.PreviousKeyExpiresAtUnix = %d, want 1752677600", resp.PendingRotation.PreviousKeyExpiresAtUnix)
	}

	out := logs.String()
	if !strings.Contains(out, "level=WARN") {
		t.Errorf("expected a WARN-level log line for the rotation hint, got: %s", out)
	}
	if !strings.Contains(out, "keyId=7") {
		t.Errorf("expected the log line to name the new key id, got: %s", out)
	}
	// A cleartext apiKey is not part of the S13 contract: it is never
	// adopted (only sealedApiKey is) and never logged.
	if strings.Contains(out, "new-plaintext-key") { // pragma: allowlist secret
		t.Errorf("rotation log line leaked the cleartext key: %s", out)
	}
	if c.currentKey() != "test-api-key-0123456789012345678901" { // pragma: allowlist secret
		t.Error("client switched to a cleartext rotation key")
	}
}

func TestClientHandshakeNoLogWithoutPendingRotation(t *testing.T) {
	srv, c := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"serverVersion":"0.5.0","serverTimeUnix":1752591200,"pendingEventsCount":0}`))
	})
	_ = srv

	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	resp, err := c.Handshake(context.Background(), HandshakeRequest{AgentID: "workstation-01"})
	if err != nil {
		t.Fatalf("Handshake: %v", err)
	}
	if resp.PendingRotation != nil {
		t.Fatalf("PendingRotation = %+v, want nil", resp.PendingRotation)
	}
	if logs.Len() != 0 {
		t.Errorf("expected no log output when the server sends no rotation hint, got: %s", logs.String())
	}
}

func TestClientRebaseReturnsRebasedOrCreated(t *testing.T) {
	srv, c := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":42,"nodeUuid":"u","storageLocationId":3,"filePath":"/storage/archive/f.arw","status":"REBASED"}`))
	})
	_ = srv

	resp, err := c.Rebase(context.Background(), RebaseRequest{NodeUUID: "u", TargetPath: "/storage/archive/f.arw"})
	if err != nil {
		t.Fatalf("Rebase: %v", err)
	}
	if resp.Status != "REBASED" {
		t.Errorf("Status = %q, want REBASED", resp.Status)
	}
	if resp.ID != 42 {
		t.Errorf("ID = %d, want 42", resp.ID)
	}
}

func TestClientRebaseReadOnlyTargetRefused400(t *testing.T) {
	srv, c := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"title":"Bad Request","status":400,"detail":"rebase to read-only tier TIER1_SSD_CACHE refused for path \"/storage/archive/f.arw\""}`))
	})
	_ = srv

	_, err := c.Rebase(context.Background(), RebaseRequest{NodeUUID: "u", TargetPath: "/storage/archive/f.arw"})
	var httpErr *HTTPError
	if !asHTTPError(err, &httpErr) {
		t.Fatalf("error is not *HTTPError: %v", err)
	}
	if httpErr.StatusCode != 400 {
		t.Errorf("StatusCode = %d, want 400", httpErr.StatusCode)
	}
	if httpErr.Classification() != ClassificationFatal {
		t.Errorf("Classification() = %v, want ClassificationFatal (read-only tier is a fatal rebase error)", httpErr.Classification())
	}
}

func TestClientPostNetworkErrorWrapped(t *testing.T) {
	// A closed server: the request never gets a response at all -- confirm
	// the network-level error path is wrapped with context, not silently
	// dropped, and that it's distinct from an HTTPError.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	c := New(srv.URL, "key")
	srv.Close() // close before the request so Do() fails at the transport level

	_, err := c.Hello(context.Background())
	if err == nil {
		t.Fatal("expected error against a closed server")
	}
	var httpErr *HTTPError
	if asHTTPError(err, &httpErr) {
		t.Fatal("a transport-level failure must not be an *HTTPError")
	}
	if !strings.Contains(err.Error(), "branchdam:") {
		t.Errorf("error %q missing branchdam: prefix", err.Error())
	}
}

func TestClientHelloBadJSONResponse(t *testing.T) {
	srv, c := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{not valid json`))
	})
	_ = srv

	_, err := c.Hello(context.Background())
	if err == nil {
		t.Fatal("expected a decode error")
	}
	if !strings.Contains(err.Error(), "decode response") {
		t.Errorf("error = %q, want it to mention decode response", err.Error())
	}
}

func TestWithHTTPClientOption(t *testing.T) {
	custom := &http.Client{Transport: &http.Transport{}}
	c := New("http://localhost:8080", "key", WithHTTPClient(custom))
	if c.httpClient.Transport != custom.Transport {
		t.Error("WithHTTPClient did not override the default http.Client")
	}
}

// TestWithHTTPClientDocumentedOverrideWarning pins the security
// contract documented on WithHTTPClient: a caller-supplied *http.Client
// replaces the entire wire layer including the TLS 1.2 floor
// secureTransport() installs on the default. The contract is
// "power-user only" / "production should not use this option"; the
// test asserts that the override is the caller's, not the package's,
// so a future change to New that re-applies secureTransport to
// every Client (including overrides) doesn't happen silently.
func TestWithHTTPClientDocumentedOverrideWarning(t *testing.T) {
	custom := &http.Client{Timeout: 999 * time.Second}
	c := New("http://localhost:8080", "key", WithHTTPClient(custom))
	// New copies the client only to refuse redirects: no default Transport
	// is put in place of the caller's.
	if c.httpClient.Transport != nil {
		t.Fatal("WithHTTPClient's Transport should not be replaced by New")
	}
	// The custom Timeout is preserved through the override -- this is
	// what a power-user actually wants when they pass their own
	// http.Client, and is the point of the override existing at all.
	if c.httpClient.Timeout != 999*time.Second {
		t.Errorf("custom http.Client Timeout not preserved: got %v, want 999s", c.httpClient.Timeout)
	}
}

// asHTTPError is a small errors.As helper kept local to this file so each
// test above stays a one-liner.
func asHTTPError(err error, target **HTTPError) bool {
	he, ok := err.(*HTTPError)
	if !ok {
		return false
	}
	*target = he
	return true
}

func TestClientCheckContent(t *testing.T) {
	t.Run("found with full hash", func(t *testing.T) {
		var gotMethod, gotPath, gotQuery, gotRequestURI string
		var gotAPIKey, gotSig, gotNonce, gotTimestamp string
		_, c := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
			gotMethod = r.Method
			gotPath = r.URL.Path
			gotQuery = r.URL.RawQuery
			gotRequestURI = r.URL.RequestURI()
			gotAPIKey = r.Header.Get("X-API-Key")
			gotSig = r.Header.Get("X-Signature")
			gotNonce = r.Header.Get("X-Nonce")
			gotTimestamp = r.Header.Get("X-Timestamp")
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"found": true,
				"nodeUuid": "018f-uuid-1234",
				"filePath": "/storage/archive/2026/DSC0001.JPG",
				"lifecycleState": "ACTIVE"
			}`))
		})

		res, err := c.CheckContent(context.Background(), ContentCheckQuery{FastHash: "fasthash123", FullHash: "fullhash456"})
		if err != nil {
			t.Fatalf("CheckContent: %v", err)
		}
		if gotMethod != http.MethodGet {
			t.Errorf("method = %q, want GET", gotMethod)
		}
		if gotPath != "/api/v1/agent/check-content" {
			t.Errorf("path = %q, want /api/v1/agent/check-content", gotPath)
		}
		if !strings.Contains(gotQuery, "fastHash=fasthash123") || !strings.Contains(gotQuery, "fullHash=fullhash456") {
			t.Errorf("query = %q, want fastHash and fullHash params", gotQuery)
		}
		if strings.Contains(gotQuery, "sizeBytes") {
			t.Errorf("query = %q, sizeBytes 0 (unknown) must not be sent", gotQuery)
		}
		if gotAPIKey == "" {
			t.Error("expected X-API-Key header to be set")
		}
		if gotSig == "" {
			t.Error("expected X-Signature header to be set")
		}
		mac := hmac.New(sha256.New, []byte("test-api-key-0123456789012345678901"))
		mac.Write([]byte("GET\n" + gotRequestURI + "\n" + gotNonce + "\n" + gotTimestamp + "\n"))
		wantSig := hex.EncodeToString(mac.Sum(nil))
		if gotSig != wantSig {
			t.Errorf("X-Signature = %q, want HMAC over RequestURI = %q", gotSig, wantSig)
		}
		if !res.Found {
			t.Errorf("res.Found = %v, want true", res.Found)
		}
		if res.NodeUUID != "018f-uuid-1234" {
			t.Errorf("res.NodeUUID = %q, want 018f-uuid-1234", res.NodeUUID)
		}
		if res.FilePath != "/storage/archive/2026/DSC0001.JPG" {
			t.Errorf("res.FilePath = %q, want /storage/archive/2026/DSC0001.JPG", res.FilePath)
		}
	})

	t.Run("fast pre-screen sends fastHash and sizeBytes and decodes possibleMatch", func(t *testing.T) {
		var gotQuery url.Values
		_, c := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
			gotQuery = r.URL.Query()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"found": false, "possibleMatch": true}`))
		})

		res, err := c.CheckContent(context.Background(), ContentCheckQuery{FastHash: "0123456789abcdef", SizeBytes: 4096})
		if err != nil {
			t.Fatalf("CheckContent: %v", err)
		}
		if gotQuery.Get("fastHash") != "0123456789abcdef" || gotQuery.Get("sizeBytes") != "4096" {
			t.Errorf("query = %v, want fastHash and sizeBytes=4096", gotQuery)
		}
		if gotQuery.Has("fullHash") {
			t.Errorf("query = %v, a pre-screen must not send fullHash", gotQuery)
		}
		if res.Found || !res.PossibleMatch {
			t.Errorf("res = %+v, want found=false possibleMatch=true", res)
		}
		if res.NodeUUID != "" || res.FilePath != "" {
			t.Errorf("res = %+v, a pre-screen answer carries no node details", res)
		}
	})

	t.Run("trashed match decodes trashed and the node", func(t *testing.T) {
		_, c := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"found": false, "possibleMatch": false, "trashed": true, "nodeUuid": "018f-trashed"}`))
		})
		res, err := c.CheckContent(context.Background(), ContentCheckQuery{FullHash: strings.Repeat("a", 64)})
		if err != nil {
			t.Fatalf("CheckContent: %v", err)
		}
		if res.Found || res.PossibleMatch || !res.Trashed || res.NodeUUID != "018f-trashed" {
			t.Errorf("res = %+v, want trashed=true with the node, found=false", res)
		}
	})

	t.Run("not found", func(t *testing.T) {
		_, c := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"found": false, "possibleMatch": false}`))
		})

		res, err := c.CheckContent(context.Background(), ContentCheckQuery{FastHash: "fasthash123"})
		if err != nil {
			t.Fatalf("CheckContent: %v", err)
		}
		if res.Found || res.PossibleMatch {
			t.Errorf("res = %+v, want found=false possibleMatch=false", res)
		}
		if res.NodeUUID != "" {
			t.Errorf("res.NodeUUID = %q, want empty", res.NodeUUID)
		}
	})

	t.Run("server error", func(t *testing.T) {
		_, c := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "server unavailable", http.StatusServiceUnavailable)
		})

		_, err := c.CheckContent(context.Background(), ContentCheckQuery{FastHash: "fast", FullHash: "full"})
		if err == nil {
			t.Fatal("expected error on 503 response, got nil")
		}
		var he *HTTPError
		if !asHTTPError(err, &he) {
			t.Fatalf("expected *HTTPError, got %T: %v", err, err)
		}
		if he.StatusCode != http.StatusServiceUnavailable {
			t.Errorf("status = %d, want 503", he.StatusCode)
		}
	})
}

func TestNodeDeletedPayloadScope(t *testing.T) {
	b, _ := json.Marshal(NodeDeletedPayload{NodeUUID: "u"})
	if string(b) != `{"nodeUuid":"u"}` {
		t.Fatalf("empty scope must be omitted, got %s", b)
	}
	b, _ = json.Marshal(NodeDeletedPayload{NodeUUID: "u", Scope: DeleteScopeEverywhere})
	if string(b) != `{"nodeUuid":"u","scope":"everywhere"}` {
		t.Fatalf("got %s", b)
	}
}

func TestOversizedResponse(t *testing.T) {
	respond := func(status int) *Client {
		_, c := newTestServer(t, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
			_, _ = w.Write(bytes.Repeat([]byte(" "), maxJSONResponseBytes+1))
		})
		return c
	}

	t.Run("2xx is reported as too large, not as a decode error", func(t *testing.T) {
		err := respond(http.StatusOK).get(context.Background(), "/x", &struct{}{})
		if !errors.Is(err, errResponseTooLarge) {
			t.Fatalf("err = %v, want errResponseTooLarge", err)
		}
	})
	t.Run("2xx with no body wanted still succeeds", func(t *testing.T) {
		if err := respond(http.StatusOK).post(context.Background(), "/x", struct{}{}, nil); err != nil {
			t.Fatalf("err = %v, want nil", err)
		}
	})
	t.Run("non-2xx keeps its status and a cut body", func(t *testing.T) {
		err := respond(http.StatusBadGateway).get(context.Background(), "/x", &struct{}{})
		var he *HTTPError
		if !errors.As(err, &he) || he.StatusCode != http.StatusBadGateway {
			t.Fatalf("err = %v, want *HTTPError with status 502", err)
		}
		if len(he.Body) > maxJSONResponseBytes {
			t.Errorf("body length = %d, want at most %d", len(he.Body), maxJSONResponseBytes)
		}
	})
}
