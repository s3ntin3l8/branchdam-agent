// Package branchdam is the REST client for branchDAM's agent-server
// contract (POST /api/v1/agent/{hello,handshake,events,rebase,resolve-snapshot}). Every
// struct in this file is a byte-for-byte mirror of the server's DTOs --
// internal/agent/types.go (payload structs) and internal/httpapi/routes.go
// (request/response envelopes) in the branchdam repo, at the commit named by
// ContractVersion below. Nothing under
// branchdam's internal/ is importable cross-module, so this is a
// hand-written, hand-synced mirror -- the same accepted boundary as
// branchdam's own web/src/api/types.ts vs. its Go backend. Get a field name
// wrong here and it either 422s (Huma schema validation) or silently
// vanishes (an extra omitempty on a field the server expects); there is no
// compiler to catch either.
package branchdam

import (
	"encoding/json"
	"strings"
)

// ContractVersion pins the specific branchdam commit this client's DTOs were
// built against, per issue #62's AC ("pin the specific contract version").
// `make contract-sync` sets it to the branchdam commit of the vendored
// contract fixtures (testdata/contract/SOURCE), alongside any struct changes
// the fixtures call for; TestContractSourceMatchesContractVersion fails if
// the two disagree, and conformance_test.go asserts it matches the committed
// golden fixture.
const ContractVersion = "branchdam@f4f481a8ccbef71c31d4ae260269b27173088929"

// Event type constants, matching the event_queue.event_type CHECK
// constraint (internal/agent/types.go in branchdam).
const (
	EventNodeCreated        = "EVENT_NODE_CREATED"
	EventEdgeAttached       = "EVENT_EDGE_ATTACHED"
	EventNodeMoved          = "EVENT_NODE_MOVED"
	EventNodeDeleted        = "EVENT_NODE_DELETED"
	EventPathRebased        = "EVENT_PATH_REBASED"
	EventVirtualNodeCreated = "EVENT_VIRTUAL_NODE_CREATED"
	EventNodeRestored       = "EVENT_NODE_RESTORED"
)

// Relationship types accepted by EdgeAttachedPayload.RelationshipType. Not
// validated by the Go server -- an unrecognized value hits a SQLite CHECK
// and is fatal with zero retries, so ValidateEdgeAttached below checks this
// client-side before ever sending the request.
const (
	RelationshipDerivedFrom    = "DERIVED_FROM"
	RelationshipFinalExport    = "FINAL_EXPORT"
	RelationshipProxyOf        = "PROXY_OF"
	RelationshipProjectSidecar = "PROJECT_SIDECAR"
	RelationshipDuplicateOf    = "DUPLICATE_OF"
)

// NodeCreatedPayload is the payload for EVENT_NODE_CREATED, marshalled to a
// JSON string and set as EventEnvelope.Payload (double-encoded -- sending it
// as a bare JSON object in the envelope is a 422). Mirrors
// internal/agent/types.go's NodeCreatedPayload field-for-field, including
// the two non-pointer, non-omitempty fields (NodeUUID, FilePath -- always on
// the wire), the four non-pointer omitempty fields (FileName, FileExt,
// SizeBytes, MtimeUnix -- vanish from the JSON at their zero value), and the
// rest as *T omitempty (nil means "not sent," not "sent as zero value").
type NodeCreatedPayload struct {
	NodeUUID string `json:"nodeUuid"`
	// StorageLocationID is deprecated and ignored server-side: the location
	// is always re-derived from FilePath via storage.Guard.Resolve. Kept
	// here only so an existing payload still round-trips; never send it
	// expecting effect.
	StorageLocationID int64   `json:"storageLocationId,omitempty"`
	FilePath          string  `json:"filePath"`
	FileName          string  `json:"fileName,omitempty"`
	FileExt           string  `json:"fileExt,omitempty"`
	SizeBytes         int64   `json:"sizeBytes,omitempty"`
	MtimeUnix         int64   `json:"mtimeUnix,omitempty"`
	FastHash          *string `json:"fastHash,omitempty"`
	FullHash          *string `json:"fullHash,omitempty"`
	// SourcePathHash is the lowercase SHA-256 hex (64 chars) of the file's
	// original workstation/card path -- the same value the streaming
	// upload sends as X-Source-Path-Hash (UploadOptions.SourcePathHash).
	// The server stores it in media_nodes.source_path_hash; a value that
	// isn't 64 hex characters is silently dropped there, not rejected.
	SourcePathHash     *string `json:"sourcePathHash,omitempty"`
	Phash              *int64  `json:"phash,omitempty"`
	CameraModel        *string `json:"cameraModel,omitempty"`
	CameraSerial       *string `json:"cameraSerial,omitempty"`
	LensModel          *string `json:"lensModel,omitempty"`
	CapturedAtUnix     *int64  `json:"capturedAtUnix,omitempty"`
	OriginalDocumentID *string `json:"originalDocumentId,omitempty"`
	DocumentID         *string `json:"documentId,omitempty"`
	DerivedFromID      *string `json:"derivedFromId,omitempty"`
	FilenameStem       *string `json:"filenameStem,omitempty"`
	// GPSLatitude/GPSLongitude are signed decimal degrees (Composite:
	// GPSLatitude/Longitude), not the unsigned EXIF: magnitude.
	GPSLatitude  *float64 `json:"gpsLatitude,omitempty"`
	GPSLongitude *float64 `json:"gpsLongitude,omitempty"`
}

// EdgeAttachedPayload is the payload for EVENT_EDGE_ATTACHED. Mirrors
// internal/agent/types.go's EdgeAttachedPayload exactly. EvidenceJSON is a
// JSON *object* (json.RawMessage) -- the opposite encoding from the
// envelope's own Payload field, which is a JSON *string*. See
// ValidateEdgeAttached for the hard gates the server enforces (some fatally,
// with zero retries) that are not caught by Huma schema validation at
// enqueue time.
type EdgeAttachedPayload struct {
	SourceNodeUUID   string          `json:"sourceNodeUuid"`
	TargetNodeUUID   string          `json:"targetNodeUuid"`
	SourceNodeID     int64           `json:"sourceNodeId,omitempty"`
	TargetNodeID     int64           `json:"targetNodeId,omitempty"`
	RelationshipType string          `json:"relationshipType"`
	Confidence       float64         `json:"confidence,omitempty"`
	Tier             int64           `json:"tier,omitempty"`
	Resolver         string          `json:"resolver,omitempty"`
	EvidenceJSON     json.RawMessage `json:"evidenceJson,omitempty"`

	// ReviewState is deprecated and ignored: review_state is always derived
	// server-side from (Confidence, Tier). Setting CONFIRMED/REJECTED here
	// is a fatal, zero-retry error -- never set it (see ValidateEdgeAttached).
	// Kept only so an existing payload still parses.
	ReviewState string `json:"reviewState,omitempty"`
}

// NodeMovedPayload is the payload for EVENT_NODE_MOVED.
type NodeMovedPayload struct {
	NodeUUID    string `json:"nodeUuid"`
	NewFilePath string `json:"newFilePath"`
	NewFileName string `json:"newFileName,omitempty"`
	// NewStorageLocationID is deprecated and ignored -- see
	// NodeCreatedPayload.StorageLocationID.
	NewStorageLocationID int64 `json:"newStorageLocationId,omitempty"`
	MtimeUnix            int64 `json:"mtimeUnix,omitempty"`
}

// NodeDeletedPayload is the payload for EVENT_NODE_DELETED.
type NodeDeletedPayload struct {
	NodeUUID string `json:"nodeUuid"`
	// Scope says where the delete applies: DeleteScopeHere (the server only
	// audits it), DeleteScopeEverywhere (it trashes the node even when
	// another device uploaded it) or DeleteScopeReview (it keeps the file,
	// hides it from Immich and lists it for review; only a server that
	// sends the handshake's deleteAction accepts it). Empty is omitted, which an older server
	// reads as its own default.
	Scope string `json:"scope,omitempty"`
}

// NodeRestoredPayload mirrors the server's payload for EVENT_NODE_RESTORED.
type NodeRestoredPayload struct {
	NodeUUID string `json:"nodeUuid"`
}

// Delete scopes of NodeDeletedPayload.Scope.
const (
	DeleteScopeHere       = "here"
	DeleteScopeEverywhere = "everywhere"
	DeleteScopeReview     = "review"
)

// Per-device delete settings the handshake's deleteDefault and deleteAction
// carry. DeleteActionHideAndReview is deleteAction only.
const (
	DeleteDefaultIgnore = "ignore"
	DeleteDefaultTrash  = "trash"
	DeleteDefaultAsk    = "ask"

	DeleteActionHideAndReview = "hide_and_review"
)

// PathRebasedPayload is the payload for EVENT_PATH_REBASED.
type PathRebasedPayload struct {
	NodeUUID       string `json:"nodeUuid"`
	TargetFilePath string `json:"targetFilePath"`
	TargetFileName string `json:"targetFileName,omitempty"`
	// TargetStorageLocationID is deprecated and ignored -- see
	// NodeCreatedPayload.StorageLocationID.
	TargetStorageLocationID int64   `json:"targetStorageLocationId,omitempty"`
	MtimeUnix               int64   `json:"mtimeUnix,omitempty"`
	FastHash                *string `json:"fastHash,omitempty"`
	// FullHash (BLAKE3-256, 64 hex) mirrors the server's
	// EVENT_PATH_REBASED payload, which can fill a known node's missing
	// full_hash. Wire parity only: no production path emits
	// EVENT_PATH_REBASED today (the live rebase is Client.Rebase /
	// RebaseRequest). Validated server-side the same way as
	// NodeCreatedPayload.FullHash.
	FullHash  *string `json:"fullHash,omitempty"`
	SizeBytes int64   `json:"sizeBytes,omitempty"`
}

// VirtualNodeCreated is the payload for EVENT_VIRTUAL_NODE_CREATED.
// Unlike NodeCreatedPayload, it carries no file metadata — the node
// represents an integration project (Resolve timeline, Premiere sequence,
// FCPXML bundle), not a physical file on disk. The FilePath uses a
// conventional absolute prefix (e.g. "/virtual/resolve/<agentID>/My%20Documentary-<hash>")
// that the Guard resolves lexically via an is_virtual storage location.
// The hash suffix is appended via uniqueTimelineSegment so distinct raw
// timeline names that sanitize to the same form (e.g. "A/B" vs "A-B")
// never collide on the server's file_path UNIQUE constraint.
type VirtualNodeCreated struct {
	NodeUUID     string          `json:"nodeUuid"`
	FilePath     string          `json:"filePath"`
	DisplayName  string          `json:"displayName"`
	ProjectType  string          `json:"projectType"`
	EvidenceJSON json.RawMessage `json:"evidenceJson,omitempty"`
}

// EventEnvelope is the request body for POST /api/v1/agent/events
// (internal/httpapi.AgentEventInput.Body in branchdam). All three fields are
// required:"true" server-side. Payload is the JSON-string-encoded (i.e.
// double-encoded) form of one of the payload structs above -- sending an
// object here is a 422. The server never validates Payload's contents at
// enqueue time; a malformed payload is accepted (202) and only dies later,
// asynchronously, in the drainer -- with no feedback channel back to the
// agent (plan gap 3).
type EventEnvelope struct {
	EventUUID string `json:"eventUuid,omitempty"`
	AgentID   string `json:"agentId"`
	EventType string `json:"eventType"`
	Payload   string `json:"payload"`
}

// EventResponse is the response body for POST /api/v1/agent/events
// (internal/httpapi.AgentEventOutput.Body in branchdam), returned on 202
// Accepted. 202 means "enqueued," never "applied."
type EventResponse struct {
	EventID string `json:"eventId"`
}

// HelloResponse is the response body for POST /api/v1/agent/hello
// (internal/httpapi.AgentHelloOutput.Body in branchdam). Note the field is
// "version", not "serverVersion" -- HandshakeResponse below uses the latter
// for the same concept. The two are NOT interchangeable; do not share one
// Go struct across both endpoints.
type HelloResponse struct {
	OK      bool   `json:"ok"`
	Version string `json:"version"`
}

// HandshakeRequest is the request body for POST /api/v1/agent/handshake
// (internal/agent.HandshakeRequest in branchdam). Per the plan's contract
// gap 2, this is NOT a resume mechanism: ClientVersion and
// LastProcessedEventUUID are accepted and never read server-side.
type HandshakeRequest struct {
	AgentID                string `json:"agentId"`
	ClientVersion          string `json:"clientVersion,omitempty"`
	LastProcessedEventUUID string `json:"lastProcessedEventUuid,omitempty"`
	// CurrentKeyID is accepted by the server for backward compatibility
	// and ignored: the server identifies the key from the request's
	// X-API-Key and reports it back as HandshakeResponse.CurrentKeyID.
	// Nothing in this codebase sets it.
	CurrentKeyID *int64 `json:"currentKeyId,omitempty"`
}

// HandshakeResponse is the response body for POST /api/v1/agent/handshake
// (internal/agent.HandshakeResponse in branchdam). Field is "serverVersion",
// not "version" (contrast HelloResponse). PendingEventsCount is
// server-global, not scoped to AgentID; AcknowledgedEventUUID only ever
// names a PROCESSED row, so it silently skips any FAILED ones (plan gap 2).
type HandshakeResponse struct {
	OK bool `json:"ok"`
	// ServerID identifies the server's library (a random UUID per database).
	ServerID      string `json:"serverId,omitempty"`
	ServerVersion string `json:"serverVersion"`
	// APIVersion, Capabilities and MinClientVersion are the server's
	// version negotiation fields. The client gates requests on Capabilities
	// (an empty list gates nothing) and the tray compares MinClientVersion
	// with its own version; APIVersion is not acted on.
	APIVersion            int      `json:"apiVersion,omitempty"`
	Capabilities          []string `json:"capabilities,omitempty"`
	MinClientVersion      string   `json:"minClientVersion,omitempty"`
	ServerTimeUnix        int64    `json:"serverTimeUnix"`
	AcknowledgedEventUUID string   `json:"acknowledgedEventUuid,omitempty"`
	PendingEventsCount    int64    `json:"pendingEventsCount"`
	// FailedEventsCount is this device's permanently failed events.
	FailedEventsCount int64  `json:"failedEventsCount,omitempty"`
	NamingTemplate    string `json:"namingTemplate,omitempty"`
	// CurrentKeyID is the id of the paired-device key this request
	// authenticated with; 0 (omitted) for any other caller.
	CurrentKeyID int64 `json:"currentKeyId,omitempty"`
	// PendingRotation is set when the pairing has a newer active key than
	// the one this request used. Client.Handshake acts on it (see
	// keyrotation.go).
	PendingRotation *PendingRotationHint `json:"pendingRotation,omitempty"`
	// StorageLocations lists the server's active Tier-3
	// (TIER3_MASTER_ARCHIVE) and Tier-0 (TIER0_LOCAL_STAGING) locations,
	// ordered by id. Read-only Tier-3 locations are included with
	// ReadOnly set. Absent (nil) from a server older than branchdam#848.
	StorageLocations []StorageLocation `json:"storageLocations,omitempty"`
	// IngestTarget reports the free space of the disk an upload that names
	// no target lands in. Nil from a server older than branchdam#1243.
	IngestTarget *IngestTarget `json:"ingestTarget,omitempty"`
	// TrashOnDeviceDeletion mirrors the server's handshake flag; this client
	// does not act on it
	// (contract-only; see docs/platform-support.md).
	TrashOnDeviceDeletion bool `json:"trashOnDeviceDeletion,omitempty"`
	// DeleteDefault is this device's delete default, set on the server's
	// Companion pairing page: DeleteDefaultIgnore, DeleteDefaultTrash or
	// DeleteDefaultAsk. Absent from a server older than branchdam#1260.
	DeleteDefault string `json:"deleteDefault,omitempty"`
	// DeleteAction is the full setting, including
	// DeleteActionHideAndReview, which DeleteDefault reports as "ask".
	// Absent from a server older than branchdam#887.
	DeleteAction string `json:"deleteAction,omitempty"`
	// PendingRemovalsCount is how many removals the server has queued for
	// this device (an "everywhere" trash): fetch them with ListRemovals.
	// Absent (0) from a server older than branchdam#1261.
	PendingRemovalsCount int `json:"pendingRemovalsCount,omitempty"`
	// InboxConfigured is true when the server has an inbox location, so
	// UploadInbox takes files. Absent (false) from a server without one.
	InboxConfigured bool `json:"inboxConfigured,omitempty"`
}

// IngestTarget is the handshake's ingestTarget: the server disk new uploads
// land on. LowSpace is the server's own verdict (free space under its
// margin).
type IngestTarget struct {
	StorageLocationID int64 `json:"storageLocationId,omitempty"`
	FreeBytes         int64 `json:"freeBytes"`
	TotalBytes        int64 `json:"totalBytes"`
	LowSpace          bool  `json:"lowSpace"`
}

// Storage location tiers the handshake's StorageLocations carries.
const (
	TierMasterArchive = "TIER3_MASTER_ARCHIVE"
	TierLocalStaging  = "TIER0_LOCAL_STAGING"
)

// StorageLocation is one entry of HandshakeResponse.StorageLocations.
// RootPath is the server-container absolute path of the location's root
// -- the containerPath side of a pathMappings entry.
type StorageLocation struct {
	ID       int64  `json:"id"`
	Name     string `json:"name"`
	Tier     string `json:"tier"`
	RootPath string `json:"rootPath"`
	ReadOnly bool   `json:"readOnly"`
}

// PendingRotationHint mirrors branchdam's own (unexported)
// pendingRotationDTO in internal/httpapi/routes.go.
type PendingRotationHint struct {
	// KeyID is the row id of the new key -- for logging and audit only.
	KeyID int64 `json:"keyId"`
	// APIKey is always "" from current servers: the new key is never sent
	// in the clear. Kept so the wire shape still parses.
	APIKey string `json:"apiKey"`
	// SealedAPIKey is the new key sealed for this device (OpenRotatedKey
	// opens it with the key the handshake used). Empty when the server
	// cannot deliver it -- it has no BRANCHDAM_SECRET_KEY, or the rotation
	// predates delivery; the device must then be re-paired by QR before
	// PreviousKeyExpiresAtUnix.
	SealedAPIKey string `json:"sealedApiKey,omitempty"`
	// PreviousKeyExpiresAtUnix is a Unix timestamp: when the caller's current
	// key stops working (0 = no expiry set).
	PreviousKeyExpiresAtUnix int64 `json:"previousKeyExpiresAtUnix"`
}

// UploadOptions configures headers for streaming upload to POST /api/v1/agent/upload.
type UploadOptions struct {
	Filename         string
	CameraModel      string
	CaptureTimestamp int64
	// Blake3Hash is the BLAKE3-256 (64 lowercase hex) of the body. The
	// server rejects bytes that don't match it (400 CHECKSUM_MISMATCH)
	// and answers 200 DEDUPLICATED without storing anything when a live
	// node already has it.
	Blake3Hash     string
	SourcePathHash string // SHA-256 hex (64 chars) of original workstation file path
	// SourceFolder is the name of the file's immediate parent folder on the
	// card (never a path), sent as X-Source-Folder. The server uses it only
	// when it is NNN_NNNN, to keep a timelapse or panorama set's folder.
	// The tus upload sends it as the sourceFolder metadata key.
	SourceFolder string
	// SizeBytes is the body length, sent as Content-Length when > 0.
	SizeBytes int64
	// StorageLocationID names the Tier-3 location the server stores the
	// file under, sent as X-Storage-Location-Id when > 0. 0 lets the
	// server pick its first writable Tier-3 location.
	// The tus upload sends it as the storageLocationId metadata key.
	StorageLocationID int64
}

// UploadResponse is the response body for POST /api/v1/agent/upload
// (internal/httpapi.AgentUploadResponse in branchdam), returned on 201 Created.
type UploadResponse struct {
	NodeUUID     string `json:"nodeUuid"`
	Status       string `json:"status"`
	BytesWritten int64  `json:"bytesWritten"`
	Blake3Hash   string `json:"blake3Hash"`
	RelativePath string `json:"relativePath,omitempty"`
	// LifecycleState is the lifecycle state of the node a DEDUPLICATED
	// answer names: ACTIVE or HIDDEN for a live match, TRASHED when the
	// server's only match is a trashed (not yet purged) node -- then
	// nothing was stored and nothing was restored. Empty from a server
	// before that answer existed, and on every non-DEDUPLICATED status.
	// On tus it is the X-Lifecycle-State header.
	LifecycleState string `json:"lifecycleState,omitempty"`
}

// TrashedOnServer reports whether the server refused the upload because its
// only match is a trashed node: a DEDUPLICATED answer with lifecycleState
// TRASHED. A server without the field never answers true.
func (r *UploadResponse) TrashedOnServer() bool {
	return r != nil && strings.EqualFold(r.Status, "DEDUPLICATED") && strings.EqualFold(r.LifecycleState, "TRASHED")
}

// RebaseRequest is the request body for POST /api/v1/agent/rebase
// (internal/agent.RebaseRequest in branchdam). Unlike the /events path, this
// call is synchronous: the server resolves the target path against
// storage.Guard immediately and returns either REBASED (known NodeUUID) or
// CREATED (unknown NodeUUID -- the agent is treated as the source of truth
// for an offline-staged file). A read-only, non-TIER3_MASTER_ARCHIVE target
// is refused (400); a TIER3_MASTER_ARCHIVE target is refused (400) unless
// the file already exists there.
type RebaseRequest struct {
	NodeUUID   string  `json:"nodeUuid"`
	TargetPath string  `json:"targetPath"`
	MtimeUnix  int64   `json:"mtimeUnix,omitempty"`
	FileName   string  `json:"fileName,omitempty"`
	FileExt    string  `json:"fileExt,omitempty"`
	SizeBytes  int64   `json:"sizeBytes,omitempty"`
	FastHash   *string `json:"fastHash,omitempty"`
	// FullHash is only consumed server-side on the unknown-NodeUUID (insert)
	// branch -- a known node's rebase never overwrites content hashes, so
	// this only matters for the rare case where this call arrives before its
	// EVENT_NODE_CREATED was applied. Set anyway, since we always have it on
	// hand (queue.Record.FullHash) and it's what unblocks
	// POST /api/v1/agent/node-status ever reporting "verified" for that node.
	FullHash *string `json:"fullHash,omitempty"`
	// StorageLocationID is deprecated and ignored -- see
	// NodeCreatedPayload.StorageLocationID.
	StorageLocationID int64 `json:"storageLocationId,omitempty"`
}

// RebaseResponse is the response body for POST /api/v1/agent/rebase
// (internal/agent.RebaseResponse in branchdam). Status is "REBASED" or
// "CREATED".
type RebaseResponse struct {
	ID                int64  `json:"id"`
	NodeUUID          string `json:"nodeUuid"`
	StorageLocationID int64  `json:"storageLocationId"`
	FilePath          string `json:"filePath"`
	Status            string `json:"status"`
}

// NodeStatusRequest is the request body for POST /api/v1/agent/node-status
// (internal/httpapi.AgentNodeStatusInput in branchdam) -- the first
// agent-reachable read endpoint; every other /api/v1/agent/* route is
// write-oriented. NodeUUIDs is capped server-side per call
// (400 on current branchDAM, 200 on older servers); internal/prune
// batches at nodeStatusBatchSize, within both.
type NodeStatusRequest struct {
	NodeUUIDs []string `json:"nodeUuids"`
}

// NodeStatusEntry is one NodeUUID's reported status. Found=false is not an
// error -- it means no media_nodes row currently has that node_uuid (never
// synced, or a stale UUID). Verified mirrors branchDAM's own
// ListPrunableNodes eligibility predicate: full_hash non-NULL and 64 hex
// characters (BLAKE3-256) -- LifecycleState/Tier are only meaningful when
// Found is true. FullHash is the node's stored BLAKE3-256 full_hash, so a
// client deleting its own copy can compare it with the hash it computed;
// empty when the node is not found, has no full hash, or the server
// predates the field (branchDAM #538).
type NodeStatusEntry struct {
	NodeUUID       string `json:"nodeUuid"`
	Found          bool   `json:"found"`
	LifecycleState string `json:"lifecycleState,omitempty"`
	Tier           string `json:"tier,omitempty"`
	Verified       bool   `json:"verified"`
	// FullHash is the node's stored BLAKE3-256 full_hash (empty when it has
	// none). prune compares it with the hash queue.db recorded at ingest.
	FullHash string `json:"fullHash,omitempty"`
	// IngestFullHash is the BLAKE3-256 of the bytes as ingested. The server
	// sends it only once it rewrote the file in place (which clears and later
	// replaces FullHash); empty otherwise and for servers predating the field.
	IngestFullHash string `json:"ingestFullHash,omitempty"`
}

// NodeStatusResponse is the response body for POST /api/v1/agent/node-status
// (internal/httpapi.AgentNodeStatusOutput in branchdam).
type NodeStatusResponse struct {
	Statuses []NodeStatusEntry `json:"statuses"`
}

// ContentCheckResult is the response body for GET /api/v1/agent/check-content.
//
// Found is true only for a definitive full-hash match, and only then are
// NodeUUID, FilePath, LifecycleState and RelativePath set. PossibleMatch
// answers the fast pre-screen (a fastHash, and size when both sides know
// it, matches a live ACTIVE or HIDDEN node); on a full-hash request it
// mirrors Found. Servers predating the pre-screen never send it.
type ContentCheckResult struct {
	Found          bool   `json:"found"`
	PossibleMatch  bool   `json:"possibleMatch"`
	NodeUUID       string `json:"nodeUuid,omitempty"`
	FilePath       string `json:"filePath,omitempty"`
	LifecycleState string `json:"lifecycleState,omitempty"`
	IndexingStatus string `json:"indexingStatus,omitempty"`
	// Trashed is true when the full-hash lookup matched only a trashed
	// (not yet purged) node: Found and PossibleMatch are then false (Found
	// means a live node only) and NodeUUID names the trashed node. The
	// content counts as new again once the server purges it. Servers
	// before it never send it.
	Trashed bool `json:"trashed,omitempty"`
	// RelativePath is the found node's path relative to its storage
	// location root (branchdam#832), set only when Found. Servers before
	// it never send it.
	RelativePath string `json:"relativePath,omitempty"`
}

// AgentScratchStorageDTO mirrors the scratchStorage sub-object of
// POST /api/v1/agent/telemetry on branchDAM server.
type AgentScratchStorageDTO struct {
	MountPath            string `json:"mountPath"`
	TotalBytes           int64  `json:"totalBytes"`
	FreeBytes            int64  `json:"freeBytes"`
	UsedBytes            int64  `json:"usedBytes"`
	MirrorsSizeBytes     int64  `json:"mirrorsSizeBytes"`
	RenderCacheSizeBytes int64  `json:"renderCacheSizeBytes"`
	ProxiesSizeBytes     int64  `json:"proxiesSizeBytes"`
	PrunableBytes        int64  `json:"prunableBytes"`
}

// AgentPruneStatsDTO mirrors the pruneStats sub-object of
// POST /api/v1/agent/telemetry on branchDAM server.
type AgentPruneStatsDTO struct {
	LastPruneTimestampUnix int64          `json:"lastPruneTimestampUnix"`
	LastReclaimedBytes     int64          `json:"lastReclaimedBytes"`
	LastPruneDurationMs    int64          `json:"lastPruneDurationMs"`
	PrunedItemCounts       map[string]int `json:"prunedItemCounts,omitempty"`
}

// AgentTelemetryInput is the request body for POST /api/v1/agent/telemetry.
type AgentTelemetryInput struct {
	AgentID        string                 `json:"agentId"`
	ClientVersion  string                 `json:"clientVersion,omitempty"`
	TimestampUnix  int64                  `json:"timestampUnix"`
	ScratchStorage AgentScratchStorageDTO `json:"scratchStorage"`
	PruneStats     *AgentPruneStatsDTO    `json:"pruneStats,omitempty"`
}

// AgentTelemetryOutput is the response body for POST /api/v1/agent/telemetry.
type AgentTelemetryOutput struct {
	OK                 bool  `json:"ok"`
	AcknowledgedAtUnix int64 `json:"acknowledgedAtUnix"`
}
