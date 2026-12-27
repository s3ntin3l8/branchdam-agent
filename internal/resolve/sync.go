package resolve

import (
	"context"
	"crypto/sha256"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/google/uuid"

	"github.com/s3ntin3l8/branchdam-agent/internal/branchdam"
	"github.com/s3ntin3l8/branchdam-agent/internal/nodeindex"
)

// SchemaMappingVersion is stamped into every emitted evidenceJson.
// Bump this whenever DefaultTimelineQuery changes in a way that could
// change which clips get emitted — it is what lets a future data-correction
// migration find every edge a particular schema-mapping version produced.
const SchemaMappingVersion = "resolve-projectdb-2"

// SnapshotSubmitter confirms graph reconciliation before Sync returns.
type SnapshotSubmitter interface {
	PostResolveSnapshot(ctx context.Context, snapshot branchdam.ResolveSnapshot) (*branchdam.ResolveSnapshotResponse, error)
}

// PathRewrite maps a Windows path prefix to a NAS/container path prefix.
// Longest-prefix matching is used (same convention as internal/ingest/pathmap).
type PathRewrite struct {
	From string // e.g. "D:\\Videos\\"
	To   string // e.g. "/storage/archive/videos/"
}

// Stats summarizes one Sync run.
type Stats struct {
	ClipsFound        int // unique file paths found in timelines
	Emitted           int // edges created or refreshed (or, in a dry run, that would have been)
	Unresolved        int // clips whose rewritten path had no node-index entry
	NoRewrite         int // clips whose Windows path matched no PathRewrite rule
	VirtualNodes      int // virtual project nodes in the snapshot
	EdgesAttached     int // PROJECT_SIDECAR edges the server created
	EvidenceOnly      int // clips whose evidence was logged but not sent (dry run mode)
	Unchanged         int // edges the server left as they were
	Removed           int // edges the server detached
	FileMissing       int // clips whose workstation path doesn't exist on disk
	Refreshed         int // existing unreviewed edges whose evidence changed
	ReviewedConflicts int // human-reviewed edges requiring manual reconciliation
	FilmsLinked       int // render jobs whose finished film the server found
}

// Syncer reads a Resolve project database and submits one complete snapshot
// of its timelines (virtual project nodes) and their clips' PROJECT_SIDECAR
// memberships, which the server reconciles.
type Syncer struct {
	DB    *DB
	Index nodeindex.Resolver
	// RewrittenIndex is an optional fallback resolver (the JSON FileIndex)
	// queried with the rewritten container path when Index does not match
	// the workstation path.
	RewrittenIndex nodeindex.Resolver
	// ContentIndex is an optional last-resort resolver (ContentHashResolver)
	// queried with the workstation path only after Index and RewrittenIndex
	// both miss.
	ContentIndex nodeindex.Resolver
	// FastHashes keeps fast hashes between passes; nil hashes anew each time.
	// Used instead of ContentIndex when the server matches clips, and for
	// rendered files.
	FastHashes     *FastHashCache
	SnapshotClient SnapshotSubmitter
	AgentID        string
	DatabaseURL    string
	Query          string // defaults to DefaultTimelineQuery if empty
	DryRun         bool
	PathRewrites   []PathRewrite
	VirtualRoot    string // root prefix for virtual paths, e.g. "/virtual/resolve"
	Logger         *slog.Logger
	// AllowNoMediaPaths syncs a database whose rows all have an empty media
	// file path as an empty snapshot; otherwise that fails as a likely schema
	// mismatch. Set it only for a database of a single project, which may hold
	// only titles and generators. It has no effect with a custom Query, which
	// skips the schema check.
	AllowNoMediaPaths bool

	LegacyTimelineNodeUUIDs []string
	LegacyTimelineIDs       []string // derive UUID after resolving effective AgentID
	RetireScopeID           string
	OnSuccessfulSnapshot    func(scopeID string) error
}

func (s *Syncer) logger() *slog.Logger {
	if s.Logger != nil {
		return s.Logger
	}
	return slog.Default()
}

// VirtualNodeUUID generates a deterministic UUID for a virtual project node
// from the agent ID, stable database timeline ID, and credential-free database
// identity. Agent scope is required because branchDAM enforces live paths
// globally: two workstations syncing the same shared Resolve database must not
// claim the same virtual node. Password rotation therefore cannot create a
// second node, while separate agents and same-named timelines remain distinct.
func VirtualNodeUUID(agentID, timelineID, databaseURL string) string {
	return virtualNodeUUIDFromIdentity(agentID, timelineID, databaseIdentity(databaseURL))
}

func virtualNodeUUIDFromIdentity(agentID, timelineID, identity string) string {
	h := sha256.Sum256([]byte(agentID + "\x00" + timelineID + "\x00" + identity))
	// UUID v4 from first 16 bytes of SHA-256, set version and variant bits.
	u := h[:16]
	u[6] = (u[6] & 0x0f) | 0x40 // version 4
	u[8] = (u[8] & 0x3f) | 0x80 // variant RFC 4122
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		u[0:4], u[4:6], u[6:8], u[8:10], u[10:16])
}

// legacyVirtualNodeUUID reproduces the identity algorithm used by the delta
// event sync before complete snapshots preserved PostgreSQL database-selecting
// query parameters. It is used only to claim and retire those old nodes during
// the first successful snapshot migration.
func legacyVirtualNodeUUID(agentID, timelineID, databaseURL string) string {
	u, err := url.Parse(databaseURL)
	if err != nil {
		return virtualNodeUUIDFromIdentity(agentID, timelineID, databaseURL)
	}
	u.User = nil
	u.RawQuery = ""
	u.ForceQuery = false
	u.Fragment = ""
	return virtualNodeUUIDFromIdentity(agentID, timelineID, u.String())
}

// virtualFilePath returns a collision-free virtual path for a project node.
func virtualFilePath(virtualRoot, nodeUUID string) string {
	return path.Clean(virtualRoot + "/" + nodeUUID)
}

// virtualDisplayName returns a human-readable label for a virtual project node.
func virtualDisplayName(timelineName string) string {
	return "Resolve: " + timelineName
}

// resolveAgentID returns a stable per-install identifier for the Resolve
// integration. It prefers the configured ID, then the OS machine ID, then a
// generated UUID persisted below the user's config directory. Hostnames are
// deliberately excluded because cloned machines can share them.
func resolveAgentID(cfgAgentID, machineIDPath, persistentIDPath string, logger *slog.Logger) (string, error) {
	if cfgAgentID != "" {
		return cfgAgentID, nil
	}
	if b, err := os.ReadFile(machineIDPath); err == nil {
		id := strings.TrimSpace(string(b))
		if id != "" {
			return id, nil
		}
	}
	if b, err := os.ReadFile(persistentIDPath); err == nil {
		id := strings.TrimSpace(string(b))
		if id != "" {
			return id, nil
		}
	}
	newID := uuid.New().String()
	if err := os.MkdirAll(filepath.Dir(persistentIDPath), 0o755); err != nil {
		return "", fmt.Errorf("resolve: create persistent-id dir: %w", err)
	}
	if err := os.WriteFile(persistentIDPath, []byte(newID+"\n"), 0o644); err != nil {
		return "", fmt.Errorf("resolve: write persistent-id file: %w", err)
	}
	if logger != nil {
		logger.Warn("resolve: agentId empty; minted per-install ID; set agentId explicitly for shared-workstation deployments",
			"persistentIDPath", persistentIDPath)
	}
	return newID, nil
}

// ensureAgentID fills an empty AgentID with this install's stable ID.
func (s *Syncer) ensureAgentID() error {
	if s.AgentID != "" {
		return nil
	}
	configDir, err := os.UserConfigDir()
	if err != nil {
		return fmt.Errorf("resolve: config dir unavailable and agentId not configured: %w", err)
	}
	persistentIDPath := filepath.Join(configDir, "branchdam-agent", "resolve-install-id")
	id, err := resolveAgentID("", "/etc/machine-id", persistentIDPath, s.logger())
	if err != nil {
		return err
	}
	s.AgentID = id
	return nil
}

// RetireScope posts an empty snapshot for scopeID, which deactivates that
// scope's unreviewed edges. Call it only for a database that is certainly no
// longer a source. A dry run posts nothing. DB is not used.
func (s *Syncer) RetireScope(ctx context.Context, scopeID string) (Stats, error) {
	if s.DryRun {
		return Stats{}, nil
	}
	if s.SnapshotClient == nil {
		return Stats{}, fmt.Errorf("resolve: snapshot client unavailable")
	}
	if err := s.ensureAgentID(); err != nil {
		return Stats{}, err
	}
	response, err := s.SnapshotClient.PostResolveSnapshot(ctx, branchdam.ResolveSnapshot{
		AgentID: s.AgentID, ScopeID: scopeID,
		Timelines:   []branchdam.ResolveSnapshotTimeline{},
		Memberships: []branchdam.ResolveSnapshotMembership{},
	})
	if err != nil {
		return Stats{}, fmt.Errorf("resolve: retire scope: %w", err)
	}
	return Stats{Removed: response.Removed, ReviewedConflicts: response.ReviewedConflicts}, nil
}

// Sync reads timeline clips from s.DB and submits them as one snapshot (see
// syncSnapshot). In dry-run mode nothing changes: a server that matches clips
// is asked for the counts, and any other is not called.
func (s *Syncer) Sync(ctx context.Context) (Stats, error) {
	query := s.Query
	if query == "" {
		query = DefaultTimelineQuery
	}
	if err := s.ensureAgentID(); err != nil {
		return Stats{}, err
	}
	if s.Query == "" {
		if err := s.DB.CheckSchema(ctx); err != nil {
			return Stats{}, err
		}
	}

	clips, noMediaPath, err := s.DB.TimelineClips(ctx, query)
	if err != nil {
		return Stats{}, fmt.Errorf("resolve: read timeline clips: %w", err)
	}
	if noMediaPath > 0 && len(clips) == 0 && (!s.AllowNoMediaPaths || s.Query != "") {
		return Stats{}, fmt.Errorf("resolve: read timeline clips: timeline query returned an empty media_file_path in all %d rows — likely a schema mismatch", noMediaPath)
	}
	if noMediaPath > 0 {
		s.logger().Info("resolve-sync: skipping timeline items with an empty media file path",
			"count", noMediaPath)
	}
	// Read on the same connection as the clips, before any file is read.
	return s.syncSnapshot(ctx, clips, s.readRenderJobs(ctx))
}

// databaseIdentity removes credentials and transport-only query parameters
// before a DSN participates in persistent virtual-node identity. PostgreSQL
// identity-bearing parameters such as dbname, service, host, port, and
// search_path are retained and canonicalized; SQLite connection parameters
// do not identify a different catalog file.
func databaseIdentity(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return rawURL
	}
	u.User = nil
	if u.Scheme == "postgres" || u.Scheme == "postgresql" {
		q, queryErr := url.ParseQuery(u.RawQuery)
		if queryErr != nil {
			u.Fragment = ""
			return u.String()
		}
		for key := range q {
			if databaseQueryParameterIsCredential(key) || databaseQueryParameterIsTransportOnly(key) {
				q.Del(key)
			}
		}
		u.RawQuery = q.Encode()
		u.ForceQuery = false
	} else {
		u.RawQuery = ""
		u.ForceQuery = false
	}
	u.Fragment = ""
	return u.String()
}

func databaseQueryParameterIsCredential(key string) bool {
	switch strings.ToLower(key) {
	case "user", "password", "passfile", "sslpassword", "sslcert", "sslkey", "sslrootcert", "sslcrl", "sslcrldir":
		return true
	default:
		return false
	}
}

func databaseQueryParameterIsTransportOnly(key string) bool {
	switch strings.ToLower(key) {
	case "sslmode", "channel_binding", "connect_timeout", "application_name", "fallback_application_name",
		"keepalives", "keepalives_idle", "keepalives_interval", "keepalives_count", "tcp_user_timeout",
		"krbsrvname", "gsslib":
		return true
	default:
		return false
	}
}

// StripCredentials removes userinfo and credential-bearing query parameters
// from a database URL so it can be safely logged. A malformed URL, or anything
// that is not a file: or PostgreSQL URL (a libpq "password=..." string parses
// as a path), is never echoed because it may contain an unparseable secret.
//
// Exported because cmd/branchdam-agent's auto-detect logging path needs
// to render a discovered URL without leaking its userinfo. PR #196
// briefly un-exported it (no consumer outside the package then); this
// consumer makes the export load-bearing again -- re-exporting is
// preferable to a byte-identical second copy in cmd/ that would drift.
func StripCredentials(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return "<redacted-database-url>"
	}
	switch u.Scheme {
	case "file", "postgres", "postgresql":
	default:
		if strings.ContainsAny(rawURL, "=@") {
			return "<redacted-database-url>"
		}
	}
	u.User = nil
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return "<redacted-database-url>"
	}
	for key := range q {
		if databaseQueryParameterIsCredential(key) {
			q.Del(key)
		}
	}
	u.RawQuery = q.Encode()
	u.ForceQuery = false
	return u.String()
}

// schemeOnly returns just the scheme portion of a database URL
// (e.g. "postgres", "file") for minimal evidence stamping.
// Returns the original string if parsing fails.
func schemeOnly(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return rawURL
	}
	return u.Scheme
}

// rewritePath applies the longest-prefix match from rewrites to windowsPath.
// Returns the rewritten path and true on match, or empty string and false
// when no prefix matches. Backslashes in the input are normalized to forward
// slashes in the output (matching nodeindex.Resolver's verbatim convention).
//
// YAML snippet: D:\\Videos\\ (double-quoted, escaped backslash) and
// 'D:\Videos\' (single-quoted, literal backslash) both yield the same
// in-memory string D:\Videos\ — either form works. The trailing backslash
// is what makes the prefix match correctly (e.g. D:\Videos\ matches
// D:\Videos\file.mp4 but not D:\VideosExtra\file.mp4).
func rewritePath(rewrites []PathRewrite, windowsPath string) (string, bool) {
	// Normalize backslashes to forward slashes (Windows paths use backslashes,
	// but nodeindex and branchdam use forward slashes).
	normalized := strings.ReplaceAll(windowsPath, "\\", "/")
	bestPrefixLen := -1
	bestRewrite := PathRewrite{}
	for _, rw := range rewrites {
		from := strings.ReplaceAll(rw.From, "\\", "/")
		if !strings.HasPrefix(normalized, from) {
			continue
		}
		if len(from) > bestPrefixLen {
			bestPrefixLen = len(from)
			bestRewrite = rw
		}
	}
	if bestPrefixLen < 0 {
		return "", false
	}
	// Replace the matched prefix with the target.
	rest := normalized[bestPrefixLen:]
	to := strings.ReplaceAll(bestRewrite.To, "\\", "/")
	rewritten := strings.TrimRight(to, "/") + "/" + rest
	rewritten = filepath.Clean(rewritten)
	return filepath.ToSlash(rewritten), true
}
