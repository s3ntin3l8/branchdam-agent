# Tray settings menu — `SettingsView`-missing field inventory

Issue: #110 (part of #92 E3 — Tray reliability & UX, audit finding F-14).
Source audit: `docs/audit/2026-09-01-comprehensive-audit.md` (2026-09-01 audit, Section 3, F-14).
The audit doc is gitignored (listed by name in `.gitignore`) and is local-only working material; this document and the audit comment block in [`internal/tray/settings.go`](../internal/tray/settings.go) are the canonical record.

This is an **inventory** issue, not a code change. Each field below is a sub-task that graduates to `SettingsView` (and the matching `SetBool` / `SetInt` / `SetString` wiring where needed) as its M5 / E3 sub-issue ships. One small PR per field — this document and the audit comment block in `settings.go` are updated in the same PR that adds the field, so the two never disagree.

**Post-#211 note:** every "Graduated" row below originally pointed at a
tray systray menu item (`internal/tray/settingsmenu.go` /
`integrationsmenu.go`). Issue #211 (Track 3d's slimming half) removed those
menu items -- their config values now graduate into the Wails Settings
window instead (`cmd/branchdam-agent-ui/frontend/dist/app-settings.js`'s
`renderIntegrationBlock`), which reads
the identical `SettingsView` fields and writes through the identical
`SetBool`/`SetInt`/`SetString`/`SetIntegrationPath`/`SetIntegrationRewrites`
methods this doc already tracks. The `SettingsView` field, `SettingsField`
enum, and setter wiring this table cites are UNCHANGED -- only which UI
surface calls them moved, so the line numbers below pointing into
`settingsmenu.go`/`integrationsmenu.go` are stale (that code no longer
exists) but the graduation status itself still holds. `settingsmenu.go`
now owns only `Reload`/`OpenConfigFile`/`RevealConfigFolder` --
hand-edit-config affordances with no settings VALUE and therefore nothing
to graduate.

**v1.9.0 update:** `internal/tray/integrationsmenu.go` and
`internal/tray/hooksmenu.go` are gone entirely, not just slimmed -- the
Wails window's `renderIntegrations` (live status, "Sync now") and `renderIntegrationBlock` (config
fields) now cover everything those two tray files did. `timeoutSecs`, the
one field the window didn't yet have when the note above was written, is
now `renderIntegrationBlock`'s own "Sync timeout" select, writing the same
`integrations.<id>.timeoutSecs` key the tray always did -- so there is no
longer a per-integration value reachable ONLY from the tray. The tray's
remaining surface is `Advanced` (`Reload config` / `Open config.yaml` /
`Reveal config folder`, plus a hidden `Restart now`; renamed from
`Settings` in the tray/window UX rethink since it no longer leads to any
actual setting) -- config-file affordances with no settings VALUE of their
own, same as before. The tray's own browsable status page (`Open status
page`) is gone in the same rethink -- the Wails window is now the only
settings/status surface; `/`, `/status`, and `/status.json` still serve
plain JSON for anyone who wants to `curl` them.

**Post-v1.11.0 note (structured list editors):** `cardRoots` and
`pathMappings` (rows below) went through a second graduation, this time
from a single comma-separated text input to a real structured editor in
the Wails window. `SettingsView.CardRoots []string` is new (there was no
`SettingsView` field for it at all before this -- the comma-separated box's
own placeholder used to read "current value not shown" for exactly that
reason); `app-settings.js`'s `renderFolderListField` renders it as a repeatable
single-folder picker (Wails has no multi-select directory dialog) and
saves through the existing `SetStringSlice` array wire path, unchanged.
`pathMappings` gained a parallel structured representation,
`SettingsView.PathMappingEntries []tray.PathMappingEntry`, alongside the
existing formatted-string `PathMappings` field (kept at the time, not
replaced, so nothing that read the flat string broke) -- because the
comma/colon string format `parsePathMappings` read is lossy for a path
containing a comma, which a structured row editor makes easier to produce
by accident. A new `POST /api/settings/path-mappings` route and
`configSettings.SetPathMappings` (`cmd/branchdam-agent/settings.go`) write
the structured form directly; `SetString("pathMappings", ...)` still
worked for anything that still called it. `ingest.allowedExtensions` also
moved off its comma-separated box to a chip/token editor, still over the
same `SetStringSlice` path as before.

**Post-issue-#236 note:** the lossy comma/colon string form described
above was retired entirely, not just superseded. An audit found nothing
still depended on it -- the Wails window already routed exclusively
through `SetPathMappings` (per the note above), and the tray's own native
"Path mappings…" menu item was gone since #211. `parsePathMappings`,
`formatPathMappings`, the `"pathMappings"` case in
`validateStringChange`/`patchValueForStringKey`
(`cmd/branchdam-agent/settings.go`), and `SettingsView.PathMappings`
(`internal/tray/settings.go`) are all removed. `pathMappings` now has
exactly one write path: `SetPathMappings` /
`POST /api/settings/path-mappings`; `SetString("pathMappings", ...)` is
rejected the same way any other unrecognized string key is.

**Post-#217 note:** `PromptAndSet`/`PromptAndSetIntegrationPath`/
`PromptAndSetIntegrationRewrites` and the `SettingsField` enum -- cited
below as the graduation mechanism for several rows, back when the tray's
own menu items were their only caller -- were removed once issue #211's
menu-slimming left them with no production caller at all. Every
`SettingsView` field and `Config` key those rows describe as "graduated"
is still graduated and still live; only the setter each row cites is
gone. Read every `PromptAndSet`/`FieldXxx` reference below as **historical**
(what wired the field at the time), not as a current API -- the live
mutators are `SetBool`/`SetInt`/`SetString`/`SetStringSlice`/
`SetIntegrationPath`/`SetIntegrationRewrites`, same as the Post-#211 note
above already established for the menu-item line numbers.

## Fields the issue already enumerates

The issue body lists the graduation candidates in its acceptance-criteria checklist. The table below re-states each with (a) whether the field already exists in the `Config` struct today, (b) the M5 / E3 sub-issue that introduces the field if it does not, and (c) where in `SettingsView` / `SettingsField` the field lands once it does.

| Field | In `Config` today? | Sub-issue | Graduator |
|---|---|---|---|
| `ingest.autoEject: bool` (default `false`) | **Yes** (`IngestConfig.AutoEject`, `config.go:472`) | M5 #87 | Graduated: `SettingsView.AutoEject` + `SetBool("ingest.autoEject", ...)` (settings.go:239, settingsmenu.go:74) |
| `ingest.requireDCIM: bool` (default `false`) | **Yes** (`IngestConfig.RequireDCIM`, `config.go:432`) | M5 #81 | Graduated: `SettingsView.RequireDCIM` + `SetBool("ingest.requireDCIM", ...)` (settings.go:236, settingsmenu.go:72); a reload's `Runner.Reconfigure` restarts the detector with the new value, after any in-flight ingest |
| `ingest.allowedExtensions: []string` (default `[]`) | **Yes** (`IngestConfig.AllowedExtensions`, `config.go:448`) | M5 #81 | Graduated: `SettingsView.AllowedExtensions` + `FieldAllowedExtensions` (`settings.go:26`) + `validateStringChange("ingest.allowedExtensions", ...)` (`cmd/branchdam-agent/settings.go:294`). The single-value `PromptAndSet` was reused; no new list-editing dialog was needed because comma-separated input is parsed via `parseExtensionsList`. |
| `ingest.pauseUploadOnMetered: bool` (default `false`) | **Yes** (`IngestConfig.PauseUploadOnMetered`, `config.go:469`) | M5 #84 | Graduated: `SettingsView.PauseUploadOnMetered` + `SetBool("ingest.pauseUploadOnMetered", ...)` (settings.go:237, settingsmenu.go:73) |
| `ingest.autoImportPaths: []string` (default `[]`; volume paths, labels or, on Windows, `volume:XXXX-XXXX` serials) | **Yes** (`IngestConfig.AutoImportPaths`, `config.go:458`) | M5 #79 | Graduated: `SettingsView.AutoImportPaths` + a list editor in the Settings window's Advanced panel (issue #408), saved via `SetStringSlice("ingest.autoImportPaths", ...)`. The IngestGate's "Always auto-import" confirmation still appends to it through the same setter (`cmd/branchdam-agent/tray.go`). |
| `ingest.pathTemplate: string` (sync from `Handshake.NamingTemplate` at startup) | **Yes** (`IngestConfig.PathTemplate`, `config.go:416`) | M5 #86 | Graduated: existing `FieldNamingTemplate` / `SettingsView.NamingTemplate` pair (settings.go:16, 58) edits `cfg.Ingest.PathTemplate` via `PromptAndSet`. The Handshake sync overwrites it at tray startup, on every `reload()`, on every drain handshake and on the headless `ingest` command's handshake (startup and reload: `resolveServerConfig`, cmd/branchdam-agent/settings.go:1078-1079; headless: cmd/branchdam-agent/ingest.go:117-119; drain: `applyServerTemplate`, cmd/branchdam-agent/namingtemplate.go), and the last server value (kept in runtime.json) applies when a startup, reload or headless `ingest` handshake fails — operator edits survive only between Handshakes. |
| `tray.confirmDestructive: bool` (default `true`) | **Yes**, graduated | E3 #S2-14 (landed) | Graduated: `SettingsView.ConfirmDestructive` + `SetBool("tray.confirmDestructive", ...)` (`settingsmenu.go:68,126-131`) |
| Remove `cardRoots` from the "hand-edit only" list | **Yes**, graduated | M5 #78 (landed) | Graduated: `SettingsView.CardRoots` (`settings.go:54`) and a "Card mount folders" field in the Settings window; an edit hot-reloads via `Runner.ReconfigureDetector` (`reconfigure.go`) — no process restart required. |
| `pathMappings` (`config.go:446-456`) | **Yes**, graduated | (not part of the original #110 checklist; graduated separately); #407 | Graduated: `SettingsView.PathMappingEntries`, written by `SetPathMappings` / `POST /api/settings/path-mappings` (see the Post-#236 note above). **Issue #407:** in NAS mode (`ingest.uploadStream: false`), when the last successful handshake listed storage locations (`SettingsView.ServerLocations`, from branchDAM's `storageLocations`), the Storage panel replaces the free-text editor with two controls: **Archive folder on this PC** (`ingest.archiveRoot`) and **Is the server's…**, a dropdown of the Tier-3 locations shown as `name — rootPath` (read-only ones disabled). Saving writes `ingest.archiveRoot` and the mapping `archiveRoot → rootPath` in one `config.Patch` through `SetArchiveMapping(localPath, locationID)` / `POST /api/settings/archive-mapping`; it replaces the entry for the previous `archiveRoot` and keeps every other mapping, and it refuses an id that is not a writable Tier-3 location from that handshake. The dropdown pre-selects the location whose `rootPath` equals the archive mapping's `containerPath`, or shows **Custom**. The free-text editor stays available, collapsed under **Custom mappings**, and is the only mapping editor in NAS mode when `ServerLocations` is empty (an older server, or no successful handshake yet). In upload mode the whole field (picker and free-text editor alike) is hidden (#405). A failed handshake on reload keeps the last list. The original hand-edit rationale (a wrong entry silently misroutes every event under that prefix) is mitigated by validate-before-patch plus `preflight`'s resolved-map print, not removed as a concern. |
| `offline.tier0ContainerRoot` (`config.go:121`) | **Yes**, graduated | #407 | Graduated: `SettingsView.Tier0ContainerRoot` + `SetTier0Location(locationID)` / `POST /api/settings/tier0-location`. In NAS mode (and in upload mode when `offline.queueDbPath` is set by hand, #405), the Storage panel shows **Offline staging location**, a dropdown of the handshake's Tier-0 locations; a value matching none of them is shown as `Custom: <path>`. It is shown before an offline queue is configured too, because the agent refuses `offline.queueDbPath` until this is set. The setter accepts any Tier-0 id from the last handshake, whatever its `readOnly` flag says: the server flags every virtual location read-only, and Tier-0 receives no bytes, so the picker lists them selectable without the "(read-only)" suffix (the Tier-3 pickers still disable read-only locations). It is read per offline ingest and recorded on each queue row, so a reload applies it to the next ingest without touching rows already queued. |
| `ingest.uploadTargetLocationId: int64` (default `0` = the server's first writable Tier-3 location) | **Yes**, graduated | #406 | Graduated: `SettingsView.UploadTargetLocationID` + `SetInt("ingest.uploadTargetLocationId", ...)`, shown in upload mode as the Storage panel's **Target archive** dropdown ("Server default" plus each Tier-3 location of the last handshake as `name — rootPath`, read-only ones disabled; hidden when `ServerLocations` has no Tier-3 entry). Sent as `X-Storage-Location-Id` on the single-request upload and as `storageLocationId` in the tus `Upload-Metadata`; omitted when `0`. A deferred upload records the target on its `queue.db` row (`storage_location_id`, schema v6) and drains with that, not the current setting. `validateIntChange` refuses an id that is not a writable Tier-3 location of the last handshake, unless none is known. A server 4xx (read-only, inactive or unknown location) fails the file; it is never retried against the default. The target does not apply to duplicates: the server resolves them by BLAKE3 alone, at the node it already holds. Live. |
| `ingest.uploadStream: *bool` (absent: `false` when `archiveRoot` is set, otherwise `true`) | **Yes**, graduated | #405 | Graduated: `SettingsView.UploadStream` (the effective value, `IngestConfig.EffectiveUploadStream`) + `SetBool("ingest.uploadStream", ...)`, shown as the Storage panel's **Archive method** radio ("Upload to server (recommended)" / "Copy to a mounted NAS folder"); the archive folder and path mappings render only in NAS mode. Not a restart key: a save made during an ingest swaps the engine through `Runner.Reconfigure` once that ingest finishes (`SettingsView.ApplyPending`), so a card never switches engine mid-copy. The runner's mode flags (archive root, archive prober, upload mode, offline fallback) travel with the engine through `Runner.ReconfigureWithModes` and are applied in the same step under the gate, and `triggerIngest` reads them and runs the archive probe only once it holds the gate, so one ingest always sees one config (#416). A save that reload would refuse is rejected before `config.yaml` is touched: switching to NAS mode with a hand-set `offline.queueDbPath` needs `offline.tier0ContainerRoot` first, so the Storage panel also shows **Offline staging location** in upload mode when the queue path is set by hand (`SettingsView.OfflineQueuePathExplicit`). Read-only from #273 until #405. |

## Fields deliberately hand-edit only: none (issues #408, #410)

Every `config.yaml` key can be edited in the Settings window, except the deprecated `integrations.nodeIndexPath` (config-file-only fallback), allowlisted in the drift guard. `config.yaml` stays the source of truth and stays hand-editable (the Reload / Open config file actions are unchanged), so automation can still configure the agent.

**Resolve project server (#717).** The DaVinci Resolve block of the integration settings has two boxes, saved with `SetBool` (`integrations.resolvedb.detectServer` and `integrations.resolvedb.includeLocal`, showing the effective value while unset), and a host / port / database / user / password / **Use TLS** form that writes `integrations.resolvedb.databaseUrl` through `SetResolveServer` (`POST /api/settings/resolve-server`); **Remove server** clears it with `SetIntegrationPath`. The form's state is `IntegrationView.ResolveServer`: it never carries the password and is left out of the unauthenticated status JSON. See [`resolve-projectdb.md`](resolve-projectdb.md#in-the-settings-window) for the password and TLS rules.

Issue #408 moved the last hand-edit-only keys into the window's **Advanced** panel (`ADVANCED_GROUPS` in `cmd/branchdam-agent-ui/frontend/dist/app-settings.js`). Each key is exposed on `SettingsView` and saved through the existing setters. The validation runs in `cmd/branchdam-agent/settings.go`'s `validate*Change`, before `config.Patch`, so a rejected value never reaches the file:

| Key | Setter | Validation | Takes effect |
|---|---|---|---|
| `ingest.editInboxFolder` | `SetString` | Storage panel, **Edit inbox folder**. Empty (off), or an absolute path that does not overlap `ingest.localEditRoot`, `ingest.archiveRoot` or a camera card (`Config.EditInboxProblem`; on Windows also no removable drive with `DCIM`) | live |
| `ingest.pollIntervalSecs` | `SetInt` | ≥ 0 (0 = default 2 s) | live (detector restarts after any in-flight ingest) |
| `ingest.settleSecs` | `SetInt` | ≥ 0 (0 disables; absent = default 10 s; mount points skip) | live (detector restarts after any in-flight ingest) |
| `ingest.preflightTimeoutSecs` | `SetInt` | ≥ -1 (-1 disables the dedup check, 0 = default) | live |
| `ingest.resumableUploadMinBytes` | `SetInt` | ≥ -1 (-1 disables tus, 0 = default 256 MiB). The loopback API carries an int32, so the window can set values up to 2 GiB − 1; larger values remain hand-edit. | live |
| `ingest.exiftoolPath` | `SetString` | empty, or an executable file `exec.LookPath` resolves (a path, or a command name on PATH, the same resolution ingest uses) | live |
| `ingest.autoImportPaths` | `SetStringSlice` | `${VAR}` placeholder check (`Config.Validate`). Entries are volume paths, labels or, on Windows, `volume:XXXX-XXXX` serials. List editor with add/remove rows; before each save it re-reads the agent's list and keeps entries it has never shown (e.g. added by the card prompt meanwhile), and its saves are chained in order | live |
| `strictConfigPermissions` | `SetBool` | — | next load |
| `offline.queueEnabled` | `SetBool` | — (on by default since #404; the window writes an explicit `true`/`false`) | restart |
| `offline.queueDbPath` | `SetString` | empty = `queue.db` in the agent config directory, next to the default `config.yaml`; refused without `offline.tier0ContainerRoot` in NAS mode (the same rule as `reload()`, shared via `tier0Problem`). The window confirms any change of path (the default `queue.db` included), since rows still queued in the old file are no longer retried or pruned | restart |
| `offline.drainIntervalSecs` | `SetInt` | ≥ 0 | restart |
| `prune.enabled` | `SetBool` | none in the setter; the window asks first (below) | restart when switched on, live when switched off |
| `prune.minAgeHours` | `SetInt` | ≥ 0 (0 = default 24 h) | live |
| `prune.intervalMinutes` | `SetInt` | ≥ 0 | restart |
| `selfUpdate.repo` | `SetString` | empty (default) or `^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$` | restart |
| `tray.statusAddr` | `SetString` | empty (default) or `host:port` with a loopback host (`127.0.0.0/8`, `::1`, `localhost`) and a port from 1 to 65535. A new address must also be bindable now (a short listen probe), since a bind failure at the next start is fatal. Until that restart the window and the MCP server keep reaching the tray on the address it actually bound: the tray writes it to `status.addr` (0600, atomic) beside `session.token` once it has bound, and removes it on clean shutdown; the file is written only when the session token exists; the window, the MCP server and `pair -deeplink` dial that file's address. They fall back to `config.yaml`'s `tray.statusAddr` (then the default) only when no such file exists. A recorded non-loopback address is never dialled: the MCP server returns a "not a loopback host:port" error, `pair -deeplink` does not forward and uses its in-process confirmation, and the window uses `config.DefaultStatusAddr` without consulting `config.yaml` | restart |

"Restart" keys are in `restartRequiredKeys`, so after a save the window shows "takes effect after the agent restarts".

**Prune confirmation.** Ticking "Prune verified local mirrors" always opens a native confirmation (`confirmPruneEnable` → `App.ConfirmAction`), whatever `tray.confirmDestructive` is set to. It states the effective grace period (`SettingsView.PruneMinAgeHoursEffective`, read fresh from the agent after any save still in flight has finished, so the 24 h default when unset) and says that verified local mirrors will be deleted. Cancelling, or any failure, leaves prune off without saving. `SetBool("prune.enabled", …)` has no confirmation of its own, so a script can still set it, the same way `tray.confirmDestructive` is a window/menu gate rather than a setter gate.

### Drift guard and allowlist

`TestEveryConfigKeyIsSettable` (`cmd/branchdam-agent/settings_advanced_test.go`) walks every `yaml:` key of `config.Config` by reflection, nested structs included. A key passes the test if any of these holds:

- one of the `validate*Change` functions accepts it (only `errNotSettableKey` counts as "not accepted"),
- a dedicated setter owns it (`pathMappings` → `SetPathMappings`, `offline.tier0ContainerRoot` → `SetTier0Location`, `integrations.resolvedb.pathRewrites` → `SetIntegrationRewrites`),
- it is on the allowlist. Each allowlisted key has a reason, and a tracked issue owns its setter. The allowlist holds only the deprecated `integrations.nodeIndexPath`, deliberately config-file-only (it has no UI field).

`TestDriftGuardFlagsUnknownKeys` feeds the walker a fake struct with new keys to show that the guard fails on an unsettable key. Remove an allowlist entry here, in the test, and in the comment block in `internal/tray/settings.go` in the PR that adds its setter.

## Graduation workflow

When an M5 / E3 sub-issue lands:

1. Land the M5 / E3 sub-issue's own PR (adding the field to `Config` + implementing the runtime side of the feature).
2. Open a follow-up PR that:
   - Adds the field to `SettingsView`.
   - Wires the matching `SetBool` / `SetInt` / `SetString` (or a new list-editing method for `AllowedExtensions` / `AutoImportPaths`).
   - Updates the audit comment block in `settings.go` (removes graduated fields, keeps the deliberately-hand-edit list intact).
   - Updates the table in this doc (moves the row from "to graduate" to the "deliberately hand-edit only" section, or to a new "graduated" section).
   - Closes the matching sub-task on #110.
3. `make check` must pass for the follow-up PR; `Settings.SetString` for any new free-text field is the same test surface as the existing `server.baseUrl` / `server.apiKey` cases.

## Related context

- The existing `SettingsView.NamingTemplate` field (settings.go:64) maps to `IngestConfig.PathTemplate` (config.go:416) and is wired through `SetString("ingest.pathTemplate", ...)` — the M5 #86 row above is for a *separate* server-controlled field, not a re-implementation of the existing one.
- `Settings.Snapshot`'s `RestartRequired` flag is the existing mechanism for fields that cannot be hot-reloaded — M5 #78's "live `Detector` restart" graduation path is what makes `ingest.cardRoots` a non-restart edit, and `ingest.pollIntervalSecs` and `ingest.requireDCIM` too (a reload's `Runner.Reconfigure` restarts the detector when its running interval or DCIM requirement differs, after any in-flight ingest). `RestartRequiredKeys` names them: `tray.statusAddr`, `offline.queueEnabled`, `offline.queueDbPath` (compared as the resolved path), `offline.drainIntervalSecs`, `prune.enabled` (switching it on; off is live), `prune.intervalMinutes`, `selfUpdate.enabled`, `selfUpdate.checkIntervalHours` and `selfUpdate.repo` — each read once at tray startup. The Settings window's per-field status says "takes effect after the agent restarts" for those.
- Saves are serialised end to end (`configSettings.saveMu` around validate → `config.Patch` → reload; `config.Patch` also serialises its own read-modify-write), so two saves arriving together both land. A save never waits for an ingest: `Runner.ReconfigureWithModes` applies the rebuilt engine and the runner's archive-mode flags together once the card finishes, `SettingsView.ApplyPending` is true until then, and the window says "applies when the current ingest finishes". The replaced engine's exiftool pool is closed on the swap.
- `config.Patch` writes through a symlinked `config.yaml` (the link's target is replaced; the link stays), fsyncs the temp file before the rename and the directory after it.
- `Settings.SetIntegrationPath` (settings.go) is the model for any new per-integration field — a single parameterised method keyed by `IntegrationID`, rather than one method per integration.
