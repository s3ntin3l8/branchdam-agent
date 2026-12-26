# Platform support

The headless subcommands (`preflight`, `ingest`, `queue-drain`, `luminar-sync`, `applephotos-sync`, `prune`, `mcp`) run on
Windows, macOS, and Linux. The tray shell (`tray`) is Windows/macOS only. `mcp` is a stdio MCP
server; its read tools (`queue_summary`, `list_failed`, `lookup_queue_row`, `agent_config`,
`preflight`) work on every platform. It opens `queue.db` read-only and does not run migrations.
Its action tools (`tray_status`, `start_ingest`, `cancel_ingest`, `drain_now`, `retry_failed`,
`set_paused`) call the tray loopback API and only reach a tray on Windows and macOS. On Linux
each returns the text `tray is not supported on this platform` and does not dial. A refused
connection or a missing session token is the text `tray is not running`, not a tool error.
`start_ingest` with a folder accepts only a detected card, or a folder at or below an absolute
`ingest.autoImportPaths` entry; anything else is imported from the settings window.

## Support matrix

| | Windows | macOS (Apple Silicon) | Linux |
|---|---|---|---|
| Headless subcommands | yes | yes | yes |
| Direct HTTP Streaming Ingest (`-upload`) | yes | yes | yes |
| Tray shell | yes | yes | no -- `tray: unsupported on this platform` |
| Release binary | `branchdam-agent.exe` + `branchdam-agent-tray.exe` | `branchdam-agent.app` (arm64 only, no amd64) | `branchdam-agent` |

`internal/tray/run_unsupported.go` returns `ErrUnsupported` at runtime on every `GOOS` other
than windows/darwin -- `tray` still builds and runs on Linux, it just errors immediately. A
Linux workstation has the fully-tested headless `ingest` path instead.

## Card detection, verify and eject per platform

| | Windows | macOS | Linux |
|---|---|---|---|
| Card detection (tray) | every removable drive with media (`GetLogicalDrives` + `GetDriveType == DRIVE_REMOVABLE`, from `C:`), plus any `cardRoots` subdirectories | subdirectories of `cardRoots` (`/Volumes`) | subdirectories of `cardRoots` (`/media/$USER`, `/run/media/$USER`) |
| Verify re-read | `FILE_FLAG_NO_BUFFERING` (kernel-enforced cache bypass) | `F_NOCACHE` (advisory -- see below) | `O_DIRECT` (kernel-enforced cache bypass) |
| Buffered-floor fallback only on | `ERROR_INVALID_PARAMETER`, `ERROR_NOT_SUPPORTED`, `ERROR_INVALID_FUNCTION` from `CreateFile` | `ENOTSUP` from `fcntl` | `EINVAL`, `EOPNOTSUPP` from `open` |
| Eject | `FSCTL_LOCK_VOLUME` (retried 20 x 500 ms) -> `FSCTL_DISMOUNT_VOLUME` -> `IOCTL_STORAGE_MEDIA_REMOVAL` (allow) -> `IOCTL_STORAGE_EJECT_MEDIA` | `diskutil unmountDisk` | `udisksctl unmount` then `power-off` |

**Windows card detection** (`internal/ingest/removable.go`, `removable_windows.go`): Windows gives
each card its own drive letter instead of mounting it under a parent folder, so the detector
polls the logical-drive bitmask and keeps the drives `GetDriveType` reports as `DRIVE_REMOVABLE`
-- SD/CF card readers and USB sticks; fixed disks (including most USB SSDs, so the usual edit
disk), network shares and optical drives never count. A: and B: are skipped, and an empty
card-reader slot (which keeps its letter) is skipped until a card is in it. These drive roots go
through the same detection path as a `/Volumes` subdirectory on macOS: the `IngestGate`
confirmation and `autoImportPaths` allow-list, `requireDCIM`, the archive/local-edit-root
exclusion, "Ingest now", and auto-eject, for which a removable drive root counts as a card
volume root. No `cardRoots` are needed on Windows, so the detector runs with none configured.

**macOS `F_NOCACHE` is advisory, not a guaranteed cache bypass.** It tells the kernel not to cache
what this descriptor reads from now on, but pages already in the unified buffer cache -- usually
the very pages `DualWrite` just wrote -- can still be served from memory, and a file system
(SMB in particular) may ignore the hint. A verify reported `unbuffered` on macOS is therefore at
least the fsync+close+reopen floor and often better, but it does not prove the bytes came back
from the device the way `O_DIRECT` and `FILE_FLAG_NO_BUFFERING` do, and `requireUnbuffered`
cannot close that gap on macOS.

**Windows eject** requires a drive root (`E:`, `E:\`, `E:/`, or `\\.\E:`); any path below a drive
root is refused with `StepOpen`, leaving a folder-mounted volume mounted rather than ejecting its
parent drive. It reports which step failed (`eject.StepError`): a lock that never succeeds means
a file on the card is still open (nothing is dismounted or ejected); a failure after the dismount
means the card is already safe to pull, only the eject itself didn't happen.

## Direct HTTP streaming & server-governed naming

In addition to traditional dual-writing to local filesystem mounts (SMB/NFS shares), the agent supports direct streaming uploads across all platforms:
- **`POST /api/v1/agent/upload`**: Ingest directly into the server's Master Archive over HTTP/HTTPS.
- **Handshake Synchronization (`POST /api/v1/agent/handshake`)**: The server returns the active `namingTemplate`, which the workstation agent synchronizes at startup to ensure 100% path parity between local NVMe edit scratch (`LocalEditRoot`) and remote server archive storage.
- **Cryptographic Verification**: The agent reads the card once into a verified local copy, uploads that copy with its BLAKE3 in `X-Blake3-Hash` (the server refuses mismatching bytes), and checks the BLAKE3 the server reports before granting safe card ejection. Uploads have no total timeout, only connect, response and body-idle deadlines. See [`offline-queue.md`](offline-queue.md#direct-http-streaming-ingest-vs-offline-queue).

**Manual test: upload mode with the server unreachable** (run on each platform, tray build, `ingest.uploadStream: true`, no `offline` section):

1. Stop the branchDAM server (or block its port), insert a card with a few photos and an `.xmp`. The ingest finishes without errors; the window's last-ingest summary shows "N queued — server unreachable, uploads automatically", the card can be ejected, and each file's verified copy is under `localEditRoot`. `queue.db` exists in the agent config directory, next to the default `config.yaml`.
2. Start the server again. Within a drain interval the Queue panel's "Waiting to upload" drops to 0, the files appear on the server, and each local copy has moved to the server's `relativePath`.
3. Start an ingest of a larger card and stop the server partway through. The files uploaded before the stop are submitted, the rest are queued (not failed) with their copies kept, and the tray tooltip ends in "upload paused (server unreachable)" until the server is back and the drain has sent them.

## Soft-delete trash lifecycle

Asset deletions triggered via `EVENT_NODE_DELETED` do not immediately purge files from disk. Instead, branchDAM isolates the asset in the `.trash/` directory under `TIER3_MASTER_ARCHIVE` with a 30-day safety retention window (`trash.retentionDays`), while immediately purging references from active galleries and database indices.

## Why Windows ships two binaries

`-H windowsgui` is link-scoped to the *whole* binary, and the same source also serves
`preflight`/`ingest`/`luminar-sync`, whose stdout an operator needs in a console. So
`make build-windows` (and `.github/workflows/release-binaries.yml`) produce two outputs from
one build: `branchdam-agent.exe` (console-linked, for the CLI subcommands) and
`branchdam-agent-tray.exe` (`-H windowsgui`-linked, for the tray/login-item launch path).
`file dist/branchdam-agent-tray.exe` reports `PE32+ executable (GUI)` versus `(console)` for
the other binary.

## Windows icon embedding (issue #201)

Both `.exe`s, and the NSIS installer, carry a real icon: `dist/icon.ico` is generated fresh on every
build by `go run ./tools/mkicon` (`internal/appicon.ICO()` -- see `resources/icons/README.md` for
the full pipeline, which mirrors the macOS `.icns` build), then embedded into each `.exe`'s own PE
resources via `github.com/josephspurrier/goversioninfo` generating a `resource.syso` immediately
ahead of `go build` (`make build-windows` and `release-binaries.yml`'s `build-windows` job both do
this; `ci-cd.yml`'s Windows sanity build gets it for free by calling `make build-windows`).
`resource.syso` is deleted right after the two `go build` invocations that need it -- it is
regenerated from scratch every time, gitignored, and never committed.

`resource.syso` is a Windows COFF object; leaving one behind between builds is still safe for a
non-Windows build to encounter (verified locally, not assumed): `go build`'s handling of a
same-directory, unsuffixed `.syso` file inspects the object's own header to decide whether it
applies to the current `GOOS`/`GOARCH`, rather than linking it unconditionally -- confirmed via
`go build -x` showing no reference to `resource.syso` at all when cross-compiling
`cmd/branchdam-agent` for `linux/amd64` with a stale Windows `resource.syso` sitting in that
package directory. The explicit `rm -f` after each Windows build is still there for hygiene, not
because leaving it would break anything.

The installer's own icon (`MUI_ICON`/`MUI_UNICON` in `installer/windows/branchdam-agent.nsi`) reads
the same `dist/icon.ico`, generated by an earlier step in the same job before `makensis` runs --
Add/Remove Programs' `DisplayIcon` (already pointed at `branchdam-agent.exe`) needed no separate
change, since it already reads whatever icon that `.exe` itself carries.

## `fyne.io/systray`'s cross-compile matrix

`fyne.io/systray` v1.12.2's Windows backend is pure Go (`CGO_ENABLED=0`); its darwin backend
needs cgo (Objective-C) and fails to even compile with `CGO_ENABLED=0`
(`undefined: setInternalLoop` etc, not a linker error) -- and there is no darwin cgo
cross-toolchain on `ubuntu-latest`. That's why `internal/tray` isolates the systray import
behind a `windows || darwin` build tag (`run_supported.go`, with `run_unsupported.go` as the
stub for every other `GOOS`, including Linux, where CI actually builds/tests/lints this repo),
and why the darwin binary is built natively on `macos-26` (both in the `build-darwin-full` job of
`ci-darwin.yml` and in `release-binaries.yml`) rather than cross-compiled.

## Advanced menu (formerly "Settings")

**Slimmed by issue #211** (Track 3d's second half): every field this section used to describe --
start at login, confirm destructive actions, check for updates and its interval, require
unbuffered verify, require DCIM folder, pause upload on metered connection, auto-eject, server
URL, API key, agent ID, card mount folders, allowed extensions, archive/local edit root, path mappings,
naming template -- moved to the Wails Settings window instead (`cmd/branchdam-agent-ui`, Track 3d
below), which reads `GET /api/settings` and writes through `SetBool`/`SetInt`/`SetString`. The
tray's own submenu (named **"Settings"** through v1.9.0; renamed **"Advanced"** in the tray/window
UX rethink, since it no longer led to any actual setting -- see "Native app UI" below) now has
exactly three items, none of them a settings VALUE: **Reload config**, **Open config.yaml**, and
**Reveal config folder** -- hand-edit-config affordances the window has no equivalent for (there is
no "reveal this file in Finder/Explorer" button in a webview). `PromptAndSet`/`PromptAndSetIntegrationPath`/`PromptAndSetIntegrationRewrites`
(the zenity-dialog-backed methods every removed menu item used to call) were removed from the
`Settings` interface once issue #217 landed, along with `SettingsField` and their
`cmd/branchdam-agent` implementations -- `SetBool`/`SetInt`/`SetString`/`SetIntegrationPath`/
`SetIntegrationRewrites` are the only mutators left. The `dialog` subcommand itself
(`github.com/ncruces/zenity`, re-exec'd) is unaffected -- it still backs `trayConfirm`,
`trayIngestGate`, `trayPickDirectory`, `trayNotifyOS`, and the startup-error notification below,
none of which that PR touched.

**Live-update gap closed alongside the removal.** `tray.confirmDestructive` toggled from the
Wails window (`SetBool` → `configSettings.reload()`) previously persisted to `config.yaml`
correctly but never took effect on the running `Runner` until a tray restart -- only
`settingsmenu.go`'s own (now-removed) checkbox dispatch called `Runner.SetConfirmDestructive`
directly, alongside its `SetBool` save. `reload()` now re-seeds it the same way it already does
for `RequireDCIM`/`PauseUploadOnMetered`/`AutoEject`, closing a gap this PR would otherwise have
made permanent by removing the only path that worked around it.

`ingest.autoImportPaths` remains a headless-only setting (`SetStringSlice`, no menu or window
field) -- see `docs/tray-settings-inventory.md`. The fields listed in
`settings.go`'s own audit comment block (`ingest.pollIntervalSecs`, `prune.*`, `offline.*`,
`selfUpdate.repo`, `tray.statusAddr`, `ingest.exiftoolPath`) remained hand-edit only, unchanged by
this PR. (`pathMappings` and `offline.tier0ContainerRoot` have since graduated to the Settings
window in #407, and issue #408 made the rest editable in the Settings window's Advanced panel, with a
list editor for `ingest.autoImportPaths` -- see `docs/tray-settings-inventory.md`.)

The embedded status page used to also render an "Integrations" section (per-integration
enabled/dry-run config state joined by ID against the last sync summary) and a "DaVinci Resolve
render hook" section (issue #60/#61) -- both HTML-page-only sections, since removed alongside the
whole browsable page. See "Status page" below for what replaced it. Live ingest progress (overall `x/y files`, bytes done/total, percentage, speed from worked bytes, and ETA in the tooltip via `RunProgress`, plus per-file path, bytes done / total, and phase in `ProgressEvent`) is shipped by #85, updated for overall run progress by #427, and extended to the Wails window and multi-card batches by #437: it renders in the tray tooltip and menu status line while a card is being ingested, and the Wails window (`renderIngest` in `app-status.js`; the dashboard `Ingest` tile, `ingestTile`, in `app-overview.js`) renders overall `RunProgress` files, bytes done/total, progress bar, and `card x of y` (when `cardCount > 1`, populated by `internal/tray.WithCardPosition`) above the per-file `ProgressEvent` rows, falling back to per-file progress when `runProgress` is absent or `bytesTotal` is 0. See `internal/ingest/progress.go`'s `RunProgress`/`ProgressEvent`, `internal/tray/tray.go`'s `RunProgress`/`WithCardPosition`, `internal/tray/tooltip.go`'s `FormatIngestProgress`, and `internal/tray/run_supported.go`'s `summarize`.

## Integrations menu (removed in v1.9.0)

**Deleted entirely in v1.9.0** (`internal/tray/integrationsmenu.go`), not merely slimmed further.
The paragraphs below describe issue #211's slimming as it shipped in v1.8.0 -- kept as history for
why the menu looked the way it did, but the code no longer exists. Two things forced the deletion
rather than a further trim: (1) `Sync timeout`, the one field this section calls out below as "the
one per-integration field the window has no control for at all", moved into
`renderIntegrationBlock` as a `Sync timeout` select once v1.9.0 closed that gap, leaving nothing in
this menu the Wails window didn't already cover; (2) a separate, independent registry
(`internal/tray/hooks.go`'s `HookDescriptors()`) built its OWN top-level `DaVinci Resolve` item
(see "DaVinci Resolve hook installer" below, also removed) with the identical title as this menu's
own `DaVinci Resolve` catalog-sync item -- two indistinguishable flat top-level siblings, a
regression that slipped past CI because every menu-building file in `internal/tray` is
`//go:build windows || darwin` and never compiles on the Linux required check. Both the status
line and the "Sync now" action this section used to describe now live only in the Wails window's
`renderIntegrations` (see "Status page" and "Native app UI" below); the friendly
"Luminar Neo"/"DaVinci Resolve" names those surfaces render come from a new
`IntegrationStatus.Title`/`HookStatus.Title` (populated from the same `Integrations()`/
`HookDescriptors()` registries this section references) with a `DisplayName()` fallback to the raw
ID, guarded by `internal/tray/registry_test.go`'s `TestRegistryTitlesAreUnique` (asserted per
registry, not across their union -- see that test's own doc comment for why "DaVinci Resolve"
legitimately appearing in both a separately-headed "Integrations" and "Hooks" section is not
the bug #211/this note describes).

**Slimmed by issue #211**, same reasoning as the Advanced menu above: Enabled, Dry run, the
catalog path/database URL, "Sync every", and Resolve's path rewrites all moved to the Wails
window's own `renderIntegrationBlock` (Track 3d/#210). What remains here, one top-level item per
catalog integration (`internal/tray.Integrations()`'s compile-time registry -- Luminar Neo and the
Resolve database sync today): the read-only status line, **Sync timeout** (30s / 1m / 5m / 10m --
the one per-integration field the window has no control for at all, a genuine gap rather than a
deliberate hand-edit-only one), and **Sync now**. The shared top-level "Node index…" item is gone
entirely, and the Wails window has no field for it either: `integrations.nodeIndexPath` is a
deprecated, config-file-only fallback.

The DaVinci Resolve database entry reads timeline membership and, in live mode, creates
deterministic virtual project nodes and `PROJECT_SIDECAR` lineage edges from indexed media to those
nodes. `file:`, `postgres://`, and `postgresql://` URLs are supported. Dry-run mode logs the
virtual nodes and edges it would create without contacting the server.

**Different mechanism from Settings.** Settings changes apply through `Runner.Reconfigure`
(at once when idle; while a card is being ingested, the save returns immediately and the new
engine is swapped in when that ingest finishes -- `SettingsView.ApplyPending`);
integration changes apply through the separate `Runner.SetIntegrationSyncers` (rebuilt on every
reload, same staleness class of fix as the offline-queue drainer/pruner rebuild). "Sync now" is a
`Runner` action (like "Drain queue now"), not a Settings mutation -- it goes through
`Runner.TriggerSync` directly from `run_supported.go`'s own select loop, one worker goroutine per
registry entry. The Wails window (Track 3e below) also has its own "Sync now" button hitting the
same `Runner.TriggerSync` through `POST /api/actions/sync` -- the two surfaces trigger the
identical action and can't disagree about whether a pass is running, since `TriggerSync`'s own
in-flight tracking is keyed by integration ID, not by which caller asked.

**Shared error-reporting channel, split lastErr.** Settings and Integrations share one worker
goroutine/channel (`menuActionCh`/`menuDoneCh` in `run_supported.go`) since both do blocking I/O and
neither can run inline without freezing the whole menu (including Quit) -- but each menu (and each
integration's own submenu) owns its **own** `lastErr`, routed via a `report` callback carried on the
action itself (`menuAction`/`menuActionResult`), so a Settings action's error can never appear in an
Integrations submenu's title or vice versa. A consequence worth knowing: the channel itself is
shared and size-1, so a Settings click and an Integrations click landing in the same instant means
one is dropped -- the same "drop rather than queue" semantics every other menu action in this file
already has.

**Unverified on real hardware**, same caveat as the Advanced menu above: native Windows and macOS
CI jobs compile and test this code, while `make build-darwin` explicitly excludes both
`internal/tray` and `cmd/branchdam-agent` (`Makefile:47`). Whether the slimmed menus actually
render and click correctly, and whether "Open branchDAM" (below) actually launches and focuses the
window, remain real-hardware checks -- see the hardware checklist's new items.

## Status page (issue #61, HTML removed in the tray/window UX rethink)

**The browsable HTML page is gone.** Through v1.9.0 this was a plain `<meta http-equiv="refresh">`
HTML page (`internal/tray/assets/index.html`, rendered by a `html/template`) reachable via the
tray's "Open status page" item, showing the same "Integrations"/"DaVinci Resolve render hook"/queue/
watch-directory sections the Wails window renders. It had no consumer of its own -- the window uses
the authenticated `/api/*` surface below, not this page -- and duplicated the window's rendering in
a second templating language for anyone who happened to open it in a browser. The operator's own
report ("we still have the status webpage, why?") is what prompted removing it: the Wails window is
now the single settings/status surface, full stop.

**`/`, `/status`, and `/status.json` now all serve the same JSON `statusPageView`**
(`internal/tray/statusserver.go`'s `handleStatusJSON`, registered via Go's exact-root `/{$}`
pattern for `/`) -- there is no HTML rendering path left in `internal/tray` at all. This is
unauthenticated and loopback-only, same as before, for anyone who wants to `curl` it; the tray's
"Open status page" menu item is gone along with the page it opened.

**Host-header check (DNS rebinding).** When the server is CONFIGURED for loopback (the default),
every request -- the plain JSON routes and `/api/*` alike -- must carry a `Host` of `localhost`, a
loopback IP literal, or an empty host (a client given a bare `:port` statusAddr), on the listener's
own port; anything else gets `403`. Without it, a page on `http://attacker.example:38080` whose DNS
record is rebound to `127.0.0.1` is same-origin with itself in the browser and could read
`/status.json` (watch directories, local paths, queue state) off the loopback listener; the rebound
request still names the attacker's host, which is what the check rejects. An operator-widened bind
(`tray.statusAddr` set to a non-loopback host) skips the check, since the server cannot know every
name the machine is reachable by; `/api/*` is not registered there at all. The check follows the
CONFIGURED address -- the operator's intent -- and not the address the listener actually holds, so
a configured `localhost:38080` that the host's resolver mapped to a routable address still enforces
it: a LAN browser still gets `403`, exactly as it would from a loopback bind. Loopback is decided
case-insensitively (`LocalHost:38080` binds loopback and keeps the check).

**Wire shape.** `/status.json` gains `uploadPausedMetered` (boolean, always present): true when
`ingest.pauseUploadOnMetered` is on and the last metered probe said metered or failed. It is
additive and display-only (the tooltip reads it); the drain gate never does. `/api/status` and
`/status.json` also carry `serverStorage` (object, always present: `known`, `freeBytes`,
`totalBytes`, `lowSpace`, `full`), the server's ingest-disk free space from the last handshake. It is
additive and display-only too: the gates that act on a full server disk read the handshake and the
server's `507 STORAGE_FULL` answers directly. The handshake's `trashOnDeviceDeletion` flag is
decoded for contract fidelity only; the agent does not act on it. `/api/status` and
`/status.json` carry `updateRequired` (string, omitted when empty): "Update required: server needs
vX" while this build is older than the `minClientVersion` of the last handshake (a `dev` build
never is). The tray's status line and tooltip and the window's Server card show it, it is logged
once per run, and nothing is held back. The handshake's `capabilities` gate four requests: without
`tusUpload` files go as single-request uploads, without `catalogSnapshot` no snapshot is sent,
without `checkContent` the content check is not asked, and without `imports` no import progress is
reported. An empty list (an older server) gates nothing, and the agent asks as before. `/api/status` and `/status.json`
also carry `deletedCopies` (array, omitted when empty; each `rowId`, `nodeUuid`, `fileName`, `localPath`):
local edit copies deleted on this workstation that the server has not been told about, waiting on
the "Also trash on server?" answer or a retry, and `deletedCopiesReview` (true while the server
accepts "Hide and review" for them; omitted otherwise). `/api/status` and `/status.json` also carry
`telemetry` (object, omitted before the first attempt: `lastAttemptAt`, `outcome`
`sent`|`skipped`|`failed`, `reason`, `err`), the outcome of the most recent `TriggerTelemetry`
attempt; it is additive and display-only.

**A separate, authenticated `/api/*` surface exists alongside the plain JSON routes above**
(`internal/tray/statusapi.go`), built for the native app UI (Track 3 of the distribution/UX plan):
`GET /api/status`, `GET`/`POST /api/settings`, `POST /api/settings/integration-path`,
`POST /api/settings/integration-rewrites`, `POST /api/settings/path-mappings`,
`POST /api/settings/archive-mapping`, `POST /api/settings/tier0-location`, and
`POST /api/actions/{ingest,drain,prune,sync,hook-install,hook-reveal,pause,test-connection,check-update,apply-update}`,
plus the window-action routes `POST /api/actions/{ingest-start,cancel-ingest,queue-retry,rollback-update,deleted-copies-answer}`
and `GET /api/queue/failed` (see the window actions note below).
`POST /api/settings`'s value
selects the setter by JSON type -- boolean, number, string, or array of strings -- so a free-text
field (server URL, agent ID, the two ingest roots, ...) is reachable non-interactively via
`Settings.SetString`. Per-integration catalog paths, Resolve's path rewrites, and `pathMappings`
need their dedicated routes above instead: a raw dotted key alone can't disambiguate
`catalogPath` from `databaseUrl`, and both rewrites and path mappings parse into a structured
value the generic string path never handles -- `pathMappings` had a comma/colon string form once,
but it was retired (issue #236) for being lossy on any path containing a comma; the dedicated
route is now the only way to set it. Every request must present `Authorization: Bearer <token>`,
where `<token>` is a fresh value `internal/sessiontoken.Generate` writes 0600 beside `agent.log` on
each tray start (never persisted across restarts, never passed as an argument). The routes are
registered at all only when the listener actually holds a loopback address, so two different
situations get a 404 on every `/api/*` route -- not a 403 that would still confirm they exist: an
operator-widened `tray.statusAddr` (a deliberate choice, to make the read-only page reachable by
whatever name the machine has on the network), and a configured `localhost:38080` that the host's
resolver mapped to a routable address (the same "localhost means loopback" assumption, but decided
from the address the listener holds rather than from the name). Every request is also checked
against `Origin`/`Sec-Fetch-Site` to reject the classic loopback-CSRF shape (a page loaded from
elsewhere issuing a same-machine POST via a browser's fetch). See Known gaps for what this surface
does not yet do. `internal/sessiontoken` is
a package of its own, separate from `internal/tray`, specifically so `cmd/branchdam-agent-ui`
(below) can read the token without pulling in `fyne.io/systray` -- a process with no tray menu has
no business depending on it.

**The catalog-sync and Resolve-hook actions live only in the Wails window** (`renderIntegrations`'
"Sync now" or its background timer, `renderHooks`' "Install"/"Reveal") -- the tray's own
"Integrations menu"/"DaVinci Resolve hook installer" menus that used to offer the same actions are
gone (see those sections above), and so is the HTML page that used to render their read-only
mirror. `branchdam-agent resolve-hook -install` remains available headlessly, for a workstation
that never runs the tray or the window at all. The `(dry run — nothing was emitted)` marker
`renderIntegrations` shows is driven by `SyncSummary.DryRun` -- the flag as it was **at the time
that pass ran** -- not by the config's current dry-run checkbox, for the same "actively misleading"
reason issue #61 originally called out: those two can disagree (a pass runs under dry-run, the
operator unticks it immediately after), and rendering off the config value instead would make the
marker disappear from a stale `Emitted` count that never actually reached the server.

## Native app UI (`cmd/branchdam-agent-ui`, Track 3c)

A second GUI binary, a status-and-settings window built on Wails v2, sitting alongside the tray
rather than inside it: on macOS both `fyne.io/systray` and Wails need to own the platform's
`NSApplication` main run loop, and only one process can hold that loop, so the window talks to the
tray over the loopback `/api/*` surface above instead of sharing a process with it. **This window is
now the sole settings/status surface** -- the tray's own browsable status page is gone (see "Status
page" above) and its per-integration/per-hook submenus are gone too (see the sections above); the
tray itself is reduced to detection, ingest/drain/prune triggers, and the "Advanced" (config-file)
and "Open branchDAM" items.

**A left-hand nav pane, five categories (`index.html`).** The window opens on a fixed sidebar --
Server, Storage & ingest, Integrations, Behavior, Self-update -- with exactly one category's panel
visible at a time; clicking a nav item toggles which panel shows via a CSS class (`.panel.active`),
never a re-render. This replaced an earlier single-long-scroll layout (five settings cards, then
seven live-status cards, stacked top to bottom) that the operator found still hard to navigate even
after grouping: "I was thinking we have a navpane for categories... not everything in one long
list." Each category pairs its settings subsection with its own corresponding live-status
subsection(s) -- the operator's own framing, "setting and status should go together for their
corresponding sections... e.g. server, integrations" -- rather than keeping Settings and Status as
two separate top-level groups:

| Category | Settings | Live status |
|---|---|---|
| Server | Server & identity | Connection status |
| Storage & ingest | Storage & naming | Ingest, Offline queue, Watch directories |
| Integrations | App integrations | Sync status, Render hooks |
| Behavior | Behavior | *(none)* |
| Self-update | Update settings | Update status |

> **Superseded:** the offline queue settings are now editable in the Settings window's Advanced
> panel (issue #408); see [`tray-settings-inventory.md`](tray-settings-inventory.md).

Two groupings worth explaining: the offline queue has no form field anywhere (config-file only),
and its backlog counts are ingest-pipeline state, not server reachability, so it joins Storage &
ingest rather than Server. Hooks folds into the Integrations panel but keeps its own `<h2>Render hooks</h2>`
heading rather than merging into one list -- `internal/tray/registry_test.go`'s own doc comment
explains that `Integrations()` and `HookDescriptors()` legitimately both title an entry "DaVinci
Resolve," safe only because each renders under its own separately-headed section; merging them here
would reconstruct the exact unheaded-siblings bug (#187) that motivated that registry test in the
first place.

The window always opens on the Server panel, with no persistence of the last-viewed category across
reopens -- simpler, and it keeps steering a first-run operator back to setup rather than wherever
they last clicked (an explicit operator decision, not a default nobody considered). Settings-before-
status ordering *within* a panel is still enforced, just per-panel now instead of globally:
`TestCategoryPanelsGroupSettingsWithTheirStatus` (`cmd/branchdam-agent-ui/app_window_test.go`) is the
nav-era successor to the original two-zone ordering test, whose whole premise (one global
settings-then-status split) stopped applying once settings and status paired up by category.
`TestNavItemsAndPanelsCorrespond` and `TestExactlyOneDefaultPanel` guard the nav/panel wiring and the
default-panel decision, respectively; `TestInactivePanelsAreHiddenByCSS` guards the one CSS rule
(`.panel { display: none }` / `.panel.active { display: ... }`) the whole scheme depends on --
without it every panel renders simultaneously and clicking a nav item does nothing visible.

**The poll/settings split is a hard invariant, not just a layout choice.** The window polls
`GET /api/status` every 5 seconds and rebuilds each live-status container's DOM from scratch
(`render(view)` in `app.js`); the five settings containers are only ever (re)built by
`loadSettings()`, and `render(view)` never touches them. `loadSettings()` runs at startup and again
when `status.configRevision` (bumped on every config apply) differs from the revision the form was
loaded at -- e.g. after a `branchdam://` pairing handled by the tray -- via `noteConfigRevision`
in `poll()`, which skips while a settings action or save is in flight, within 15 seconds of the
operator's last interaction with a settings field, while a field has focus or holds an unsaved
value, or while a list editor's last save was refused, so it can never overwrite an edit in
progress. The window's own saves advance the loaded revision without a re-render. This logic lives
in `app-settings-refresh.js`. Every settings container's `id` ends
`-config` for exactly this reason -- `TestStatusPollNeverRebuildsSettingsContainers`
(`cmd/branchdam-agent-ui/app_status_test.go`) mechanically asserts `render(view)`'s own function body
never mentions a `-config` id or calls `renderSettingsForm`. Breaking this would silently wipe out
whatever an operator is mid-typing on the next poll tick, with no error and no crash -- the reason
this is pinned by a test rather than left to code review alone.

`renderSettingsForm` (Track 3d) reads `GET /api/settings` at load (and again on a guarded config-revision
change, see above) and writes through
`App.SetSetting`/`SetIntegrationPath`/`SetIntegrationRewrites` -- see those methods' own doc
comments in `app.go`. No field re-fetches on save either -- a text field keeps what was typed on a
rejected save so it can be corrected and resubmitted, while a checkbox or `<select>` (no "keep
editing" state) reverts to its pre-change value instead of staying visibly flipped until the window
reloads. Two native folder/file pickers (`App.PickDirectory`/`PickFile`, wrapping Wails'
`runtime.OpenDirectoryDialog`/`OpenFileDialog`) back the archive root and local edit root
fields -- these are only reachable from Go code running inside this process's own
window context, which is why they are bound methods rather than an HTML `<input type="file">`. Each
integration's own config fields (`renderIntegrationBlock`: enabled, dry run, catalog path/database
URL, path rewrites for Resolve, sync interval, sync timeout) render inside the "Integration
settings" section. **Both Packaging (Track 3f) and the tray-slimming half (issue #211) have since
landed** -- see "Packaging (Track 3f)" below for the former; the latter removed every tray menu
item this window duplicates and wired "Open branchDAM" (see the Advanced menu / Integrations menu
sections above, and `run_supported.go`'s `launchUIBinary`). Issue #211's own original
hardware-verification gate (items 13/14 below passing on real Windows/macOS hardware before
slimming) was explicitly waived by the user for that pass -- see that issue for the full reasoning;
this is a personal test environment, not a production rollout.

### Integrations/hooks actions (Track 3e)

The "App integrations" section's `renderIntegrationBlock` (Track 3d, above) covers
*configuring* an integration; it has no way to run one. This adds the missing action surface, in
the read-only live-status "Sync status"/"Render hooks" sections rather than the settings form -- these
are Runner actions with a live result to show (a `SyncSummary`/`HookState`), not a config value to
persist, matching how `internal/tray/integrationsmenu.go`'s own "Sync now" is a menu action wired
straight into `run_supported.go`'s select loop rather than a `Settings` mutation.

- **`renderIntegrations`** (`app-status.js`) and **`renderHooks`** (`app-overview.js`) were rebuilt from innerHTML table strings into
  real DOM (`actionButtonRow`), matching the settings form's own `renderTextField`/
  `renderCheckboxField` precedent -- a button needs a real `addEventListener`, and Wails' default
  CSP blocks inline `onclick` handlers. Both still re-render on every 5s status poll, same as
  before.
- **"Sync now"** (one button per `Integrations()` registry entry, disabled when `!Registered`) calls
  the new `App.TriggerSync(id)`, which POSTs `/api/actions/sync` (already wired server-side since
  PR #209/#210's ActionRunner) -- mirrors the tray's own "Sync now" item exactly, including the
  "skipped -- already running" case (`Ran: false`) surfaced instead of misreported as an empty
  success.
- **"Install"** (one button per `HookDescriptors()` entry) calls the new
  `App.TriggerHookInstall(id)`, POSTing the already-wired `/api/actions/hook-install`.
- **"Reveal"** calls the new `App.RevealHook(id)`, POSTing a brand-new route,
  `POST /api/actions/hook-reveal` (`internal/tray/statusapi.go`), backed by the already-existing
  `Runner.RevealHook` -- the one Runner action with an HTTP-reachable counterpart that had never
  been wired to a route at all before this PR. `ActionRunner` gained `RevealHook(id HookID) error`
  accordingly (`*Runner` already satisfied it with zero changes). Unlike Sync/Install, a successful
  Reveal never mutates any state worth re-polling for (`Runner.RevealHook`'s own doc comment), so
  its click handler never calls `poll()` at all.
- **Sync/Install only call `poll()` on a clean success (`Ran: true`, no `Err`)**, to refresh their
  row immediately rather than waiting up to `POLL_INTERVAL_MS`. A skipped pass (`Ran: false`) or a
  failed one deliberately do NOT poll: `renderIntegrations`/`renderHooks` fully rebuild their
  container from the fresh status on every poll, and a skipped pass never updates `LastSync` at
  all -- polling right after would silently erase the "Skipped -- already running" message with a
  rebuilt row showing the stale, unchanged prior summary. The message is left standing until the
  next natural 5s poll tick instead.
- **Every action button disables itself and shows a busy label ("Syncing…"/"Installing…"/
  "Opening…") while its request is in flight**, because `handleActionSync`/
  `handleActionHookInstall` both run synchronously to completion server-side (their own doc
  comments) -- a real sync or hook install pass can take real time, and a double-click during that
  window must not race a second call. This busy state is tracked in a module-level
  `inFlightActions` set keyed by `"sync:<id>"`/`"hookInstall:<id>"`, not just the clicked button's
  own DOM node: `renderIntegrations`/`renderHooks` fully rebuild their container on every 5s poll,
  so a sync slower than 5s would otherwise show a fresh, clickable button on the next tick while the
  original request was still running server-side (correctness wasn't at risk either way -- the
  server itself serializes and reports "Skipped -- already running" for a concurrent second call --
  but the busy indicator vanishing was misleading; a Hermes review suggestion on this PR).

### Packaging (Track 3f)

`cmd/branchdam-agent-ui`'s binary ships as a third installed file on Windows and a second file
inside the macOS bundle, built and packaged alongside the tray in the same release-binaries.yml jobs
rather than a separate pipeline:

- **Windows** (`build-windows` job): built with the same `CGO_ENABLED=0` cross-compile posture as
  the tray/console binaries (confirmed empirically, see "Cross-compile posture" below), `-tags
  production` (see that section -- required, not optional; its absence shipped a broken v1.8.0), `-H
  windowsgui` (no console window), and its own icon resource -- `goversioninfo` needs a fresh
  `resource.syso` generated into `cmd/branchdam-agent-ui/`'s own package directory, since Go only
  auto-links one present in the *same* directory as what's being built; the tray's `resource.syso`
  from the same job doesn't carry over. Added to `branchdam-agent-<version>-windows-amd64.zip` (the
  self-update payload -- the outer archive name carries the release version since v1.9.0, but the
  exe members inside it stay unversioned, see "Release asset filenames" below) alongside the other
  two exes, and to `installer/windows/branchdam-agent.nsi` as a third
  `File`/`CheckExeNotRunning` pair, with its own Start Menu shortcut ("Open branchDAM.lnk") and the
  matching uninstall-section deletes (including the `.previous`/`.previous.version` self-update
  sidecar files, following the existing two-binary precedent).
- **macOS** (`build-darwin` job): built *natively* on the `macos-26` runner (real Cocoa/WebKit cgo,
  no cross-compile trick needed the way Windows' `CGO_ENABLED=0` leg is), then placed inside
  `Contents/MacOS/` alongside the tray via `tools/mkbundle`'s new `-ui-binary` flag
  (`internal/appbundle.Write`'s new `uiBinPath` parameter, `appbundle.UIBinaryName` for the name).
  `CFBundleExecutable` stays the tray -- the UI binary is a second file in the bundle, launched by
  full path from the tray's own "Open branchDAM" menu item (issue #211, `run_supported.go`'s
  `launchUIBinary`), never by Finder double-click, so there's no second declared entry point. Neither the "Ad-hoc sign bundle" step nor the "Package"
  (tar) / "Build DMG" steps needed changes: `codesign --force --sign -` re-signs/re-hashes the whole
  `Contents/` tree (including the new file) since it runs *after* `mkbundle` assembles the bundle,
  and `tar`/`cp -R` both already operate on the whole `.app` directory rather than naming individual
  files inside it.
- **Self-update parity** (`internal/selfupdate/install.go`): `windowsSiblings` generalized from a
  hardcoded two-way switch to a loop over `winKnownExes` (all three binaries), so an `Apply` call
  starting from any one of the three carries the other two along as `Siblings`. `DetectLayout` grew
  a parallel macOS case (`macOSUISibling`) that adds the UI binary as a `Sibling` whenever `Primary`
  resolves inside a `.app` bundle and the UI binary is actually present next to it (an install
  predating this PR silently gets no UI-binary sibling, not an error). Verified against
  `go-selfupdate`'s own extraction logic (`unzip`/`unarchiveTar` in
  `github.com/creativeprojects/go-selfupdate`): both match archive entries by *basename only*,
  regardless of nesting depth, so a flat `branchdam-agent-ui.exe` in the zip and a nested
  `branchdam-agent.app/Contents/MacOS/branchdam-agent-ui` in the tarball both resolve correctly
  with zero changes to `Apply`'s shared archive-extraction path.
- `internal/selfupdate/release_workflow_contract_test.go`'s pinned `zip -j ...` string and
  `installer/windows/branchdam-agent.nsi`'s own `TestWindowsInstallerDesktopLaunchContract` (the
  latter untouched -- it only pins the tray's own shortcut/launch strings) both reflect the above.
- **Own version stamp**: `cmd/branchdam-agent-ui` gained a `version` var (mirroring
  `cmd/branchdam-agent`'s own, stamped the same way via `-ldflags "-X main.version=..."`), shown in
  the window's title bar and via a bound `App.Version` method -- `app.js`'s header shows it next to
  the agent's own reported version only when the two actually differ (a self-update that succeeded
  for one binary but not the other), keeping the normal-case header uncluttered.
  - This stamp reaches the title bar and `App.Version()` only. It does **not** reach the Windows
    VERSIONINFO resource: all three `.exe`s are built with `goversioninfo -skip-versioninfo`
    (icon-only), so `VS_FIXEDFILEINFO` is present but zeroed -- confirmed with
    `pefile.PE(...).VS_FIXEDFILEINFO` on a built `branchdam-agent-ui.exe`. Explorer's
    Properties -> Details and Add/Remove Programs' version column show nothing for any of the
    three binaries, pre-existing behavior this PR doesn't change. Wiring a real
    `versioninfo.json` (`FileVersion`/`ProductVersion` from `$(VERSION)`) is separate follow-up
    work, not bundled here.

**Unverified on real hardware**, same caveat as the rest of this section: whether the packaged
installer/bundle actually places the UI binary correctly relative to the tray at runtime, whether
Explorer/Finder show the right icon and shortcut, and -- the one genuinely open question this repo
cannot resolve without a macOS host -- whether launching the loose UI binary by full path (not via
the bundle's own `Info.plist`/LaunchServices) is subject to the same Gatekeeper quarantine check a
double-clicked `.app` bundle gets, or whether a raw `exec()` from an already-running, already-approved
tray process bypasses that assessment. The UI binary carries its own ad-hoc `LC_CODE_SIGNATURE` from
Go's darwin/arm64 linker regardless (the same baseline the tray's inner binary always had, even
before bundle-level signing existed), so the worst case is an extra Gatekeeper prompt on first
launch, not an unsigned/unverifiable binary.

**No `wails` CLI, no npm, no bundler.** `wails build`/`wails dev` generate Go-side bindings by
compiling and *running* a host binary, which fails cross-compiling from Linux to Windows. Wails
v2's `Bind` option dispatches to Go methods via runtime reflection instead, and the JS glue
(`window.go.main.App.*`) is injected by `wails.Run` itself at window-load time -- neither needs the
CLI. `frontend/dist/` is hand-written vanilla HTML/CSS/JS, embedded via a plain `//go:embed
all:frontend/dist`, with zero npm dependencies and no build step: this window's job (parse a JSON
blob, render a handful of tables) doesn't need a framework, and skipping one keeps Node out of CI
entirely for this feature. `App.StatusJSON` deliberately returns the agent's raw JSON response as a
string rather than decoding it into a Go struct first -- the frontend can start rendering a new
field the agent adds without a matching Go-side change.

**Cross-compile posture, verified empirically before committing to it:** `CGO_ENABLED=0 GOOS=windows
GOARCH=amd64 go build ./cmd/branchdam-agent-ui` succeeds from Linux (Wails' Windows backend is
WebView2-based, no cgo) -- confirmed locally, matching `fyne.io/systray`'s own precedent for the
tray binary. The darwin backend is cgo/Cocoa/WebKit, same as `fyne.io/systray`'s -- `make
build-darwin`'s `go list ./...`-based exclusion of `internal/tray`/`cmd/branchdam-agent` needed no
change for this new package: it lists under the *host's* GOOS (Linux, no `GOOS` override on that
specific step), where `cmd/branchdam-agent-ui`'s `//go:build windows || darwin`-tagged files already
resolve to zero matching files and the package is invisible to `go list ./...` before `GOOS=darwin`
is ever applied to the subsequent build. `-tags production` is CGO-neutral -- it doesn't change any
of the above, including the `CGO_ENABLED=0` cross-compile posture on the Windows leg.

**`-tags production` is required on every build of this package, and CI catches a missing tag on
only one of the two platforms.** Without it, wails v2.16.0's own `//go:build !dev && !production &&
!bindings` guard substitutes a stub `CreateApp` (`internal/app/app_default_windows.go` /
`app_default_unix.go`): on Windows that pops a "Wails applications will not build without the
correct build tags" MessageBox at runtime; on **macOS it fails silently** -- the stub returns an
error that surfaces only as `main.go`'s own `println` to a stdout nobody reads, so the window simply
never appears. This is how v1.8.0 shipped broken on both platforms with a green CI run: the existing
CI matrix compiles the **untagged** variant and validates nothing about the tag. `test
(windows/amd64, native)`'s `go test ./...` on `windows-latest` and `build (darwin/arm64, full, incl.
tray)`'s `go test ./...`/`go build ./...` on `macos-26` both exercise the package, just not under
`-tags production` -- a missing tag compiles and tests clean on both. The actual guards are:
`make check` -> `build-windows` (Makefile), which cross-compiles the UI binary with the tag, giving
Windows free coverage from any host; and `build-darwin-full`'s own `go build -tags production
./cmd/branchdam-agent-ui` step, added specifically because darwin has no CI signal otherwise --
there's no way to see the runtime failure from a `go build`/`go test` pass, only from actually
launching the binary (see the "Wails smoke test" step in the v1.9.0 fix's own verification
procedure).

**Token handling is per-request, not cached.** `App.StatusJSON` re-reads both the status server's address
(the tray's `status.addr` file first, `config.yaml` only when none exists) and the session token on every call rather than once at startup -- the tray
this window talks to may not be running yet, may start after the window opens, or may have restarted
(rotating its token) since the last call, and there is no notification path for any of that. A 401 is
surfaced to the operator as "the agent likely restarted, try again" rather than a bare HTTP error; a
transport-level failure (connection refused) is surfaced as "branchDAM doesn't seem to be running."

**Unverified on real hardware**, same caveat as everything else in this file that can only be
checked from CI: the window actually rendering and being usable, and WebView2 runtime presence on a
real Windows machine -- the installer (see "Packaging (Track 3f)" below for what it now ships)
still does **not** bootstrap the WebView2 runtime installer, so a Windows 10 machine that has never
had it installed via any other app is a real, untested failure mode, not just an unverified one.
Also unverified: whether `SingleInstanceLock`'s second-launch window-focus behavior actually works
as documented.

### `branchdam://` deep links (Windows)

The NSIS installer registers `branchdam://` per-user (`HKCU\Software\Classes\branchdam`,
command `branchdam-agent-tray.exe pair -deeplink "%1"`; removed on uninstall, with a shell
association-changed notification on both install and uninstall), so the server's "Pair with
local agent" button opens the agent. A self-update only replaces the executables, so the tray also (re)writes the same
registration at startup (`internal/protocolhandler`, idempotent, prefers the GUI
`branchdam-agent-tray.exe` sibling), which repairs an install that predates the installer
change. The command names `-deeplink` explicitly rather than
passing a bare URL, so a build that predates this (which rewrote a bare URL to an unconfirmed
`pair`, and could be restored by a self-update rollback that leaves the key behind) fails on
the unknown flag and writes nothing. `-deeplink` accepts exactly one URL and no other flag, so a
quote inside the URL cannot append `-config`. (A `pair <url>` typed in a terminal stays
prompt-free.) Like macOS, it is never paired silently:

1. A running tray gets the URL via `POST /api/actions/pair` (`source: "deeplink"`) and owns
   the confirmation dialog and config reload.
2. With no tray running, or when the tray's `/api/*` surface is unreachable -- an operator-widened
   `tray.statusAddr`, or a configured `localhost:38080` that the host's resolver mapped to a routable
   address (the same "localhost means loopback" assumption, but decided from the address the listener
   holds rather than from the name) -- the pairing URL is never sent to the tray. The process then
   shows the confirmation itself, then pairs and reports through dialogs (the GUI binary has no
   console). With no working dialog it refuses. Note that in either case a running tray keeps its
   old in-memory credentials until it is restarted or reloads its config, because the fallback writes
   `config.yaml` directly.

## DaVinci Resolve hook menu (issue #68, removed in v1.9.0)

**Deleted entirely in v1.9.0** (`internal/tray/hooksmenu.go`), for the same reason as the
Integrations menu above: the Wails window's `renderHooks` already covered "Install"/"Reveal", and
this menu's own top-level item -- titled "DaVinci Resolve", same as the Integrations menu's own
Resolve entry two paragraphs below -- was one half of the #187 duplicate-title regression that
motivated removing both menus rather than continuing to slim them independently. The paragraphs
below describe the menu as it shipped through v1.8.0; kept as history.

A separate top-level menu, sibling to the Integrations menu's own top-level items rather than
nested under it: `internal/tray.HookDescriptors()`'s compile-time registry (DaVinci Resolve's
render hook today) is what `newHooksMenu` builds items from, mirroring `Integrations()`'s own "menu
built once, no rebuild path" constraint.

- **"Install / update render hook"** -- a `Runner` action (`Runner.TriggerHookInstall`), wired
  directly into `run_supported.go`'s own select loop with its own worker goroutine + done channel,
  exactly like "Sync now": `TriggerHookInstall` does a real (small, atomic) file write, which would
  freeze the whole menu including Quit if run inline. Bounded by `hookInstallClickTimeout` (2
  minutes, matching `drainPruneClickTimeout` rather than the much larger
  `integrationSyncClickTimeout` -- a script write is a small, local-or-LAN operation, not a
  third-party catalog read).
- **"Reveal Scripts folder"** -- `Runner.RevealHook`, a fire-and-forget OS shell-out via the
  registered `HookInstaller.Reveal()`. Unlike Install, this needs no done channel or select-loop
  case at all: it mutates no state any submenu's own `sync()` renders, matching the same
  "discard the shell-out error" pattern `cmd/branchdam-agent/settings.go`'s `openWithDefaultApp`
  callers use.
- **No config-driven items** -- a hook has no `CatalogSyncConfig` and no menu-editable
  `integrations.resolve.scriptsDir` override (it is set in the Settings window, `SettingsView.ResolveScriptsDir`), so `hookSubmenu` has no
  `dispatch()` goroutine and no shared-`menuActionCh` involvement at all, unlike
  `integrationSubmenu`.

The disabled status line's wording is deliberately identical to the status page's own DaVinci
Resolve section (`hookStatusLine` in `hooksmenu.go`), so the menu and the status page never disagree
about what a given `HookState` means.

**Unverified on real hardware**, same caveat as the Integrations menu above: native Windows/macOS
CI executes the Go tests, but hosted runners cannot validate actual tray/menu rendering.

## Startup diagnostics and first-run setup

Issue #30: a tray launched with no console (`branchdam-agent-tray.exe`, or the macOS `.app` via
LaunchAgent/Dock double-click) had zero user-visible feedback if it failed to start. Two
independent fixes, deliberately not one:

- **A durable log file always lands**, regardless of whether anything can be displayed:
  `internal/agentlog.Setup()` installs an `slog.Logger` writing to both stderr and
  `%LOCALAPPDATA%\branchDAM\logs\agent.log` (Windows), `~/Library/Logs/branchDAM/agent.log`
  (macOS), or `$XDG_STATE_HOME/branchdam-agent/agent.log` (Linux, headless subcommands only --
  the tray itself never runs there). Rotates an existing file past 5MB to a `.1` sibling on next
  start; never blocks startup if it can't be created (falls back to stderr-only).
- **A best-effort error dialog on top**, naming that log path. Rendered by re-exec'ing this same
  binary as the hidden `branchdam-agent dialog` subcommand (`github.com/ncruces/zenity` --
  Win32-native on Windows, `osascript` on macOS, no cgo on any platform) rather than calling
  zenity in-process from the tray -- isolates two platform-specific unknowns neither of which
  could be verified from Linux development: whether a Win32 dialog renders correctly from a
  `-H windowsgui`-linked process before systray's own message pump has started, and whatever
  process-state assumptions a macOS `.app` launched by launchd carries. **Unverified on real
  hardware** -- see Known gaps below.

The same first-run path also covers a *missing* config, not just a broken one: `tray` writes a
starter config (also available headlessly via `branchdam-agent init`) and continues in gray
**not configured** mode. The operator completes server URL, API key, agent ID, and ingest storage
through Settings. Direct-upload mode does not require an archive root or path mappings unless
offline queueing is enabled; that outage fallback still writes the archive copy. Filesystem
dual-write mode always requires both. The starter file is always available for hand editing.

## Login-item registration

`internal/autostart/` implements login-item registration for both tray platforms --
`autostart_darwin.go` writes a LaunchAgent plist, `autostart_windows.go` writes an
`HKCU\...\Run` value via `golang.org/x/sys/windows/registry`. Off by default
(`tray.startOnLogin` in config). The plist XML rendering (`autostart.go`, untagged) has unit
tests that run on Linux; the platform-tagged write paths are proven by the
`build-windows`/`build-darwin` cross-compiles and native builds, not by Linux CI directly.

On macOS, toggling the setting never loads or unloads the job: the plist has `RunAtLoad`, so
`launchctl load` would start a second tray at once, and `unload` would stop a tray that was
started at login. launchd reads the plist at the next login. The only `launchctl` call is
`enable`, which clears the disabled flag that earlier versions set with `unload -w`.

## macOS `.app` bundle

`release-binaries.yml`'s `build-darwin` job assembles `branchdam-agent.app` around the built
binary via `tools/mkbundle` (a thin CLI wrapper over `internal/appbundle`, the package that
actually renders `Info.plist` and lays out `Contents/MacOS/branchdam-agent`), ad-hoc signs the
bundle, then packages it two ways: `branchdam-agent-<version>-darwin-arm64.tar.gz` (the self-update
payload -- see Self-update below for why it must stay a bare-bundle tarball) and
`branchdam-agent-<version>-darwin-arm64.dmg` (the user-facing manual-install download, with an
`/Applications` symlink alongside the app so drag-to-install is the obvious gesture -- see
Gatekeeper/quarantine/translocation below for why this is the download the README points at).
Shipping a second darwin asset raised the obvious question of whether go-selfupdate might pick
the `.dmg` instead of the `.tar.gz` -- checked against the vendored source
(`$(go env GOMODCACHE)/github.com/creativeprojects/go-selfupdate@v1.6.0/detect.go`'s
`getSuffixes`), not assumed: its candidate suffix list is a closed set
(`.zip`, `.tar.gz`, `.tgz`, `.gzip`, `.gz`, `.tar.xz`, `.xz`, `.bz2`, or no extension at all),
which does not include `.dmg` -- an asset ending `-arm64.dmg` cannot match. Re-check this if
go-selfupdate is ever upgraded past v1.6.0.

If GitHub has no macOS runner free, `build-darwin` is cancelled without starting and the release
gets no files. `.github/workflows/release-retry.yml` then re-runs the failed jobs; if it gives up,
run `gh run rerun <run id> --failed`.

**Release asset filenames (v1.9.0).** Every release asset's outer filename gained a
`<version>` infix (e.g. `branchdam-agent-v1.9.0-darwin-arm64.dmg`) so downloads from different
releases stop colliding in `~/Downloads` -- v1.8.0 shipped without one. This is safe for
already-installed clients precisely because of the closed-suffix-set matching documented in the
paragraph above: `getSuffixes`' own `assetMatchSuffixes` (detect.go) selects an asset by
`strings.HasSuffix`, not equality and not a prefix match, so a version segment inserted BEFORE the
`<os>-<arch><ext>` tail leaves that tail -- and the match -- untouched. `SHA256SUMS.txt` is the one
exception, and deliberately kept that way: `internal/selfupdate.ChecksumAsset` is matched by exact
name (`findValidationAsset`, same source file), so it must never carry the version --
`TestReleaseWorkflowChecksumAssetIsNeverVersioned` (`internal/selfupdate/
release_workflow_contract_test.go`) pins that. Re-check this reasoning at the same time as the
`.dmg` suffix check above if go-selfupdate is ever upgraded.

`LSUIElement=1` is what's meant to keep the tray out of the Dock and Cmd-Tab switcher; **this is
unverified on real hardware** -- no macOS host has been used interactively to confirm it. Verify
before relying on the macOS tray for day-to-day use.

`internal/appicon` renders a `CFBundleIconFile` (`Contents/Resources/icon.icns`) the same way
`internal/tray/icon.go` renders the tray glyph -- pure Go, no ImageMagick, no `iconutil`, no
binary asset committed to the repo, just a bigger canvas and a hand-rolled `.icns` container
(PNG-payload OSTypes, the same set a real `.iconset` + `iconutil` run would produce). Verified
against Pillow's own ICNS decoder as an independent parser, not just this repo's own round-trip
test. The geometry is hand-duplicated from `icon.go` rather than shared -- see that file's own
comment for why (neither is a natural place to add a build-time codegen step); a monogram change
in one needs mirroring in the other by hand.

### `branchdam://` deep links (macOS)

The bundle registers the `branchdam://` scheme (`CFBundleURLTypes`), so the server's
"Pair with local agent" button opens the agent. LaunchServices delivers the URL as a
`kAEGetURL` Apple Event, **never in argv**, so `effectiveLaunchArgs`'s bare-URL rewrite does
not apply on macOS. Two processes can receive it:

- **The tray** installs a GetURL handler (`internal/tray/openurl_darwin.m`) before
  `systray.Run`, so a cold launch by the link is not lost. URLs are queued to `Run`, which
  calls `handleDeepLink`.
- **The UI window** (`cmd/branchdam-agent-ui`, Wails `mac.Options.OnUrlOpen`) forwards the URL
  to the tray's `POST /api/actions/pair` with `"source":"deeplink"`.

Either way the tray **always** asks the operator to confirm the server and agent ID before
writing config, regardless of `tray.confirmDestructive` -- any web page can fire a
`branchdam://` link. With no dialog available the pair is refused. The confirmation and
outcome run detached (the loopback endpoint answers `202` with `pending: true`), reported
through a tray notification.

After a self-update rewrites `Info.plist`, `updateBundleInfoPlist` also runs
`lsregister -f` on the bundle (best-effort, logged on failure) so scheme/UTI changes take
effect immediately.

### Ad-hoc signing (not notarization)

The bundle is ad-hoc signed in CI (`codesign --force --sign - dist/branchdam-agent.app`, gated
on `codesign --verify --strict`) -- free, no Apple Developer account, no secret in CI. This is
what turns a fresh download's Gatekeeper failure from **"is damaged and can't be opened"** (a
dead end with no path forward) into the ordinary unidentified-developer prompt that
right-click → Open clears. It is *not* notarization: macOS still shows a first-launch warning,
and there is no Apple-issued ticket stapled to the bundle. Go's own darwin/arm64 linker already
ad-hoc-signs the *inner Mach-O* automatically (confirmed via `LC_CODE_SIGNATURE`); the CI step
signs the *bundle* on top of that, which is the layer that was actually missing.

Because it's an ad-hoc signature rather than a Developer ID one, there is no stapled ticket for
self-update's inner-binary swap to invalidate -- Apply mutating the bundle's inner binary after
an ad-hoc `-` signature is unaffected by it, so this doesn't reopen the self-update conflict a
real Developer ID signature would (see Self-update below). Developer ID + notarization would
remove the warning prompt entirely, at the cost of a $99/yr account and a rework of macOS
self-update to swap the whole `.app` rather than the inner binary -- deferred, tracked
separately.

### Gatekeeper, quarantine, and translocation

A browser download typically sets the `com.apple.quarantine` extended attribute on the
downloaded archive's contents; launching an unsigned-or-ad-hoc-signed, un-notarized app from a
quarantined, non-standard location (`~/Downloads` in particular) can trigger macOS's App
Translocation, which runs the bundle from a randomized **read-only** mount
(`/private/var/folders/.../AppTranslocation/...`). `internal/selfupdate.DetectLayout` refuses
(`ErrTranslocated`) rather than silently fail or register a login item at a path that
disappears on reboot. **Install by dragging `branchdam-agent.app` from the `.dmg` window to the
`Applications` symlink beside it** -- this both clears the translocation and is required anyway
for self-update to have write access to the install directory (see Self-update below).
Downloading via `curl`/`tar` in a terminal instead of a browser avoids the quarantine attribute
entirely, if preferred.

**Unverified, and specific to the `.dmg`:** launching `branchdam-agent.app` directly from the
still-mounted disk image (rather than dragging it out first) is a new launch context the `.dmg`
introduces -- a UDZO-format `.dmg` mounts read-only. `isTranslocated`'s path check is
`/AppTranslocation/`-specific and would **not** match a `/Volumes/branchDAM Agent/...` path, so
`DetectLayout` would build a plain layout rather than refuse with `ErrTranslocated`. The expected
fallback is that `Apply`'s own `checkWritable` probe (`internal/selfupdate/install.go`) then
fails naturally with `ErrTargetNotWritable` wrapping the OS's own "read-only file system" error --
a different, but still actionable, message. Confirm this on hardware before relying on it; if the
actual message turns out to be confusing rather than actionable, that's the fix to make, not a
new `/Volumes/` path-pattern check -- this repo's target workstations routinely have real,
writable secondary volumes mounted under `/Volumes/` (NAS mounts, external/Thunderbolt SSDs), so
blanket-flagging that prefix would misclassify a legitimate non-boot-volume install.

## Self-update

Checking for an update is **on by default** (`selfUpdate.enabled: true` is the Go-level and
`config.example.yaml` default) -- no build tag required, compiled into every build. Checking is
a read-only GitHub API call; it never downloads or writes anything. Set `selfUpdate.enabled:
false` for zero outbound GitHub traffic. `internal/selfupdate.Updater` always configures a
`ChecksumValidator` against the release's `SHA256SUMS.txt`; nothing in this repo's release
pipeline is OS code-signed or notarized, so that checksum, the Sigstore signatures and the signed
version statement (see Sigstore attestation below) are the integrity controls before a downloaded
binary is written to disk.

Notify-and-confirm, never unattended: the tray checks on startup and periodically thereafter
(`selfUpdate.checkIntervalHours`, default 24h) and exposes "Install and restart" once an update is
found. The tray menu and the native branchDAM window both offer that action; nothing downloads or
applies until it is explicitly confirmed (or, on a headless host, `branchdam-agent update` is run
and confirmed). While an apply is running, the native window shows its phase and any failure
instead of appearing idle. `selfUpdate.enabled` gates whether the binary may contact GitHub at all,
not whether an update, once found, gets applied automatically; that second gate is always a
separate, explicit action regardless of this flag. The install refuses while an ingest is in
flight, for the whole duration of the download and apply, not just at the moment the click is
handled -- `internal/tray.Runner.TryLockIdle` holds the same gate `TriggerIngest` does.

**Bundled ExifTool.** The macOS `.app` and the Windows installer carry ExifTool (macOS:
`Contents/Resources/exiftool/`; Windows: `$INSTDIR\exiftool\<version>\`).

On Windows the self-update zip carries it too, under `exiftool/<version>/`. A running agent holds
its ExifTool's files open, so each version gets its own folder and `$INSTDIR\exiftool\CURRENT` (one
line, `<version>`) names the one in use. After the binaries have swapped, self-update extracts a
new version from the already verified zip, checks that `exiftool.exe -ver` prints that version, and
only then replaces `CURRENT`, keeping the old value in `CURRENT.previous` for a rollback. A failed
ExifTool update does not fail or undo the agent update: the old ExifTool stays in use and the
update result carries a warning. The next tray start deletes version folders that neither file
names; only the tray does this, so an install updated solely with `branchdam-agent update` keeps
its old folders until a tray runs. A lock on `$INSTDIR\exiftool\.lock` keeps a starting tray and
a running update or rollback from changing the folder at the same time. An update applied by an agent older than this feature replaces only the binaries, so
ExifTool follows with the update after that (or by running a newer installer).

On macOS the self-update tarball carries the whole `.app`, and after the binaries have swapped
self-update extracts `Contents/Resources/exiftool/` from the already verified tarball into
`exiftool.partial/`, checks that it runs (`/usr/bin/perl exiftool -ver`), and, if the version differs
from the installed one (or none is installed), renames it into place, keeping the replaced tree as
`exiftool.previous/` for a rollback. The bundle is re-signed afterwards. A failed refresh does not
fail or undo the agent update: the old ExifTool (or none) stays and the update result carries a
warning. This first takes effect on the update **after** the release that introduces it, because that
release is installed by the older updater; reinstalling from the `.dmg` gets ExifTool at once. Where
there is no bundled copy, the agent falls back to `PATH` and the Homebrew locations.

**Self-update requires a per-user install location.** Applying writes a replacement binary next
to the running one, which needs write permission on the containing directory --
`/Applications` or `C:\Program Files\` are not writable without elevation.  Install to
`~/Applications` (macOS) or `%LOCALAPPDATA%\Programs\branchDAM\` (Windows); a system-wide
install can still be updated, just not by itself -- reinstall the release archive instead.

On Windows, one apply replaces both `branchdam-agent.exe` and `branchdam-agent-tray.exe` --
`internal/selfupdate.DetectLayout` finds the sibling and `Updater.Apply` applies to it first,
the running exe last, so a failure partway through never leaves the two at different versions.
On macOS, go-selfupdate's archive-entry selection matches an archive member by base name
regardless of its path inside the archive, so it extracts and replaces
`branchdam-agent.app/Contents/MacOS/branchdam-agent` without ever touching the bundle itself;
`Apply` rewrites `Info.plist` locally right after (via the same `internal/appbundle` renderer
`tools/mkbundle` uses at build time) so `CFBundleVersion` doesn't go stale. This is why the
bundle only ever carries an **ad-hoc** signature (see the macOS `.app` bundle section above), not
a real Developer ID one: a real signature binds a verifiable signature to the bundle's exact
contents and would be invalidated by `Apply`'s later, unsigned rewrite of the inner binary and
`Info.plist`; an ad-hoc signature has no such verification chain (and no stapled ticket) for that
rewrite to invalidate. Moving to Developer ID signing would need self-update reworked to swap the
whole `.app` atomically instead of mutating pieces of an already-signed one in place.

`go-selfupdate` v1.6.0 imports `golang.org/x/crypto/openpgp` unconditionally from its top-level
package, which `govulncheck` flags as `GO-2026-5932` (unfixed, no upgrade path -- v1.6.0 is the
newest tag). The `test-go / lint-and-test` check suppresses that specific finding via
`s3ntin3l8/.github/ci-go.yml`'s `govulncheck-ignore` input. See tracked issue #14 for when the
ignore entry can be dropped.

### Rollback (issue #33)

Every target `Apply` touches is replaced through its own `go-selfupdate` `Updater` instance,
configured with `OldSavePath: "<target>.previous"` -- go-selfupdate's own `su.Config.OldSavePath`
is a single fixed string per `Updater`, and this package's shared `Updater` is reused across every
target in a layout, so setting it there would make a Windows install's second target (the primary
exe) silently overwrite the sibling exe's just-saved backup at the same path. A fresh per-target
`Updater` is cheap (no network, just a struct) and sidesteps that. The multi-target swap is
all-or-nothing for every failure the process survives (`applyAllTargets`), and the rollback label
(the version sidecar next to the primary's own backup, `<primary>.previous.version`) either
matches the backups on disk or is absent. A prior rollback's label is withdrawn before any target
is touched, since the first swap overwrites that target's `.previous`. If deleting it fails, the
update stops with nothing replaced. If the first target then fails with its `.previous` still in
place (download, checksum, signature), nothing was replaced and the prior label is written back.
go-selfupdate deletes that `.previous` just before moving the current binary aside, so a failure
from there on leaves the label withdrawn. If a target's swap fails after moving the current binary
aside and go-selfupdate can't move it back, `applyAllTargets` moves it back from `.previous`
itself. If any later target fails, every target already swapped is restored from its fresh
`.previous` backup and that backup removed, so the install ends back on the running version
everywhere with no rollback advertised. Only once every target has swapped is the version being
replaced recorded in the label. A label-write failure at that point is treated like a target
failure (every target is restored), so a new version is never left live without a matching
rollback label. Before this, the label was written before the first swap, so a failure on the
primary after the siblings had swapped left mixed versions plus a rollback label that did not
match the backups on disk.

A crash (power loss, kill) part way through an apply is not covered, though it never leaves a
wrong label: the prior label is already withdrawn, so no rollback is offered. That holds from the
moment the apply starts -- a kill during the first download, with every binary still unchanged,
also loses the prior rollback, since the label is only written back for a failure the process
reports. A crash before the
primary swaps can leave the siblings on the new version and the primary on the old one; running
`update` again finishes the job, since the primary still reports the old version and the update
is offered again. A crash after the primary swaps (for a single-target install, such as a headless
Linux one, any crash after its one swap) leaves every target on the new version with no rollback
until the next update.

`internal/selfupdate.RollbackInfo`/`PreviousVersion` read the label to report whether a rollback is
available and to which version, and `Rollback` uses it to restore every target from its own
`.previous` file (via go-selfupdate's exported `update.Apply`, reused in the reverse direction --
never re-validating the backup's checksum, since it was already checksum-validated once, by
`Apply`, at the point it was written) and to rewrite a macOS bundle's `Info.plist` back to the
rolled-back version. Rollback applies to targets in the *same* order `Apply` does -- siblings
first, the running exe last -- for the identical safety reason: a failure on a sibling aborts
before the running binary is touched. Each target's own `.previous` backup is removed immediately
after that target is restored (not batched at the end), and the version sidecar only after a
successful `Info.plist` rewrite -- so a mid-rollback failure leaves exactly the still-pending
state in place (safe to retry: an already-consumed backup is treated as an idempotent no-op, not
an error) rather than either advertising a stale rollback or losing the ability to retry a failed
`Info.plist` write. Once everything succeeds, the tray's "Roll back to vX" menu item (and
`update -rollback`) disappear again until the next `Apply` creates a fresh one.

Rollback makes no network call at all -- it is deliberately **not** gated by `selfUpdate.enabled`,
unlike Check/Apply. An operator who has since disabled self-update checking can still undo an
update they applied while it was enabled. `update -rollback [-yes]` is the headless equivalent of
the tray's "Roll back to vX" menu item; both prompt for confirmation unless `-yes`/an explicit
click bypasses it, mirroring Apply's own confirm-unless-`-yes` shape.

**The per-target `Updater` construction does not fix the pre-existing double download on
Windows.** Each target still calls its own `UpdateTo`, which downloads and checksum-validates the
release archive independently -- twice on Windows, once for each binary, exactly as before this
PR. Genuinely downloading once and applying to N targets would require calling
`go-selfupdate`'s unexported `download`/`validate` methods indirectly (there is no exported
"fetch once, apply many" entry point), which would mean reimplementing this repo's *only*
integrity control (see this section's opening paragraph) as a hand-maintained copy that silently
stops tracking upstream if the configured `Validator` ever changes -- e.g. to a chained
`PatternValidator` for a future PGP-over-SHA256SUMS check. That is a strictly worse trade than one
extra ~10MB download on one platform, so this PR keeps calling `UpdateTo` per target and accepts
the cost. See Known gaps.

### Sigstore attestation

The release workflow (`.github/workflows/release-binaries.yml`) signs every published asset
with Cosign v2.6.5 `cosign sign-blob --yes` (keyless OIDC mode, pinned to
`https://token.actions.githubusercontent.com` as the OIDC issuer and to this repo's workflow
URL as the certificate SAN). `internal/selfupdate.Apply` runs the matching keyless
verification in-process via `github.com/sigstore/sigstore-go` after
`go-selfupdate`'s `ChecksumValidator` checks the SHA-256. The verify proves the release was
built by this repo's signed release workflow; a release page write by anyone without the
workflow identity cannot produce a signature that passes.

The historical v1.5.0 workflow uploaded raw assets before its Cosign step failed and therefore
has no `.sig`/`.cert` sidecars. Upgrade from it manually if self-update reports a missing
attestation. v1.6 and later publish only after the complete signed artifact set verifies.

**`.cert` encoding.** `cosign sign-blob --output-certificate` writes a single-line
`base64(PEM)` blob, not raw PEM; cosign's own loader (`loadCertFromPEM`) base64-decodes
first and falls back to the raw bytes, which is why the workflow's `verify-blob` step
always accepted it. `internal/selfupdate`'s `parseLeafCert` did not, so releases
v1.10.0–v1.15.0 were rejected with `.cert is not PEM-encoded` and self-update dead-ended
on every platform. Two changes close it, and both are load-bearing:

- `unwrapCertPEM` accepts either encoding (raw PEM, or base64 whose decode is a PEM
  `CERTIFICATE`), mirroring cosign. It is an encoding layer only — single block, cert
  type, DER parse, Fulcio chain, OIDC issuer, SAN and ECDSA checks are all unchanged.
- the release workflow rewrites every `.cert` to raw PEM *before* its `verify-blob` step,
  so the attest job — which runs before anything is published — fails closed if cosign
  ever rejects the normalized file, and so already-installed agents ≤ v1.15.0 (whose
  parser only accepts raw PEM) can verify the next release without needing this fix
  first.

`internal/selfupdate/testdata/release-cert-v1.15.0.cert` pins the real published wire
format so the historical assets stay covered even though new releases normalize.

`Apply` runs a `sigstorePreflight` step once per call (between the `GreaterThan` check and
the sidecar-write) that downloads the `.sig` + `.cert` next to the release archive on
GitHub's release-asset CDN (~6 KB total), populating an in-memory cache keyed by asset
name. The per-target `UpdateTo` calls share that cache via a composed
`sigstoreValidator` (SHA-256 first, then Sigstore). The dedupe-by-name in the preflight
ensures the Windows two-binary apply (`branchdam-agent.exe` + `branchdam-agent-tray.exe`
sharing one archive) makes one network round trip per asset, not two. The fetch uses an
`http.Client{Timeout: 30 * time.Second}` so a stalled CDN connection can't block the
preflight indefinitely.

**Version.** The release tag that `Apply` compares versions by is not signed, and the archive's
signature says who built it, not which release it is. `verifyReleaseStatement`
(`internal/selfupdate/release_statement.go`) therefore also verifies `SHA256SUMS.txt`'s own
`.sig`/`.cert` before any target is swapped, and requires that file to list exactly
`branchdam-agent-v<version>-<os>-<arch>` (`.zip` on Windows, `.tar.gz` elsewhere) for the version
being installed; the downloaded archive must have the digest listed there. A missing, altered or
differently versioned statement refuses the update. Every release since v1.9.0 that has an archive
to offer also has a signed `SHA256SUMS.txt` with versioned names, so no release asset was added for
this. Rollback restores local backups and does not use it. On the workflow side, the attest job signs nothing under a
release version unless it is that release: a candidate's `version-suffix` may not start with a
version number, and a direct dispatch with a `release-tag` must run from that tag's ref.

What this does and does not prove:

- **Proves:** the cert chains to a trusted Fulcio root (embedded in the binary, see
  `internal/selfupdate/trusted_root_public_good.json`), the cert's OIDC issuer matches
  `https://token.actions.githubusercontent.com` exactly, the cert's SAN is this repo's
  `release-binaries.yml` run at `refs/heads/main` or at a version tag (`refs/tags/vX.Y.Z`),
  and the signature is a valid
  ECDSA-P256 over SHA-256 of the archive bytes. The version installed is the one the signed
  `SHA256SUMS.txt` states for that archive.
- **Does not prove:** the signing time (Rekor / SCT / TSA verifiers are deliberately
  disabled). Fulcio certs are 10-minute validity windows; without Rekor, a signature
  is "trusted" only as long as the cert was within its 10-minute window at the moment
  of the verify call. This is an acceptable trade for an agent that may be online only
  briefly for self-update: the load-bearing threat the verify closes is "a
  non-maintainer with release-page write access mints a release," which cert+issuer+SAN
  already defeats. Proving the *signing event* (Rekor) requires a workflow change
  (upload the inclusion proof with the asset) and a new online dependency at apply time;
  deferred.

The trusted root is a hand-pruned subset of
`https://github.com/sigstore/sigstore-go/blob/v1.3.0/examples/trusted-root-public-good.json`
(Fulcio root + intermediate only; Rekor / CT / TSA sections are removed because the
verify path skips those verifiers). When Sigstore rotates the Fulcio root, future
releases will fail cert-chain verification against the stale embedded root. **At that
point a future PR must re-fetch the upstream example, prune the same way, and re-commit
`internal/selfupdate/trusted_root_public_good.json` -- otherwise every workstation
running the agent will refuse to self-update.** Track
`https://github.com/sigstore/Fulcio` for rotation announcements; see
`internal/selfupdate/sigstore.go`'s package doc for the rotation cadence rationale.
A live-refresh via TUF is the proper long-term answer but is out of scope here.

## Known gaps

- **`LSUIElement=1` Dock-suppression is unverified on real hardware**, as is whether AppKit's
  bundle discovery still honors it when launchd execs the bundle's inner binary directly rather
  than opening the `.app` -- see the macOS `.app` bundle section above.
- **The exact Gatekeeper prompt wording, and whether App Translocation actually triggers the way
  described above, are unverified** without a macOS host to observe them directly.
- **The Windows two-binary self-update apply, the macOS relaunch-via-`open -n -a` path, and
  rollback (issue #33) are all unverified end-to-end** -- `internal/selfupdate`'s archive-entry-
  selection, checksum, and rollback-restore logic are pinned by tests that run on Linux CI (see
  that package's tests, including `rollback_test.go` against fabricated `InstallLayout`s), but a
  full download-verify-swap-relaunch cycle, and a subsequent roll-back, have not been exercised on
  real Windows or macOS hardware. See the Hardware verification checklist below.
- **The release archive is still downloaded and checksum-validated once per target -- twice on
  Windows -- even after issue #33's rollback work.** Accepted cost, not fixed: see the Rollback
  subsection above for why a genuine single-download fix would mean reimplementing
  `go-selfupdate`'s unexported download/validate pipeline by hand, moving this repo's only
  integrity control out of the library's hands.
- **The startup-error dialog (issue #30) is unverified on real hardware.** Does it actually appear
  when re-exec'd from `branchdam-agent-tray.exe` (a `-H windowsgui`-linked process with no
  console, before systray's own message pump has started), and from the `.app` bundle launched by
  launchd? `dialog.go`'s flag parsing, exit-code mapping, and the first-run wizard's prompt/cancel
  logic are all pinned by tests that run on Linux CI, substituting a fake for the actual
  `zenity` call -- but nothing here has exercised a real Win32 dialog or a real launchd-spawned
  `osascript` call. The durable log file (`internal/agentlog`) is independent of this and does not
  share the gap.
- **The settings menu's dialogs (issue #31) -- RETIRED by issue #211.** Every free-text/checkbox
  field that used to fire a zenity dialog from the Settings/Integrations menus moved to the Wails
  Settings window instead (see the Advanced menu / Integrations menu sections above); the tray's
  own remaining Advanced items (Reload config, Open config.yaml, Reveal config folder) don't go
  through the `dialog` subcommand at all -- `OpenConfigFile`/`RevealConfigFolder` shell out to the
  OS's own "open with default app" command directly (`cmd/branchdam-agent/settings.go`'s
  `openWithDefaultApp`), and `Reload` is a pure config re-read with no UI of its own. The
  equivalent "does this actually render on real hardware, from a running tray's click handler"
  concern this bullet used to name now lives with the Wails window instead -- see "Native app UI"
  above and the hardware checklist's items 11/13/15/16 (Windows) and 13/14/16 (macOS). The
  startup-error dialog bullet immediately above is UNAFFECTED by this retirement: it's a different
  dialog, fired before `systray.Run` even starts, still real and still unverified.
- **Tray queue status has no live rate/ETA or in-progress-transfer readout (issue #32, closed
  by #85 for ingest; drain ETA still pending).** The Wails window and tray tooltip show a real
  `internal/queue.Store.Counts` snapshot (pending, permanently failed, done) plus the last
  completed drain/prune pass's summary. Live ingest progress (per-file path, bytes done / total, phase, plus overall run progress `RunProgress` with `x/y files`, source bytes done/total, worked bytes, start time, and 1-based `cardIndex`/`cardCount`) is shipped by #85, #427, and #437: in `internal/ingest/progress.go`, `RunProgress` is emitted through `Engine.RunProgress` by `IngestCard`/`IngestCardOffline`, wrapped by `internal/tray`'s `RunProgress` with `WithCardPosition` across multi-card batch loops, while `ProgressEvent` is fed by `WithProgress` from `DualWrite`/`WriteLocal`/`Verify`/`CopyToArchive`/`Drain` (surfaced via `Engine.Progress` and `WithDrainProgress`), rendered in the tray tooltip via `internal/tray/tooltip.go`'s `FormatIngestProgress`, in the tray menu status line via `summarize`, in the Wails window's `renderIngest` and dashboard `Ingest` tile, and exposed in status JSON (`TestHandleStatusJSON`, `TestRunnerIngestProgressRecordedAndCleared`, `TestIngestStartTwoVolumesReportsCardPosition`). What remains open: a bytes/sec rate / ETA for
  drain's archive copy (the bytes/sec signal exists per-file but is not yet aggregated across
  the concurrent copy + verify pipeline). `offline.drainIntervalSecs`/`prune.intervalMinutes`
  are also config-file-only for now -- not yet exposed in the window's settings form. Note also
  that `Runner.Status()` performs a real `queue.Store.Counts` read on every call -- the tray's
  5s menu-refresh tick and every status/`/api/status` request -- bounded to 5s (`statusQueueReadTimeout`)
  so a wedged read can't hang the whole tray menu, but still a real query against `queue.db`
  each time; this is more impactful the larger or more NAS-backed-network-latency-prone
  `offline.queueDbPath`'s storage is.
- **Tray-driven drain/prune passes are unverified on real hardware.** `Runner.TriggerDrain`/
  `TriggerPrune`'s locking (a dedicated mutex for drain, sharing the ingest/self-update gate for
  prune) and the two background timers (`cmd/branchdam-agent/queueagent.go`'s `startPeriodic`) are
  pinned by unit tests with fake `Drainer`/`Pruner`s, but nothing here has exercised a real
  drain/prune pass running concurrently with a real card ingest on Windows or macOS.
- **The Luminar Neo catalog query is verified against exactly one catalog version.** Checked
  against `db_version 155` (see [`luminar-catalog.md`](luminar-catalog.md) for the full record);
  a different Luminar Neo version's schema is unconfirmed. More importantly, Luminar Neo itself
  stores no relational edit->source lineage at all -- pairing is inferred from filename
  convention (`_upscale`/`_panorama`), not read from the catalog. Use `--dump-schema` /
  `-query-file` to correct row extraction against a different version, and
  `-derivative-suffixes` to correct the pairing heuristic without a code change.
- **The hardened `/api/*` surface (see Status page above) has one consumer so far** --
  `cmd/branchdam-agent-ui`. It now exercises `GET /api/status`, `GET`/`POST /api/settings`,
  `POST /api/settings/integration-{path,rewrites}` (the Settings section, Track 3d), and
  `POST /api/actions/{sync,hook-install,hook-reveal,test-connection,check-update,apply-update}`
  (the Integrations/hooks, server, and self-update buttons, Track 3e). The window also carries
  every tray-menu action (audit item A12): **Storage & ingest** has "Ingest now" and "Import from
  folder…" (`POST /api/actions/ingest-start`, which returns 202 at once and runs each volume
  through `Runner.TriggerIngest` -- behind `Runner.gate`, honouring the pause gate, never
  auto-ejecting), "Cancel ingest" (`POST /api/actions/cancel-ingest` -> `Runner.CancelIngest`,
  which stops the walk before the next file: the file in flight still finishes its copy, verify
  and registration, the card is not ejected, and one cancel ends a multi-card batch), and
  Pause/Resume (`POST /api/actions/pause`); the Queue section has "Drain now"/"Prune now" (`POST
  /api/actions/{drain,prune}`, now bounded server-side by the same 2-minute
  `drainPruneClickTimeout` the tray menu uses) and a failed-rows list (`GET /api/queue/failed`)
  with a per-row "Retry" and "Retry all" (`POST /api/actions/queue-retry`, `queue.Store`'s
  `ResetFailedNode`/`ResetFailed` -- the same reset `queue-drain -retry-failed` runs; the rows
  drain on the next pass); the Self-update section has "Roll back to vX" (`POST
  /api/actions/rollback-update`, taking the same idle gate as the tray menu's rollback and
  restarting through the same `restarting` phase as a window apply, with `RolledBack` set);
  while `deletedCopies` is non-empty the Queue section lists those local edit copies (file name,
  path) with "Trash on server" / "Keep on server" and, while `deletedCopiesReview` is true,
  "Hide and review" (`POST /api/actions/deleted-copies-answer`,
  body `{"trash": bool, "review"?: bool, "rowIds": [string]}` -> `Runner.AnswerDeletedCopies` -> the reporter's
  `Answer`, scope everywhere / here / review for the listed rows that are still pending, never one
  detected since; the tray prompt likewise answers only the copies it counted). The route is bounded server-side by
  `drainPruneClickTimeout`, refuses while paused or while a deleted-copy sweep is running, and
  the list is re-read read-only afterwards (a failed send stays listed).
  Drain, prune and roll back ask for confirmation through a native dialog (`App.ConfirmAction`)
  whenever `tray.confirmDestructive` is on, like their tray menu items. `POST
  /api/actions/ingest` itself is unused by the window and kept for scripted callers. None of it
  has run on real Windows/macOS hardware yet -- see the hardware checklist. Known limitations,
  by design rather than oversight: `POST
  /api/actions/ingest` runs synchronously to completion with no server-side timeout (a real card
  ingest can take minutes; the caller should not assume a fast response); there is no rate limiting
  beyond the token check itself; and the only way to revoke a leaked token is a tray restart (no
  explicit revoke endpoint). `POST /api/actions/pause` only ever toggles the session-only pause gate
  -- toggling the persisted `ingest.pauseUploadOnMetered` config key goes through `POST
  /api/settings` instead, like any other persisted setting.
- **`prune` is not real Tier-1 NLE scratch pruning.** It only ever considers files ingested via
  `ingest -offline` (rows in `queue.db`) -- a plain online `ingest` has no durable local-path
  ledger to prune against. Real Tier-1 `LOCAL_SCRATCH` pruning stays architecturally blocked on
  branchDAM's side (branchDAM issues #230, #266): nothing can mint a `storage_location_id` for
  an unmounted tier without breaking that invariant.

## Hardware verification checklist

Everything above marked "unverified on real hardware" needs a real Windows 11 machine and a real
macOS (Apple Silicon) machine to check off -- nothing in this list can be exercised from this
hosted CI environment. Run through this after any change to
`internal/tray`, `internal/selfupdate`, or `internal/appbundle`; check off what passes, and file
an issue (with what actually happened) for what doesn't, rather than silently updating this list
to say "verified."

**Windows:**

1. First-run bootstrap: delete `%AppData%\branchdam-agent\config.yaml`, launch from the installer
   finish page and Start Menu -- confirm the tray remains running in gray "not configured" mode,
   a starter config is created, and Settings can supply server URL, API key, agent ID, and roots.
2. Startup-error dialog: hand-edit `config.yaml` to something `Validate()` rejects (e.g. an
   unexpanded `${VAR}` in `server.apiKey`), launch `branchdam-agent-tray.exe` -- confirm an error
   dialog appears (before systray's own message pump has started) naming the log path at
   `%LOCALAPPDATA%\branchDAM\logs\agent.log`.
3. Advanced menu (slimmed by issue #211): with a config already in place, open the tray's
   Advanced submenu -- confirm it shows exactly three items (Reload config, Open config.yaml,
   Reveal config folder), click each, and confirm "Reload config" picks up a hand-edit made to
   `config.yaml` while the tray is running (e.g. change `ingest.pollIntervalSecs`) without a
   restart. Every free-text/checkbox field this item used to test (server URL, API key, naming
   template, folder pickers, start-on-login, confirm-destructive, self-update interval, etc.) is
   now covered by item 13's Settings-form checks in the native window instead -- confirm changing
   one of them there (e.g. "Confirm destructive actions") and then triggering a destructive tray
   action (Drain/Prune) shows the confirmation dialog with NO tray restart in between, verifying
   the reload()-driven live-update fix issue #211 made alongside the menu removal.
4. Full self-update cycle: publish (or point `selfUpdate.repo` at) a test release one patch version
   above the running build, click "Install and restart" -- confirm both `branchdam-agent.exe` and
   `branchdam-agent-tray.exe` end up at the new version, the tray relaunches cleanly, and
   `%LOCALAPPDATA%\branchDAM\logs\agent.log` shows no partial-apply errors.
5. Rollback: immediately after step 4, click "Roll back to vX" (or run
   `branchdam-agent update -rollback`) -- confirm both `.exe`s are restored to the pre-update
   version, the tray relaunches, and a second "Roll back" attempt correctly reports nothing left
   to roll back to.
6. Tray-driven queue: with the queue on (the default) and `prune.enabled: true` set, ingest a card
   offline, then let the tray's own drain/prune timers run (or use "Drain queue now"/"Prune now")
   -- confirm the Wails window's queue counts update and a card ingest started while a drain/prune
   pass is in flight is never blocked or corrupted.
7. Integrations menu (**superseded:** the tray menu was removed in v1.9.0 -- run these checks from
   the window's Integrations section; see
   [`tray-settings-inventory.md`](tray-settings-inventory.md)) (slimmed by issue #211): open the top-level "Luminar Neo" item (a sibling of
   Settings, not nested under it) -- confirm it shows only the read-only status line, "Sync
   timeout" (30s/1m/5m/10m), and "Sync now" (Enabled/Dry run/Catalog path/Sync every/Path rewrites
   moved to the Wails window's own per-integration block -- covered by item 13/15 instead). Set
   "Enabled" and "Catalog path" via the window, leave "Dry run" on, then click the tray's own
   "Sync now" -- confirm it reaches the configured `server.baseUrl` (check the audit queue for the
   emitted edge; confirm the Wails window's own Integrations section shows the same links/annotations
   count with no "(dry run)" marker once Dry run is off from the window). Also
   confirm a Settings-menu click and an Integrations-menu click issued back-to-back never
   cross-contaminate each other's "last change failed" title, and that clicking "Sync now" from
   BOTH the tray and the Wails window (item 15) in quick succession shows "Skipped -- already
   running" on whichever one lands second, never a concurrent double sync.
8. Timer-driven sync: set `integrations.luminar.syncIntervalMinutes: 1` and leave the tray running
   with "Dry run" on -- confirm a sync pass fires on its own (no menu click) roughly once a minute,
   the Wails window's "last sync" timestamp advances each time, and the `(dry run)` marker is present
   throughout since no real POST should ever leave the workstation.
9. Resolve hook install, headless: run `branchdam-agent resolve-hook -install` with no `-dir`
   override -- confirm it installs into
   `%APPDATA%\Blackmagic Design\DaVinci Resolve\Support\Fusion\Scripts\Utility\`, and opening the
   script from Resolve's own Workspace ▸ Scripts ▸ Utility menu actually runs it.
10. DaVinci Resolve hook menu (**superseded:** the tray menu was removed in v1.9.0 -- run these
    checks with "Install"/"Reveal" under Render hooks in the window; see
    [`tray-settings-inventory.md`](tray-settings-inventory.md)) (issue #68): open the top-level "DaVinci Resolve" item (a sibling of
    the Integrations menu's own items) -- confirm the disabled status line matches whatever item 9
    just installed, click "Install / update render hook" and confirm the status line updates to
    "installed and up to date" without a tray restart (state is cached and refreshed only by this
    click -- see the DaVinci Resolve hook menu section above), and click "Reveal Scripts folder" and
    confirm Explorer opens the correct directory. Also confirm a rapid double-click on "Install /
    update render hook" shows the "(skipped just now -- already running)" note rather than running
    two installs concurrently or silently dropping the second click.
11. Native app UI status window (`cmd/branchdam-agent-ui`, Track 3c): with the tray running, launch
    `branchdam-agent-ui.exe` from wherever the installer placed it (`$INSTDIR`, alongside the tray --
    see item 15 for verifying the installer actually put it there) -- confirm a window opens
    showing the same status the embedded page shows, refreshing roughly every 5 seconds; quit the
    tray and confirm the window switches to an "agent doesn't seem to be running" message rather than
    hanging or crashing; restart the tray and confirm the window recovers on its own once the new
    session token is in place. Launch a second copy of the binary and confirm it focuses the existing
    window (`SingleInstanceLock`) rather than opening a second one.
12. Installer/binary icon (issue #201): run the installer -- confirm the installer window's
    title-bar icon, the taskbar entry while it's running, and (after install) the Start Menu
    shortcuts and Add/Remove Programs entry all show the real branchDAM monogram, not MUI2's
    bundled default or the generic Windows executable icon. Confirm both `branchdam-agent.exe`
    and `branchdam-agent-tray.exe` show the real icon in Explorer's icon view (not just the list
    view, which can mask a missing icon resource by falling back to the file-type default).
13. Native app UI settings form (Track 3d): in the same window as item 11, confirm the Settings
    section loads with every field pre-filled from the current config (except the API key's own
    "not shown" field). Edit a text field and tab away; confirm
    "Saving…" then "Saved" appears next to it and the change actually lands in `config.yaml`.
    Click "Browse…" on the archive root field and confirm a native folder picker opens (not a
    frozen window -- this blocks on Wails' own dialog, which needs the window's message loop
    still pumping). Toggle a checkbox and a select (e.g. self-update interval) and confirm each
    saves independently. Submit an invalid value (e.g. clear Agent ID to blank) and confirm the
    field's own status turns red with the agent's rejection reason, not a silent failure. Confirm
    editing one field does not reset any other field's in-progress edit (the settings form must
    never re-fetch on the 5-second status poll).
14. Packaging (Track 3f): run the installer -- confirm `branchdam-agent-ui.exe`, a "Open
    branchDAM.lnk" Start Menu shortcut, and the other two binaries all land in `$INSTDIR`. Confirm
    the window's own title bar and (once #211 lands) its header both show a real stamped version,
    not "dev". Trigger a self-update (or a rollback) from the tray and confirm all three `.exe`s end
    up on the new version together, not just the two that existed before this PR -- this is the one
    thing `internal/selfupdate`'s own tests can't exercise end-to-end (they fabricate `InstallLayout`s
    rather than running a real `Apply` against a real release). Uninstall and confirm
    `branchdam-agent-ui.exe`, its shortcut, and any `.previous`/`.previous.version` sidecar files are
    all gone, matching the existing two-binary cleanup.
15. Native app UI integrations/hooks actions (Track 3e): in the same window as item 11, with a
    catalog integration configured and enabled, click "Sync now" in the Integrations section --
    confirm the button disables and shows "Syncing…", the row updates with the real links/annotations count
    once it completes, and the Wails window (if open) shows the identical result (both
    read the same `Runner` state). `actionButtonRow` disables its own button for the duration, so a
    second click on the SAME button can't race the first -- instead, start the tray's own
    `integrations.luminar.syncIntervalMinutes: 1` timer (item 8) or click the tray menu's own "Sync
    now" while the window's click is still in flight, and confirm the window reports "Skipped --
    already running" and leaves that message on screen (rather than the row silently reverting to
    the pre-click summary on the next 5s poll -- the skip/error branches deliberately do NOT call
    `poll()`, since a skipped pass never updates `LastSync` and a rebuilt row would otherwise show
    nothing changed). In the Render hooks section, click "Install" and
    confirm the row transitions to "up to date" without a tray restart, then click "Reveal" and
    confirm Explorer opens the correct Scripts folder -- confirm Reveal does NOT change the row's
    install-state pill (it never mutates `HookState`).
16. Tray "Open branchDAM" wiring (issue #211): with no window open, click the tray's own "Open
    branchDAM" item (the only "show me things" item left in the tray) -- confirm the native window opens within a
    couple seconds, showing live status. Click it again while the window is still open -- confirm
    Wails' `SingleInstanceLock` brings the existing window forward (focus/restore) rather than
    opening a second one; `launchUIBinary` itself has no "already running" check of its own, so
    this is entirely Wails' behavior to verify. Rename or delete `branchdam-agent-ui.exe` from
    `$INSTDIR` (simulating an install predating Track 3f, or a broken install) and click "Open
    branchDAM" again -- confirm the menu item's own title grows a "(failed: ...)" suffix naming the
    missing path, rather than doing nothing with no feedback at all.

**macOS (Apple Silicon):**

1. `LSUIElement=1` Dock suppression: launch `branchdam-agent.app` from `/Applications` -- confirm
   no Dock tile and no Cmd-Tab entry appear, both when opened normally (`open -a`) and via a
   LaunchAgent (`tray.startOnLogin: true`, which execs the bundle's inner binary rather than
   opening the bundle -- confirm AppKit's Dock-suppression still applies in that path too).
2. Gatekeeper/quarantine, the recommended `.dmg` path: download
   `branchdam-agent-<version>-darwin-arm64.dmg` via a browser (not `curl`), open it -- confirm the disk
   image mounts, `branchdam-agent.app` and an `Applications` symlink both appear in the window,
   and the icon renders correctly in both Finder (the DMG window) and the icon itself (not a
   generic document icon). Drag the app onto `Applications`, eject, and launch from
   `/Applications` -- confirm the ad-hoc signature downgrades the failure mode from the pre-#200
   "is damaged and can't be opened" dead end to the ordinary unidentified-developer prompt, and
   that right-click → Open clears it. Then, separately, launch `branchdam-agent.app` directly from
   the still-mounted (read-only) `.dmg` without dragging it out first -- confirm this hits either
   `internal/selfupdate.DetectLayout`'s `ErrTranslocated` path or `Apply`'s `checkWritable` probe
   failing with an actionable `ErrTargetNotWritable` message (see docs/platform-support.md's
   Gatekeeper/quarantine/translocation section for which is expected and why blanket-refusing
   every `/Volumes/...` path would be wrong). Also confirm `codesign -dv --verbose=4` and
   `codesign --verify --strict` both pass against the installed bundle.
4. Gatekeeper/quarantine, the manual `.tar.gz` path: extract via `tar` in Terminal (not Archive
   Utility) and launch from `~/Downloads` without moving it first -- confirm it either triggers App
   Translocation (`ErrTranslocated`, surfaced as a startup-error dialog, not a crash) or exhibits
   whatever the actual Gatekeeper prompt wording turns out to be. Then move it to `/Applications`
   and confirm translocation clears.
5. Startup-error dialog and settings dialogs: same two checks as Windows items 2-3 above, but
   confirm the `osascript`-backed dialog renders correctly when the bundle is launched by launchd
   (a LaunchAgent `RunAtLoad`), not just from Finder.
6. Full self-update cycle: same as Windows item 4 -- confirm go-selfupdate replaces only
   `branchdam-agent.app/Contents/MacOS/branchdam-agent` (never the bundle itself), `Info.plist`'s
   `CFBundleVersion` is rewritten to match, and the relaunch (`open -n -a`, not a bare `exec`)
   produces exactly one running tray process, not two. **New in #200:** also confirm
   `codesign --verify --strict` still passes against the bundle immediately after the update --
   `internal/selfupdate.Apply` re-signs it (`resignAppBundle` in `internal/selfupdate/resign.go`)
   right after the binary swap and `Info.plist` rewrite, deliberately best-effort (a failure there
   is logged via `slog.Warn`, not fatal -- the update itself has already fully succeeded by that
   point), so this is the one check nothing else in this checklist validates.
7. Rollback: same as Windows item 5 -- additionally confirm `Info.plist`'s `CFBundleVersion` is
   rewritten back to the rolled-back version, not left at the version being rolled back FROM, and
   (same as item 6 above) that `codesign --verify --strict` still passes afterward.
8. Tray-driven queue: same as Windows item 6.
9. Integrations menu (**superseded**, see Windows item 7): same as Windows item 7 -- confirm the `-kind file` picker renders correctly
   via `osascript`, including when the tray is launched by launchd rather than from Finder.
10. Timer-driven sync: same as Windows item 8.
11. Resolve hook install, admin-rights path (headless): `branchdam-agent resolve-hook -install` with
    no `-dir` override targets the per-user
    `~/Library/Application Support/Blackmagic Design/DaVinci Resolve/Fusion/Scripts/Utility/` path
    first (no admin rights needed) -- confirm that succeeds, then separately confirm the
    ADMIN-RIGHTS path by running
    `branchdam-agent resolve-hook -install -dir "/Library/Application Support/Blackmagic Design/DaVinci Resolve/Fusion/Scripts/Utility"`
    without `sudo` and confirming it fails with a permissions error (not a silent no-op), then with
    `sudo` and confirming it succeeds. Confirm Resolve picks up the script from whichever location it
    ends up in via Workspace ▸ Scripts ▸ Utility.
12. DaVinci Resolve hook menu (**superseded**, see Windows item 10): same as Windows item 10 -- additionally confirm "Reveal Scripts
    folder" opens the per-user path via `osascript`/Finder, including when the tray is launched by
    launchd rather than from Finder.
13. Native app UI status window: same as Windows item 11 -- additionally confirm the window has no
    Dock tile/Cmd-Tab entry suppression issue of its own (it is a normal windowed app, not
    `LSUIElement=1` like the tray) and that it opens with `Wails`' Cocoa/WebKit backend without
    needing anything beyond what a stock macOS install already has.
14. Native app UI settings form: same as Windows item 13 -- additionally confirm the "Browse…"
    folder/file pickers open Cocoa's native `NSOpenPanel`, not a broken or blank dialog.
15. Packaging: same as Windows item 14 -- confirm `branchdam-agent.app/Contents/MacOS/` contains
    both `branchdam-agent` and `branchdam-agent-ui` after installing from the `.dmg`, and that
    launching `branchdam-agent-ui` by full path (not via the bundle's own `Info.plist`) doesn't hit
    a Gatekeeper "damaged" dead end the way an unsigned bundle download used to -- this is the one
    genuinely open question this repo can't resolve without a real Mac (see the Native app UI
    section's "Packaging (Track 3f)" for why). Trigger a self-update and confirm both binaries in
    the bundle end up on the new version together.
16. Native app UI integrations/hooks actions: same as Windows item 15.
17. Tray "Open branchDAM" wiring: same as Windows item 16 -- additionally confirm launching the UI
    binary by its full `Contents/MacOS/branchdam-agent-ui` path (never via `open -a` or a Finder
    double-click, since it's not the bundle's `CFBundleExecutable`) doesn't hit a Gatekeeper
    "damaged" dead end the way an unsigned bundle download used to -- this is the same open
    question Track 3f's own Packaging item (15 above) already flags, now exercised through the
    tray's own click path instead of a manual `exec` from a terminal.

### M5 additions (epic #77, #78–#88)

The M5 work landed several new tray behaviors whose code paths are covered by
unit tests but whose rendering / OS-integration paths have never been exercised
on real hardware. Add these checks to the Windows and macOS lists above as
appropriate:

11. **Settings — M5 fields (#78, #79, #81), now in the Wails window (issue #211 moved these out of
    the tray's Advanced submenu):** with a config already in place, open the native window (item
    11 in the main Windows/macOS lists above) and edit "Card mount folders" and "Allowed extensions" in
    the Settings section -- both round-trip as a JSON array of strings (`SetStringSlice`), not the
    comma-separated dialog text the tray version used to. Confirm each saves and shows
    "Saving…"/"Saved" correctly. Separately, the autoImportPaths list-editing dialog is UNCHANGED
    by #211 (it was never part of `settingsmenu.go` -- it's reached via the card-detection
    confirmation flow's "Always auto-import", `trayIngestGate`, still a zenity dialog): trigger a
    card detection with the dialog path, click "Skip this time" -- confirm a re-insert re-shows the
    dialog; click "Always auto-import" -- confirm the volume is now in the allow-list and re-insert
    bypasses the dialog.
12. **Settings — M5 checkboxes (#81, #83, #84, #87), now in the Wails window:** open the native
    window and toggle "Require DCIM folder" (insert a USB stick with no DCIM folder -- confirm not
    detected; toggle it while a detected card is still ingesting -- confirm that ingest runs to the
    end and the field says it applies when the ingest finishes), "Auto-eject after successful ingest" (insert a card -- confirm a successful ingest
    unmounts/ejects the volume and surfaces an OS notification; induce an ingest error -- confirm
    the card is NOT ejected on partial ingest), and "Pause upload on metered connection" (toggle
    on, then on a real hotspot/iPhone-tethered network confirm queue drain is skipped and the local
    edit copy still proceeds) -- confirm each saves from the window and takes live effect with no
    tray restart (all three already flow through `Runner.Reconfigure`'s existing hot-reload path,
    unaffected by issue #211's `confirmDestructive`-specific fix). "Pause ingest" is unrelated and
    unmoved -- it's a session-only, top-level tray item (never in the Advanced submenu, not
    persisted; the window's Storage & ingest "Pause"/"Resume" button drives the same session-only
    gate, see item 16): toggle it on, insert a card -- confirm no ingest
    starts AND no dialog appears; toggle off, confirm the card inserted while paused (still
    mounted) is now offered through the same dialog / allow-list, without a re-insert, and that
    a card already handled before the pause is not offered again).
13. **Live ingest progress in tooltip + Wails window (#85, #427):** insert a card,
    open the tray menu -- confirm the tooltip updates within one tick with
    the overall progress line rendered by `FormatIngestProgress` (`x/y files`,
    bytes done / total, percentage, speed, ETA, placed before the filename) and
    the tray menu status line shows `x/y files`; the Wails window renders
    `ProgressEvent` (including `phase`) under the busy-card header. Confirm the
    tooltip clears (reverts to the default "branchDAM agent" string) within
    one tick of ingest completion. With "Pause upload on metered connection" on and a metered
    network, the tooltip carries an "upload paused (metered connection)" suffix rather than
    replacing the live text; "Pause ingest" and an incomplete config show their own tooltips.
14. **Content dedup (#88):** ingest a card. Then re-insert the same
    card. Confirm the second ingest reports every file as
    `duplicate: already in library as node X` (only for nodes in a Tier-3
    location; a card registered offline and not yet archived is kept and
    registered again), leaves no new file under
    `archiveRoot` or `localEditRoot` (each copy is written once, while
    hashing, and removed when the server confirms the duplicate), and
    submits no `EVENT_NODE_CREATED`. A copy that could not be removed is
    named in the skip reason ("... was left behind ... -- delete it by
    hand"), never reported as a clean duplicate. The card is read once per file. Then
    disconnect from the server (simulate offline: pull the network cable /
    disable Wi-Fi), re-insert the card -- confirm the check times out
    within 5s (`PreflightTimeoutSecs`), the ingest proceeds normally, and
    the server-side dedup fires on the next `PostNodeCreated` once
    connectivity is restored. Against a server older than the fast-hash
    pre-screen (branchDAM #538), the first file logs "server rejected the
    fast-hash pre-screen" and dedup still works via the full-hash lookup.
15. **Safe eject after verified ingest (#87):** with `autoEject: true` set,
    insert a camera card -- confirm the volume unmounts/ejects after the
    verified ingest completes and an OS notification appears. Only a
    detected card volume that is itself a mount point is ever ejected (point
    `cardRoots` at an ordinary folder and copy a subfolder into it: it is
    imported but the disk holding it stays mounted): "Ingest now", "Import from
    folder…" and `POST /api/actions/ingest` never eject, and neither does
    an ingest that deferred an upload on a metered connection without queueing it (no
    queue -- `offline.queueEnabled: false` -- or the queue insert failed -- a queued deferral is reported as queued
    and may eject, see docs/offline-queue.md). On Windows
    specifically, with no `cardRoots` configured, insert an SD card --
    confirm it is detected as its drive letter (`E:\`); confirm a USB SSD
    or a mapped NAS drive is never detected; confirm the eject runs lock,
    dismount, media-removal and eject (`DeviceIoControl`) cleanly and the
    card disappears from Explorer with no "device in use" dialog; then open
    a file on the card in another program before the ingest finishes and
    confirm the eject fails after ~10s with a "file on the card is probably
    still open" error and the card stays mounted. Also run a verify against
    an SMB share and confirm it reports `unbuffered` or, where the
    redirector refuses `FILE_FLAG_NO_BUFFERING`, `buffered_floor` -- never
    a hard failure. On macOS, confirm `diskutil unmountDisk` reports `Volume X
    on diskY unmounted` and the card disappears from Finder. On Linux,
    confirm the udisks2 path runs (`udisksctl unmount -b <dev>` then
    `udisksctl power-off -b <dev>`, with the device resolved from
    `/proc/mounts` -- no direct udev interaction), visible in
    `%XDG_STATE_HOME%/branchdam-agent/agent.log`, and the card's mount point
    is gone from `mount`.
16. **Window actions (audit A12):** in the window's Storage & ingest page, with a card mounted:
    "Ingest now" starts the ingest (the busy line and progress appear within one poll) and
    "Ingest now" / "Import from folder…" are disabled while it runs; "Cancel ingest" shows
    "stopping after the current file", the ingest ends with the last file fully copied and
    registered (check the server), the summary reads "Canceled", and the card is NOT ejected even
    with `autoEject: true`; ingesting the card again skips what was already done and finishes it.
    "Pause" greys out "Ingest now" and holds card insertions instead of ingesting them; "Resume"
    restores "Ingest now" and offers any card inserted while paused that is still mounted (item 12),
    and the tray menu's own pause item tracks the window. With the queue on and a row forced to
    FAILED (e.g. a conflicting file at its archive path), the Queue section lists it with its
    error; fix the cause, click "Retry", then "Drain now" -- the row clears. With
    `tray.confirmDestructive` on, "Drain now", "Prune now" and "Roll back to vX" each ask first.
    After an update, "Roll back to vX" (disabled while an ingest runs) restores the previous
    version and the tray restarts on it; the log says "rolled back to", not "updated to".

All M5 items above are also pinned by tests that run on Linux CI --
`internal/ingest/offline_test.go::TestIngestFileOfflineDedupTimeout` for
#88's offline timeout fall-open, `internal/tray/tray_test.go::TestAutoEject*`
for #87, `internal/tray/tray_test.go::TestTriggerIngestSkipsWhenPaused` (1893),
`TestTriggerDrainSkipsWhenPaused` (1915), and `TestTriggerDrainPauseOnMetered`
(1943) for #83 / #84's gate logic, `internal/ingest/progress_test.go::Test*Progress`
for #85, and the unit tests called out in AGENTS.md invariants #15–#17 for
the rest (added in PR-B #165). What this checklist adds is the real-OS-integration
half that no test on Linux CI can substitute for.
