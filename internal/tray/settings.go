package tray

// SettingsView is a read-only snapshot of the on-disk configuration
// fields the settings menu renders. Booleans/enums render as native
// checkboxes/submenus directly from these fields; the free-text fields
// are edited via Settings.SetString instead.
type SettingsView struct {
	ConfigPath string

	StartOnLogin       bool
	ConfirmDestructive bool

	SelfUpdateEnabled bool
	// SelfUpdateCheckIntervalHrs mirrors config.SelfUpdateConfig.CheckIntervalHours
	// verbatim: 0 means unset (defaults to 24 elsewhere), negative means
	// "never re-check after the initial one."
	SelfUpdateCheckIntervalHrs int

	RequireUnbuffered    bool
	RequireDCIM          bool
	PauseUploadOnMetered bool
	AutoEject            bool

	ServerBaseURL   string
	ServerAPIKeySet bool

	AgentID       string
	ArchiveRoot   string
	LocalEditRoot string
	// EditInboxFolder is ingest.editInboxFolder ("" = off).
	EditInboxFolder string
	// NamingTemplate is overwritten by the branchDAM server's handshake
	// response on every tray startup/reload whenever the server returns a
	// non-empty value (cmd/branchdam-agent/settings.go's resolveServerConfig)
	// -- which, per the server's own agent-handshake handler, it always
	// does (falling back to naming.DefaultPathTemplate when unset). The
	// overwrite is in-memory only: an operator's own edit survives in
	// config.yaml but is shadowed by this field on the very next reload.
	// See AGENTS.md invariant 17(d). Settings windows render this
	// read-only rather than editable for that reason.
	NamingTemplate string
	// PathMappingEntries is the canonical, editable representation of
	// pathMappings -- the "workstationPath:containerPath, ..." comma/colon
	// string format was retired (issue #236): it silently corrupted any
	// path containing a comma, and every consumer (the Wails Settings
	// window, this struct) had already moved to the structured form.
	PathMappingEntries []PathMappingEntry
	AllowedExtensions  []string
	// CardRoots are the parent directories the ingest engine watches for
	// newly mounted removable card volumes (config.IngestConfig.CardRoots).
	// An empty slice means auto-detection is off (AGENTS.md invariant 14's
	// "empty roots early-returns without starting a [detector]" path), not
	// "unset" -- there is no separate CardRootsSet companion field the way
	// ServerAPIKeySet/CatalogPathSet exist for secrets, since there is
	// nothing here to mask.
	CardRoots []string
	// Platform is the agent's runtime.GOOS, so the Settings window can show
	// the card mount folder example that applies to this machine.
	Platform string

	// RestartRequired is true once a change to a restart-only field has
	// been saved but not yet applied; RestartRequiredKeys names them
	// (dotted config keys: tray.statusAddr, offline.queueDbPath,
	// offline.drainIntervalSecs, prune.enabled when switched on,
	// prune.intervalMinutes, selfUpdate.*). Each is read once at startup
	// -- tray.statusAddr's listener, the queue.db handle, the drain/prune
	// timers, the self-update agent -- so a reload can't apply it.
	// (ingest.pollIntervalSecs and ingest.requireDCIM are live: the
	// reload's Reconfigure restarts the detector with them, after any
	// in-flight ingest.) The menu surfaces
	// "Restart now" and the Settings window names the field rather than
	// silently pretending the change already took effect.
	RestartRequired     bool
	RestartRequiredKeys []string

	// ApplyPending is true while a saved change to the ingest engine
	// (server, roots, template, ...) waits for an in-flight ingest to
	// finish before it takes effect -- Runner.Reconfigure never swaps the
	// engine under a card mid-copy, and never makes the save wait for it.
	ApplyPending bool

	// UploadStream is ingest.uploadStream's effective value
	// (config.IngestConfig.EffectiveUploadStream: an explicit key wins;
	// absent, an install with an archiveRoot keeps NAS mode and every
	// other one uploads). It is editable through SetBool
	// ("ingest.uploadStream"); a save made during an ingest swaps the
	// engine and the runner's mode flags together once that ingest finishes
	// (ApplyPending). OfflineQueueConfigured says
	// whether an offline queue is configured (offline.queueDbPath,
	// editable as QueueDBPath below). ArchiveRootRequired
	// is the exact same boolean cmd/branchdam-agent/settings.go's
	// missingRequiredFields computes (both call the shared
	// archiveRootRequired helper), so the window's required-marker can
	// never silently drift from status.missingFields, the authoritative
	// source for configIncomplete. Since the upload queue (issue #404) a
	// queue no longer makes the archive required in upload mode, so
	// ArchiveRootRequired is just "not upload mode"; OfflineQueueConfigured
	// says whether a queue path resolved (the default or an explicit one).
	UploadStream           bool
	OfflineQueueConfigured bool
	ArchiveRootRequired    bool
	// OfflineQueuePathExplicit is config.Config.QueueDBPathExplicit: a
	// hand-set offline.queueDbPath. NAS mode then needs
	// offline.tier0ContainerRoot (cmd/branchdam-agent's tier0Problem), so
	// the Storage panel offers that dropdown in upload mode too, where a
	// switch to NAS mode would otherwise be refused with no way to set it.
	OfflineQueuePathExplicit bool
	// OfflineQueueEnabled is offline.queueEnabled (unset reads as true).
	// The Queue panel says "off" only when this is false; a queue that is
	// on but did not open is reported as such, not as switched off.
	OfflineQueueEnabled bool

	// ServerLocations are the storage locations the last successful
	// handshake listed (active Tier-3 and Tier-0, ordered by id; issue
	// #407). Empty for a server that predates the field, before any
	// handshake succeeded, or with no server configured -- the Settings
	// window then shows only the free-text path-mapping editor. A failed
	// handshake on reload keeps the previous list.
	ServerLocations []ServerLocation
	// Tier0ContainerRoot is offline.tier0ContainerRoot verbatim, so the
	// window can pre-select the matching Tier-0 location
	// (SetTier0Location).
	Tier0ContainerRoot string

	// The Settings window's Advanced section (issue #408). Each mirrors its
	// config key verbatim -- 0 means "unset, use the default" exactly as it
	// does in config.yaml -- and is written through SetBool/SetInt/
	// SetString/SetStringSlice under the dotted key named on each line.
	PollIntervalSecs        int   // ingest.pollIntervalSecs
	SettleSecs              int   // ingest.settleSecs (0 disables; effective default 10)
	PreflightTimeoutSecs    int   // ingest.preflightTimeoutSecs (-1 disables)
	ResumableUploadMinBytes int64 // ingest.resumableUploadMinBytes (-1 disables)
	// UploadTargetLocationID is ingest.uploadTargetLocationId: the Tier-3
	// location upload mode stores files under (issue #406). 0 = the
	// server's default.
	UploadTargetLocationID int64
	ExiftoolPath           string // ingest.exiftoolPath
	// AutoImportPaths is ingest.autoImportPaths: volume paths, labels or
	// "volume:XXXX-XXXX" serials (Windows) that skip the card-detection
	// prompt. Also appended to by the IngestGate's "Always auto-import"
	// answer.
	AutoImportPaths         []string
	StrictConfigPermissions bool   // strictConfigPermissions
	QueueDBPath             string // offline.queueDbPath (restart required)
	// Tier0ContainerRootSet reports whether offline.tier0ContainerRoot is
	// set -- in NAS mode the setter refuses a queueDbPath without it, and
	// the window says so up front.
	Tier0ContainerRootSet bool
	DrainIntervalSecs     int  // offline.drainIntervalSecs (restart required)
	PruneEnabled          bool // prune.enabled (restart required when switched on)
	PruneMinAgeHours      int  // prune.minAgeHours as configured
	// PruneMinAgeHoursEffective is the grace period prune actually applies
	// (PruneMinAgeHours, or its 24h default when unset) -- what the
	// window's "turn prune on" confirmation states.
	PruneMinAgeHoursEffective int
	PruneIntervalMinutes      int    // prune.intervalMinutes (restart required)
	SelfUpdateRepo            string // selfUpdate.repo (restart required)
	StatusAddr                string // tray.statusAddr (restart required)

	// Integrations is CONFIG state only, ordered to match the compile-time
	// Integrations() registry -- paired with Runner's own
	// Status.Integrations (RUNTIME state: last sync, registered) by the
	// integrations menu to render "enabled but not configured" vs. "ready"
	// vs. a real last-sync summary. An implementation MUST emit one entry
	// per registry entry, so Integration(id) below can never miss.
	Integrations []IntegrationView
}

// IntegrationView is one catalog integration's CONFIG state -- the
// Settings-side counterpart to Runner's IntegrationStatus (RUNTIME state).
// Neither is derivable from the other; the integrations menu joins them by
// ID.
//
// CatalogPathSet is a bool alongside the path itself for the same reason
// ServerAPIKeySet exists on SettingsView: the menu's title only ever needs
// "(configured)" vs. "(not set)", and the path itself is still pre-filled
// into the Wails window's file picker via its own SetIntegrationPath-backed
// form field, not read from here.
type IntegrationView struct {
	ID IntegrationID
	// Title is the friendly display name ("Luminar Neo", "DaVinci Resolve")
	// -- IntegrationStatus's own Title/DisplayName counterpart (see that
	// struct's doc comment), but no DisplayName method here: unlike
	// IntegrationStatus, no Go code renders an IntegrationView directly --
	// it's built by Snapshot() and serialized straight to JSON, untagged
	// (this struct carries no json: tags at all, matching SettingsView), so
	// the Settings form's own JS falls back to iv.Title || iv.ID exactly
	// the way renderIntegrations already does for the live-status
	// side (app.js). Empty for an IntegrationView built directly in a test
	// literal, same fallback-on-empty convention as Title elsewhere in this
	// package.
	Title          string
	Enabled        bool
	DryRun         bool
	CatalogPath    string
	CatalogPathSet bool
	// SyncIntervalMinutes mirrors config.CatalogSyncConfig.SyncIntervalMinutes
	// verbatim: 0 means unset (defaults to 60 elsewhere), negative means
	// "manual only" -- same convention as SettingsView.SelfUpdateCheckIntervalHrs.
	SyncIntervalMinutes int
	// TimeoutSecs bounds one sync pass. 0 means default (30s).
	TimeoutSecs int
	// PathRewrites is the formatted "from:to, from:to" string for the
	// integration's path rewrite rules. Empty when no rules are configured.
	PathRewrites    string
	PathRewritesSet bool
	// Unsupported is true when this integration cannot run on this OS
	// (Apple Photos off macOS): it never registers a syncer, even enabled.
	Unsupported bool
	// ResolveServer is the Resolve project server form's state; nil for
	// every other integration.
	ResolveServer *ResolveServerView `json:",omitempty"`
}

// PathMappingEntry is one workstation-path -> container-path translation
// rule (config.PathMapping's tray-local counterpart). Declared here rather
// than imported from internal/config: this package is deliberately kept
// free of a config dependency (SettingsView is plain scalars/slices
// throughout), and this same type doubles as the request body shape for
// the settings API's path-mappings route, one shape in both directions.
type PathMappingEntry struct {
	WorkstationPath string `json:"workstationPath"`
	ContainerPath   string `json:"containerPath"`
}

// ServerLocation is one storage location from the server's handshake
// (branchdam.StorageLocation's tray-local counterpart, declared here for
// the same no-dependency reason as PathMappingEntry). Untagged like the
// rest of SettingsView: the JSON keys are the Go field names. Tier is the
// server's tier name: TierMasterArchive or TierLocalStaging.
type ServerLocation struct {
	ID       int64
	Name     string
	Tier     string
	RootPath string
	ReadOnly bool
}

// Tier names ServerLocation.Tier carries.
const (
	TierMasterArchive = "TIER3_MASTER_ARCHIVE"
	TierLocalStaging  = "TIER0_LOCAL_STAGING"
)

// Integration looks up v's entry for id by ID, never by slice position --
// a future integration (lrcat #47, applephotos #46) could register in any
// order relative to another. ok is false if the implementation didn't
// emit an entry for id at all (a Settings/Snapshot bug, not a normal
// runtime state).
func (v SettingsView) Integration(id IntegrationID) (IntegrationView, bool) {
	for _, iv := range v.Integrations {
		if iv.ID == id {
			return iv, true
		}
	}
	return IntegrationView{}, false
}

// Settings is the subset of the tray's on-disk configuration a settings
// menu can read, toggle, and (for free-text fields) prompt for and change
// at runtime -- an interface, like Ingester and SelfUpdater, so this
// package's own tests never touch a real config.yaml, dialog backend, or
// filesystem.
type Settings interface {
	Snapshot() SettingsView

	// SetBool/SetInt/SetStringSlice persist one dotted config key (e.g.
	// "tray.startOnLogin", "selfUpdate.checkIntervalHours", "ingest.autoImportPaths")
	// and reconfigure the running tray to reflect it, where that's possible without a
	// restart -- see Runner.Reconfigure.
	SetBool(key string, v bool) error
	SetInt(key string, v int) error
	SetStringSlice(key string, v []string) error

	// SetString is SetBool/SetInt's counterpart for a free-text value --
	// for a caller with no dialog backend (the loopback API's
	// POST /api/settings, and the Wails-bound Settings window). Not every
	// free-text field reaches this: per-integration path rewrites parse
	// into a structured value the generic string path never handles, so
	// they go through SetIntegrationRewrites instead.
	SetString(key, value string) error

	// SetIntegrationPath sets a per-integration catalog path -- a
	// parameterized method rather than one key per integration (lrcat #47,
	// applephotos #46, ...). Same catalogPath/databaseUrl key resolution
	// for every integration, no dialog.
	SetIntegrationPath(id IntegrationID, value string) error

	// SetIntegrationRewrites sets path rewrite rules (from:to pairs) for
	// the given integration. Only meaningful for integrations that have a
	// pathRewrites config field (Resolve).
	SetIntegrationRewrites(id IntegrationID, value string) error

	// SetPathMappings replaces the whole pathMappings list with mappings --
	// the only way to set path mappings; SetString("pathMappings", ...)'s
	// lossy "workstationPath:containerPath, ..." comma/colon string form
	// was retired (issue #236) because it silently corrupted any path
	// containing a comma. An empty (or nil) mappings clears the list.
	SetPathMappings(mappings []PathMappingEntry) error

	// SetArchiveMapping is NAS mode's location picker (issue #407): it
	// writes ingest.archiveRoot = localPath and a pathMappings entry
	// localPath -> the root path of locationID, in one config.Patch.
	// locationID must be a writable Tier-3 location from
	// SettingsView.ServerLocations. The entry replaces any mapping whose
	// workstationPath is the previous archiveRoot (or localPath itself);
	// every other mapping is left alone.
	SetArchiveMapping(localPath string, locationID int64) error

	// SetTier0Location writes offline.tier0ContainerRoot = the root path
	// of locationID, which must be a Tier-0 location from
	// SettingsView.ServerLocations (issue #407). Its readOnly flag is
	// ignored: the server reports every virtual Tier-0 location as
	// read-only, and Tier-0 receives no bytes.
	SetTier0Location(locationID int64) error

	// SetResolveServer builds integrations.resolvedb.databaseUrl from the
	// settings form's fields. It refuses to replace a value only the config
	// file can express, and to reuse a stored password for another host,
	// port or user. No error it returns holds the password.
	SetResolveServer(in ResolveServerInput) error

	// Pair atomically saves server.baseUrl, server.apiKey, and agentId into
	// the config and reconfigures the running agent/tray.
	Pair(server, key, agent string) error

	// Reload re-reads config.yaml from disk and reconfigures the running
	// tray -- the same path a hand-edit followed by "Reload config" takes,
	// and what every SetBool/SetInt/SetString call does internally after
	// persisting.
	Reload() error

	// OpenConfigFile and RevealConfigFolder shell out to the OS's own
	// "open with default app" / "reveal in file manager" commands --
	// issue #31's minimum bar: an operator can always find and hand-edit
	// config.yaml, even for fields this menu doesn't expose a dialog for.
	//
	// Hand-edit only: none beyond the allowlist below (issue #408). Every
	// other config.yaml key is editable from the Settings window, through SetBool/SetInt/SetString/
	// SetStringSlice (validated per key by cmd/branchdam-agent's
	// validate*Change before config.Patch) or a dedicated setter
	// (SetPathMappings, SetArchiveMapping, SetTier0Location,
	// SetIntegrationPath, SetIntegrationRewrites, SetResolveServer, Pair).
	// config.yaml stays the source of truth and stays hand-editable.
	// cmd/branchdam-agent's TestEveryConfigKeyIsSettable walks every yaml
	// key of config.Config and fails on one with no setter, except a short
	// allowlist: integrations.nodeIndexPath (its setting was removed, the key
	// stays as a hand-edited optional fallback).
	//
	// See docs/tray-settings-inventory.md. Remove an entry from both
	// places in the PR that adds its setter.
	OpenConfigFile() error
	RevealConfigFolder() error
}
