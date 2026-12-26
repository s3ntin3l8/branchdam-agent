<p align="center">
  <img src="docs/img/logo.svg" alt="branchdam-agent logo" width="64" height="64">
</p>

# branchdam-agent

The workstation companion agent for [branchDAM](https://github.com/s3ntin3l8/branchdam) — a cross-platform desktop application and CLI that handles SD card media ingestion, dual-copy verified storage writes, offline queueing, and catalog synchronization.

---

## Core Capabilities

- **Bit-for-Bit Verified Ingest**: Dual-write engine reads camera SD cards once and streams simultaneously to your NAS archive (Tier 3) and fast local NVMe edit drive (Tier 1), computing BLAKE3-256 and xxHash64 checksums in flight. Flushes and performs cache-busting unbuffered re-reads (`O_DIRECT` / `F_NOCACHE`) to guarantee data integrity.
- **Direct HTTP Streaming Ingest**: Stream media straight to branchDAM's Master Archive over `POST /api/v1/agent/upload` without requiring local SMB or NFS share mounts. Naming templates are synchronized dynamically via server handshake (`POST /api/v1/agent/handshake`) with 100% path parity across local edit scratch and remote archive.
- **Offline Field Ingest**: Ingest media on the go without network access to your NAS or server. Events and local files are safely recorded in a local SQLite queue (`queue.db`), then automatically copied to the archive and rebased upon reconnecting to your LAN.
- **System Tray & GUI (Windows & macOS)**: Lightweight menu bar / system tray companion providing auto card-detection, real-time queue status, and a native Settings UI for paths and server credentials.
- **Catalog & NLE Synchronization**:
  - **Skylum Luminar Neo**: `luminar-sync` reads a local `.luminarneo` catalog and infers derived-file->source links from filename convention.
  - **Apple Photos (macOS)**: `applephotos-sync` reads the Photos library read-only and links each edited photo's full-size render to its original, and each Live Photo's video half to its still (`-live-photos`, default on), all resolved by BLAKE3 through `check-content` (needs Full Disk Access).
  - **XMP sidecars**: sends the ratings, flags, colour labels and edit state in `.xmp` sidecars under the local edit folder (`integrations.xmp.enabled`, on by default; sidecars are only read).
  - **DaVinci Resolve**: Post-render Python hook (`hooks/resolve/`) writes `.dam.json` sidecars for confidence-1.00 timeline-to-export lineage.
  - **Local Mirror Pruning**: `prune` safely reclaims local edit scratch space once branchDAM confirms the master archive copy is hash-verified.
  - **30-Day Trash Buffer Lifecycle**: Deleted assets (`EVENT_NODE_DELETED`) are safely isolated in branchDAM's `.trash/` buffer on the server, purging Immich galleries immediately while preserving master files for 30 days.

---

## Architecture & Wire Protocol

The agent communicates with the branchDAM server via its `/api/v1/agent/*` REST API contract with static `X-API-Key` authentication. See:
- [`docs/offline-queue.md`](docs/offline-queue.md) — Offline queue state machine and crash safety.
- [`docs/platform-support.md`](docs/platform-support.md) — OS support matrix and tray details.
- [`docs/luminar-catalog.md`](docs/luminar-catalog.md) — Luminar Neo catalog extraction.
- [`docs/xmp-sidecars.md`](docs/xmp-sidecars.md) — ratings and flags from `.xmp` sidecars.
- [`docs/apple-photos-library.md`](docs/apple-photos-library.md) — Apple Photos library reader (edit -> original and Live Photo video -> still lineage).
- [branchDAM Agent Protocol](https://github.com/s3ntin3l8/branchdam/blob/main/docs/agent-api.md) — Wire contract and REST DTO specifications.

---

## Features & Subcommands

- `internal/branchdam/` -- the REST client for branchDAM's agent-server contract
  (`hello`/`handshake`/`events`/`rebase`), with DTOs hand-synced to branchDAM's own
  `internal/agent/types.go` and `internal/httpapi/routes.go`, checked by a contract test against a
  pinned copy of the server's own fixtures (`internal/branchdam/contract_conformance_test.go`,
  `testdata/contract/`; refresh with `make contract-sync BRANCHDAM=<branchdam checkout>`), plus
  client-only wire checks the fixtures cannot express (unset-optional omission, request shapes the
  server has no fixture for) in `internal/branchdam/conformance_test.go`.
- `internal/hashing/`, `internal/naming/`, `internal/phash/` -- ports of the three pieces of
  branchDAM server logic an agent-ingested file must reproduce exactly to stay consistent with a
  normal server-side scan (`FastHash`'s sampled-window algorithm, `naming.Stem`'s filename
  normalization, and `ExtractPHash`'s decode-then-exiftool-fallback call sequence), each with
  golden-vector tests generated from branchDAM's real implementation.
- `cmd/branchdam-agent/` -- a `preflight` subcommand: checks the configured branchDAM server is
  reachable and returns its version, checks `exiftool` on `PATH`, and prints the configured
  workstation-path -> container-path mappings.
- `internal/ingest/` -- the SD-card ingest core: poll-based card detection, one-read/two-write
  dual-copy writer, a cache-defeating verified re-read (`fsync`+close+reopen floor,
  unbuffered/`O_DIRECT` where the platform supports it), verify-failure cleanup of partial files,
  collision resolution with auto-suffixing (`_2`, `_3`) and identical-content skip, DJI `.srt`
  telemetry parsing for the video's own GPS fields, and metadata extraction at promoted-column
  parity with a server-side scan. No UI imports -- the headless `ingest -card <path>` subcommand and
  the `tray` subcommand below both drive it, neither duplicates it.
- `internal/queue/`, `internal/ingest`'s `IngestCardOffline`/`Drain` -- the offline queue
  (`ingest -offline`, `queue-drain`): every intended event persisted to `queue.db`
  (`modernc.org/sqlite`) before any network call, so a workstation with no route to the NAS can
  still ingest a card, then finish the archive copy and `POST /api/v1/agent/rebase` once
  reconnected -- see [`docs/offline-queue.md`](docs/offline-queue.md) for the full state machine,
  the copy-before-rebase ordering guarantee, and the server-side prerequisite this depends on.
- Scratch telemetry: the tray posts `POST /api/v1/agent/telemetry` shortly after startup and
  every 15 minutes -- `ingest.localEditRoot`'s volume capacity (total/free/used) and the last
  prune pass's reclaimed bytes, duration and pruned-mirror count -- for branchDAM's Storage
  Health card. Skipped while the tray is paused or not fully configured; a failed send is logged
  and the next tick sends a fresh snapshot. "Pause upload on metered connection" does not gate
  it (it gates uploads only, like the server probe): the snapshot is a few hundred bytes. The
  capacity comes from the cached reading the status page uses, so a hung `statfs` on an
  unreachable share never stalls the pass. The startup pass waits up to 5 seconds for the first
  reading, so it carries capacity whenever `statfs` answers promptly; if it doesn't, that pass
  sends zero capacity, which the server treats as no verdict. The mirror/render-cache/proxy breakdown
  fields are sent as zero (the agent does not size them).
- A `prune` subcommand -- not the same thing as real Tier-1 NLE scratch pruning, which stays
  architecturally blocked (see `internal/config.PruneConfig`'s doc comment and
  [`docs/platform-support.md`](docs/platform-support.md#known-gaps)): deletes an
  offline-ingested file's `ingest.localEditRoot` mirror once
  `POST /api/v1/agent/node-status` (branchDAM's first agent-reachable read endpoint) confirms the
  Tier-3 archive copy is live and hash-verified, and the `fullHash` (or, after a server rewrite, `ingestFullHash`) it returns equals the hash the
  agent recorded for the file at ingest (which proves the server's record still matches the
  agent's; that the archived bytes do rests on the server's own verification). A server that returns neither `fullHash` nor `ingestFullHash` (older than
  branchDAM #538) gets nothing pruned; the report counts those files as `no-server-hash`. Only
  ever considers `queue.db` rows -- a plain online `ingest` has no durable local-path ledger to
  prune against. Two further safety checks run before any deletion: a symlink-aware containment
  check against `LocalEditRoot`, and a size/mtime re-stat against what was recorded at ingest
  time.
- `internal/luminar/`, `internal/nodeindex/` -- a `luminar-sync` subcommand: reads a Luminar Neo
  catalog read-only (`?mode=ro`, never `?immutable=1`; row extraction verified against a real
  catalog, `db_version 155`), infers edit->source pairs from filename convention -- the catalog
  itself stores no relational lineage to read directly -- and emits `EVENT_EDGE_ATTACHED` at
  `tier: 2, confidence: 0.89` for each pair it can resolve to known `nodeUuid`s. See
  [`docs/luminar-catalog.md`](docs/luminar-catalog.md) for the verification record, the
  zero-false-positive pairing measurement, and how to correct the query or the suffix heuristic
  against a different catalog.
- `internal/tray/`, `internal/autostart/`, `internal/selfupdate/`, `internal/appbundle/` -- the
  tray shell: a `fyne.io/systray` icon/menu (windows/darwin only) plus an embedded `net/http`
  status server (`/`, `/status`, `/status.json` -- plain JSON, no browsable page; see the Wails
  window below for the settings/status UI) reporting watch directories, scratch-directory info,
  and queue status; login-item
  registration (off by default); `go-selfupdate` wiring (update *checks* on by default -- a
  read-only GitHub API call, `selfUpdate.enabled: false` opts out -- but *applying* one is
  always a separate explicit action) that notifies of an update and, on a menu click (or
  headless via the `update` subcommand), checksum-verifies, downloads, and applies it, then
  restarts the tray -- see
  [`docs/platform-support.md`](docs/platform-support.md) for the per-platform details and known
  gaps (including the queue-status stub). `internal/appbundle` assembles the macOS `.app`
  bundle both the release pipeline (`tools/mkbundle`) and self-update's `Info.plist` rewrite
  share.

## Install

Download the archive for your platform from the
[latest release](https://github.com/s3ntin3l8/branchdam-agent/releases/latest) and verify it
against the release's `SHA256SUMS.txt`. Every asset's filename embeds the release version (e.g.
`branchdam-agent-v1.9.0-windows-amd64.zip`), so downloads from different releases never collide in
`~/Downloads`; `SHA256SUMS.txt` keeps this one fixed, unversioned name across every release, since
self-update matches it by exact filename, not by pattern:

| Platform | Asset | Contains |
|---|---|---|
| Linux (amd64) | `branchdam-agent-<version>-linux-amd64.tar.gz` | `branchdam-agent` -- headless subcommands only, no tray |
| Windows (amd64) | `branchdam-agent-<version>-setup.exe` | **Recommended.** NSIS installer: extracts binaries, creates shortcuts, writes starter config, adds to Start Menu and Add/Remove Programs |
| Windows (amd64) | `branchdam-agent-<version>-windows-amd64.zip` | Self-update's own download payload (and a manual-extract fallback): `branchdam-agent.exe` (console, for CLI use) + `branchdam-agent-tray.exe` (no console, for the tray/login-item launch path). Not the recommended way to install -- use the installer above. |
| macOS (Apple Silicon) | `branchdam-agent-<version>-darwin-arm64.dmg` | **Recommended.** `branchdam-agent.app` (includes the tray) in a disk image with an `Applications` shortcut for drag-to-install -- see Manual Installation below |
| macOS (Apple Silicon) | `branchdam-agent-<version>-darwin-arm64.tar.gz` | Self-update's own download payload. Not the recommended way to install -- use the `.dmg` above. |

### Windows Installer (Recommended)

`branchdam-agent-<version>-setup.exe` is the supported way to install on Windows -- the
`branchdam-agent-<version>-windows-amd64.zip` on the same release is what self-update itself
downloads, not a recommended manual-install path.

1. Download `branchdam-agent-<version>-setup.exe` from the latest release
2. Run the installer - it will:
   - Extract binaries to `%LOCALAPPDATA%\Programs\branchDAM\`
   - Create Start Menu shortcuts
   - Write a starter config with your computer name as the agent ID
   - Add the agent to Add/Remove Programs, with a real version number
3. On finish, check "Launch branchDAM Agent" to start the tray
4. The tray starts in **"not configured" mode** (gray icon) - click "Open branchDAM" in the tray
   menu to open the native window and configure:
   - Set your server URL, API key, and agent ID
   - Under Storage, set the working copy folder and pick the **Archive method**: "Upload to
     server" (the default) needs nothing else; "Copy to a mounted NAS folder" also needs the
     archive folder and its path mappings (workstation path → server container path)
   - Set card detection roots and other preferences

The installer does not collect any configuration at install time (except the default agent ID) - all settings are configured through the native branchDAM window after installation.

> **Note:** Uninstalling via Add/Remove Programs preserves `%APPDATA%\branchdam-agent\config.yaml`. The installer also preserves it on upgrade (`IfFileExists` guard). Uninstall-then-reinstall keeps your settings. If branchDAM Agent is currently running, installing or uninstalling over it prompts you to quit it (right-click the tray icon → Quit) and retry, rather than silently failing to update the files or leaving the install directory behind.

### macOS Installation (Recommended)

1. Download `branchdam-agent-<version>-darwin-arm64.dmg` from the latest release and open it
2. Drag `branchdam-agent.app` onto the `Applications` shortcut in the same window
3. Eject the disk image, then launch branchDAM Agent from `/Applications`
4. The bundle is ad-hoc signed (not notarized), so first launch shows macOS's ordinary
   unidentified-developer warning, not a "damaged" error -- right-click the app and choose
   **Open** to get past it. See
   [`docs/platform-support.md`](docs/platform-support.md#ad-hoc-signing-not-notarization) for
   what ad-hoc signing does and doesn't cover.

Self-update needs a per-user install location to have write access
(`~/Applications`, not `/Applications`) -- see
[`docs/platform-support.md`](docs/platform-support.md#self-update).

### Manual Installation

```sh
tar -xzf branchdam-agent-<version>-<platform>.tar.gz    # linux/darwin/macOS
sha256sum -c SHA256SUMS.txt                              # verify
```

On Linux and for scripted/headless installs, extract the `.tar.gz` directly. On macOS, prefer
the `.dmg` above -- the `.tar.gz` is what self-update itself downloads, not the recommended
manual-install path. Extracting it with `tar` in a terminal (rather than a browser download +
Archive Utility) avoids macOS's quarantine attribute and the App Translocation it can trigger --
see [`docs/platform-support.md`](docs/platform-support.md#macos-app-bundle). **On macOS, move
`branchdam-agent.app` to `/Applications` or `~/Applications`** before first launch; self-update
additionally requires a per-user install location (`~/Applications`, or
`%LOCALAPPDATA%\Programs\branchDAM\` on Windows) since it writes its own replacement binary --
see [`docs/platform-support.md`](docs/platform-support.md#self-update).

Binaries are unsigned on Windows and Linux, and only ad-hoc signed (not notarized) on macOS --
see "Releases" below. See
[`docs/platform-support.md`](docs/platform-support.md) for the full support matrix, including
why Windows ships two `.exe`s and what's not yet implemented per platform.

The macOS app and the Windows installer include a pinned ExifTool (see
[Third-party software](#third-party-software)), which the agent uses by default. Set
`ingest.exiftoolPath` to use your own copy instead; that setting wins over the bundled one. Self-update refreshes the bundled ExifTool on Windows and
macOS. Without
a bundled copy (the Linux tarball, or a macOS machine without `/usr/bin/perl`) the agent searches
`PATH`, then `/opt/homebrew/bin/exiftool` and `/usr/local/bin/exiftool`. Without ExifTool,
ingestion continues with reduced metadata and RAW-preview perceptual hashing support.

## Quick Start

### 1. Development setup

```sh
make install-hooks   # set up pre-commit + pre-push hooks
```

### 2. Build from source

```sh
make build           # compile all packages
make test            # run tests with race detection
```

### 3. Run preflight against a branchDAM server

```sh
cp config.example.yaml config.yaml
# edit config.yaml: server.baseUrl, server.apiKey (>= 32 chars), agentId, pathMappings
go run ./cmd/branchdam-agent preflight -config config.yaml
```

### Ask an assistant about the local queue

`branchdam-agent mcp` speaks MCP over stdio. Read tools are
`queue_summary`, `list_failed`, `lookup_queue_row`, `agent_config` (the
API key is redacted; an unexpanded `${VAR}` stays as the placeholder),
and `preflight`. Action tools (`tray_status`, `start_ingest`,
`cancel_ingest`, `drain_now`, `retry_failed`, `set_paused`) drive the
tray through its loopback API only; they do nothing in-process, and on
Linux they report that the tray is not supported. File names and paths
in the results are untrusted data. `start_ingest` accepts a detected card
or a folder at or below an absolute `ingest.autoImportPaths` entry; import anything
else from the window. The server opens `queue.db` read-only
and does not run migrations.

```sh
claude mcp add branchdam-agent -- branchdam-agent mcp
```

Pass `-config` when the file is not in the default location:

```sh
claude mcp add branchdam-agent -- branchdam-agent mcp -config config.yaml
```

Or skip hand-copying the example: `branchdam-agent init` writes a starter config with empty
required fields (not `config.example.yaml`'s `${VAR}` placeholders, which would immediately trip
`preflight`'s validation) to the same default location described below, and prints what to edit
next. The one placeholder it can write is `${USER}`, in the Linux `ingest.cardRoots` default, only
when `USER` is set; `config.Load` expands it while `USER` stays set. Refuses to overwrite an
existing file unless `-force` is passed.

Every example below passes `-config` explicitly, which always takes precedence. Omitting it
entirely also works: every subcommand then falls back to `./config.yaml` if one exists in the
current directory, else the per-user config directory (`~/.config/branchdam-agent/config.yaml` on
Linux, `~/Library/Application Support/branchdam-agent/config.yaml` on macOS,
`%AppData%\branchdam-agent\config.yaml` on Windows) -- so a config placed there is found
automatically without a flag on every invocation.

### 4. Ingest an SD card, including direct HTTP streaming and offline

```sh
# Uses ingest.uploadStream: upload mode (the default, no SMB/NFS mount required) uploads each
# verified local copy to the server; NAS mode (uploadStream: false) dual-writes to the mounted
# archiveRoot and posts EVENT_NODE_CREATED. With the key absent, a config that sets archiveRoot
# keeps NAS mode and any other config uploads.
go run ./cmd/branchdam-agent ingest -config config.yaml -card /media/$USER/UNTITLED

# Force upload mode for this run, whatever config.yaml says.
go run ./cmd/branchdam-agent ingest -config config.yaml -card /media/$USER/UNTITLED -upload

# Offline (no route to the NAS/server): local copy only, everything else queued.
go run ./cmd/branchdam-agent ingest -config config.yaml -card /media/$USER/UNTITLED -offline

# On reconnect: submit queued events, copy archive bytes, rebase to Tier-3.
go run ./cmd/branchdam-agent queue-drain -config config.yaml
# Or keep draining until connectivity returns:
go run ./cmd/branchdam-agent queue-drain -config config.yaml -watch
# After fixing whatever a permanently failed archive copy or rebase reported
# (archive_copy_last_error / rebase_last_error in queue.db),
# put those rows back to pending and drain again:
go run ./cmd/branchdam-agent queue-drain -config config.yaml -retry-failed
```

`ingest` has no overall time limit by default, so a large card runs until it is done; Ctrl-C stops
it, and each server request keeps its own limits. A script that needs a bound can set one with
`-timeout` (for example `-timeout 2h`). When that limit expires the run is cut off with files
possibly still only on the card: run it again to finish.

Folder and card imports skip two kinds of file unconditionally, before
`ingest.allowedExtensions` (an empty list still ingests everything else):

- **OS metadata:** `Thumbs.db`, `System Volume Information`, `$RECYCLE.BIN`,
  and any dotfile or dot-directory (`.DS_Store`, `._IMG_0001.ARW`, `.Trashes`).
- **Editing-app caches** that branchDAM does not read: ON1 Photo RAW `.on1`
  sidecars and per-folder `.on1` data folders, Lightroom `*.lrdata` folders
  (`Previews.lrdata`, `Smart Previews.lrdata`), and Capture One `CaptureOne`
  folders. Edit sidecars the agent does use (`.xmp`, `.dop`, `.pp3`, `.cos`)
  are still imported.

A skipped file is reported as skipped with that reason. It is not uploaded,
not counted as importable, and not queued.

### Upload a folder in place (no local copy)

A camera card gets wiped, so upload mode copies each file into `ingest.localEditRoot` first. A
folder that already lives where you want it (photos you organised by hand, or a folder Luminar Neo
has catalogued, whose edits would lose their links if it moved) needs no such copy. Choose **in
place** per import and the files are uploaded from where they are:

```sh
go run ./cmd/branchdam-agent ingest -config config.yaml -card ~/Pictures/Shoot -in-place
```

In the tray, "Import from folder…" asks after you pick the folder: *Copy into scratch and upload*
(the default) or *Upload in place (keep files where they are)*; the window's "Import from
folder…" asks the same. Neither offers it in NAS mode, and detected cards always copy.

- Each file is hashed where it sits and looked up with `check-content`; a file the server already
  holds is not sent. The rest are uploaded from the source itself (single request or tus, by
  `ingest.resumableUploadMinBytes`) with `X-Blake3-Hash`. If a file's size or mtime changed by the
  end of its upload, that file fails and the others carry on.
- Nothing is created, renamed or removed under `ingest.localEditRoot`, and the source files and
  their folder are never modified. A folder inside `localEditRoot` is allowed.
- **Not queued.** The source is not a verified copy the agent owns, so a file held back by an
  unreachable or full server, or a metered connection with `pauseUploadOnMetered`, is reported
  *not uploaded* and nothing is written to `queue.db`. Run the same import again later: only the
  files the server does not hold yet are sent.
- `prune` never touches in-place files: it only acts on `queue.db` rows, and in place writes none.
- `-in-place` is upload mode only: `ingest -in-place` exits 2 in NAS mode or with `-offline`.

`-offline` is NAS mode's offline ingest. It requires `offline.tier0ContainerRoot`,
`ingest.archiveRoot` and `pathMappings` in `config.yaml` (see `config.example.yaml`) and the offline
queue, which is on by default (`offline.queueDbPath` only moves it). branchDAM must also have a
matching `TIER0_LOCAL_STAGING` storage location configured -- see [`docs/offline-queue.md`](docs/offline-queue.md) before relying on this
against a real deployment.

### 5. Sync a Luminar catalog

```sh
# Dry run first -- resolves and logs what would be emitted, never posts an edge:
go run ./cmd/branchdam-agent luminar-sync -catalog /path/to/catalog.luminarneo -dry-run

# Confirm a real catalog's schema still matches the built-in query (see docs/luminar-catalog.md
# for the verification record before trusting it against a different Luminar Neo version):
go run ./cmd/branchdam-agent luminar-sync -catalog /path/to/catalog.luminarneo -dump-schema

go run ./cmd/branchdam-agent luminar-sync -config config.yaml -catalog /path/to/catalog.luminarneo
```

No node index file is needed: `luminar-sync` and the tray resolve files from the import queue
(`queue.db`), then BLAKE3 content hashing via `check-content`. A dry run with no server config
can't hash-resolve and prints a one-line note that it skipped that step. `-node-index` /
`integrations.nodeIndexPath` (a JSON file of path to `nodeUuid`) is deprecated but still read as an
optional fallback between the two. See [`internal/nodeindex`](internal/nodeindex/nodeindex.go)'s
doc comment and [`docs/luminar-catalog.md`](docs/luminar-catalog.md).

**Config fallback.** `-catalog` and `-node-index` fall back to `integrations.luminar.catalogPath`
and `integrations.nodeIndexPath` in config when the flag isn't passed at all, so a config the tray
also uses works for the CLI too -- an explicit flag always wins. `-dry-run` gets
**no** config fallback, deliberately: `integrations.luminar.dryRun` defaults to `true` even when
`config.yaml` has no `integrations:` block at all, so falling back would silently turn every
already-scripted `luminar-sync -catalog X -node-index Y` invocation (cron, CI, ...) into a no-op
that still exits 0. `-dry-run` has always meant "preview, don't post edges" here, and
omitting it has always meant "do it" -- that stays true regardless of config. The config key
governs only the tray's own syncs (timer-driven and "Sync now"). `-query-file`/`-derivative-suffixes`
are also CLI-only, on purpose -- see [`docs/luminar-catalog.md`](docs/luminar-catalog.md).

### 5a. Link Apple Photos edits to their originals and Live Photo halves (macOS)

```sh
# Grant Full Disk Access to the process running the agent first (see docs/apple-photos-library.md).
# Dry run -- hashes and resolves both ends through check-content, emits nothing (still needs server config):
go run ./cmd/branchdam-agent applephotos-sync -config config.yaml -dry-run

# Confirm a real library's schema still matches the built-in query on another macOS version:
go run ./cmd/branchdam-agent applephotos-sync -dump-schema

# -library defaults to ~/Pictures/Photos Library.photoslibrary:
go run ./cmd/branchdam-agent applephotos-sync -config config.yaml -library "/path/to/Photos Library.photoslibrary"

# Live Photo pairing (video half DERIVED_FROM its still) runs in the same pass; skip it with:
go run ./cmd/branchdam-agent applephotos-sync -config config.yaml -live-photos=false
```

### 6. Prune already-archived local-edit mirrors

```sh
# Preview only -- never deletes anything:
go run ./cmd/branchdam-agent prune -config config.yaml -dry-run

go run ./cmd/branchdam-agent prune -config config.yaml
# Or keep pruning periodically:
go run ./cmd/branchdam-agent prune -config config.yaml -watch
```

Requires `prune.enabled: true` in `config.yaml` (defaults to false -- opt-in, on purpose), the
offline queue (on by default) and the same `ingest.localEditRoot` used by `-offline` ingest and
`queue-drain` above. Only files ingested via `ingest -offline` are ever candidates; a plain
online `ingest` run has nothing for this to check against.

### Release local copies

```sh
# Show what would go from a folder and what stays; then release it (asks first).
go run ./cmd/branchdam-agent release -config config.yaml -dry-run /path/to/localEditRoot/2025
go run ./cmd/branchdam-agent release -config config.yaml /path/to/localEditRoot/2025
```

Removes local copies the server holds, without telling the server anything was deleted. The
window has the same under **Free up space**. See
[`docs/release-local-copies.md`](docs/release-local-copies.md).

### Edit inbox folder

Set `ingest.editInboxFolder` (Settings window -> Storage -> **Edit inbox folder**) to the folder your
editors export finished files into. While the tray runs, it uploads each file there, subfolders included,
to the server's inbox, which files edits next to their originals and films under `finals/`. This covers
`.dam.json` manifests; hidden and temporary files are skipped.

- A file is sent once its size and mtime are the same in two checks, 10 seconds apart. Saving it again
  sends the new content; an unchanged file is never sent twice (remembered in `queue.db`).
- While the server is unreachable, paused or on a held metered link, files wait and are sent later,
  also after a restart.
- Nothing in the folder is ever deleted, moved or changed.
- Files the server holds are listed with the reason in the branchDAM window, and both the window and the
  tray menu open the server's inbox page, where you choose the original.

### 6a. Re-sort local scratch copies to match the server's paths

In upload mode a local copy under `ingest.localEditRoot` takes its folder from the server's
`relativePath` once, at upload time. If you later change `ingest.namingTemplate`, or the server
moves files (the admin "archive re-path", or a changed capture time), the local layout drifts from
the server's. `resort` moves the local copies to where the server holds them now. It is manual and
has two steps, so you see what will move first:

```sh
# 1. Plan (read-only). -root is ingest.localEditRoot or a folder inside it.
go run ./cmd/branchdam-agent resort -config config.yaml -root /path/to/localEditRoot

# 2. Apply the plan it printed.
go run ./cmd/branchdam-agent resort -config config.yaml -apply /path/to/resort-plan-<timestamp>.json
```

The plan identifies each file by its BLAKE3 hash through the server's `check-content` lookup, so
it needs no `queue.db` record. It is written as `resort-plan-<timestamp>.json` next to
`config.yaml`, with every file's `from`, `to`, `status`, `reason`, `size`, `mtime` and `blake3`,
and the counts. A file is moved only when the server has it live (`ACTIVE` or `HIDDEN`) at a
different, safe path. Everything else stays where it is and gets a status: `not-on-server`,
`trashed-on-server`, `already-in-place`, `unsafe-path`, `target-exists` (a different file already
sits there) or `duplicate` (an identical file already sits there, or the same content appears
twice and only the first is moved). Hidden files, the agent's temporary files, symlinks, and the
copies of uploads still waiting in `queue.db` are skipped. If any `check-content` call fails
(offline, rejected key, rate limit), the plan ends with an error and no plan file is written.

Applying re-checks each file's size and modification time against the plan (a changed file is
skipped as `changed`), creates the target folders without following symlinks, and moves with an
exclusive hard-link-then-unlink (on a filesystem without hard links, such as exFAT or some network
shares, it checks the target and then renames, so a file another program creates at the target in
that instant could be overwritten): nothing is otherwise overwritten, nothing is copied across volumes (a move to another
volume is reported as `cross-device` and skipped), and the only deletions are folders the moves
left empty, inside the folder you chose and never `localEditRoot` itself. A
`resort-result-<timestamp>.json` is written beside the plan. A `-root` outside `localEditRoot`
(after symlinks) is refused with exit code 2.

In the tray, **Re-sort scratch to match server…** does the same: it asks for a folder (starting at
`localEditRoot`), plans in the background, then asks "N files to move, M left as they are (...)"
with **Move**, **Show plan** (reveals the JSON in Finder or Explorer) and **Cancel**. It takes the
same gate as ingest, prune and updates, so it never runs at the same time as one of them.

> **Warning:** moving local copies breaks editors and catalogs (Luminar, DaVinci Resolve, and so
> on) that point at the old local paths. Re-sort before you open or relink those projects, or
> relink them afterwards. The agent does not rewrite editor catalogs.

### 7. Run the tray shell

```sh
go run ./cmd/branchdam-agent tray -config config.yaml
```

Starts the tray icon (windows/darwin) plus an embedded JSON status endpoint (default
`http://127.0.0.1:38080/`, loopback-only -- see `tray.statusAddr` in `config.example.yaml`)
reporting configured watch directories, the local scratch directory, queue status, each catalog
integration's config/last-sync state, and the DaVinci Resolve render hook's installed state -- see
"Open branchDAM" below for the actual settings/status UI. The
tray menu's "Ingest now" and its automatic card-insertion trigger both call the same
`internal/ingest.Engine.IngestCard` the headless `ingest` subcommand uses. "Ingest now" ingests
each card volume currently mounted under `ingest.cardRoots` (honouring `ingest.requireDCIM`), never
the `cardRoots` directories themselves, and skips any volume holding the archive or local edit root.

A `cardRoots` entry is the parent folder the OS mounts cards under, not a card itself: every
immediate subdirectory of it counts as a card volume. A newly created starter config sets it per
platform: `["/Volumes"]` on macOS, `["/media/${USER}", "/run/media/${USER}"]` on Linux when `USER`
is set (`[]` otherwise; the tray itself does not run on Linux), and `[]` on Windows, where removable
drives are detected directly (you can see the currently detected drives under **Settings → Storage →
Card mount folders**). On macOS, if an existing `config.yaml` has `ingest.cardRoots` absent
or empty, the tray performs a one-time backfill to `["/Volumes"]` on startup (recorded in a
`.card-roots-backfilled` marker file next to `config.yaml`, so clearing the list later in
**Settings → Storage → Card mount folders** keeps auto-detection off). Because the detector starts
with no known volumes, every disk or share already mounted under `/Volumes` (such as external
drives, Time Machine disks, or NAS shares) is offered once for import when the tray starts — nothing
is imported without your confirmation (or a matching `ingest.autoImportPaths` entry). An entry is a
mount path, a volume label, or (Windows) `volume:1A2B-3C4D`, a volume's serial number. **Always
auto-import** stores the serial for a Windows drive, because a drive-letter entry such as `E:\`
matches any drive mounted there. On Windows and
Linux, an existing `config.yaml` is left as it is.

If you copy cards yourself into a plain watched folder (for example `~/CardDumps`), any new
subfolder that is not itself a mount point waits until its file count, total size, and newest
modification time stay unchanged across two checks `ingest.settleSecs` apart (default 10 s; `0`
disables the wait) and its newest modification time is at least that old. While waiting, the
status endpoint reports the folder in `settlingVolumes` and the Overview shows
"Waiting for copy to finish". Real camera cards and Windows removable drive roots are mount points
and skip this wait. Tip: moving a finished folder into the watched folder on the same filesystem
(a rename) preserves its old timestamps and is seen as complete as soon as the settle interval
passes.

**Offline queue.** Unless `offline.queueEnabled: false`, the tray opens `queue.db` itself (in the
agent's config directory, `os.UserConfigDir()/branchdam-agent`, next to the default `config.yaml`,
or at `offline.queueDbPath`) and runs drain and prune passes on their own background
timers (`offline.drainIntervalSecs`, default 5s;
`prune.intervalMinutes`, default 30, only when `prune.enabled: true`) -- no separate
`queue-drain -watch`/`prune -watch` process is needed while the tray is running (see
[`docs/offline-queue.md`](docs/offline-queue.md)). "Drain queue now" and "Prune now" menu items run
the same passes on demand. The Wails window and tray tooltip show a real backlog count and
permanently failed count from `queue.db`, never a fabricated number when the queue isn't
configured or can't be read.

**Integrations.** Luminar Neo, Apple Photos (macOS) and the DaVinci Resolve database sync are set up
in the branchDAM window's **Integrations** panel, not in the tray menu. Each has an Enabled checkbox,
a Dry run checkbox (defaults **on** -- resolves and logs what a pass would emit and posts no edges,
until an operator turns it off explicitly), its catalog or library path (a database URL for Resolve),
"Sync every", "Sync timeout" and "Sync now". Files resolve to branchDAM nodes through the import queue
and a content-hash lookup, so there is no node index setting (an existing
`integrations.nodeIndexPath` is still read as a silent fallback). The tray runs each enabled
integration's sync on its own background timer (`integrations.<name>.syncIntervalMinutes`),
independent of the ingest/drain/prune timers so a sync pass never blocks a card ingest and vice versa
-- see `config.example.yaml`'s `integrations:` block for the fields.
XMP sidecar sync is listed there too, but differs: it has no path to set, and it is on and sending
(Dry run off) by default. `integrations.xmp.enabled` switches it off -- see
[`docs/xmp-sidecars.md`](docs/xmp-sidecars.md).

Resolve database sync reads a configured SQLite database or PostgreSQL Project Server, every local
project database (`integrations.resolvedb.includeLocal`), or both, using read-only connections. Each
successful pass sends one full timeline snapshot per database to the server's synchronous `/api/v1/agent/resolve-snapshot` endpoint: indexed
media edges are created/refreshed and removed memberships make unreviewed edges inactive (retained
for audit). Human-reviewed edges remain untouched and are flagged for manual resolution. A server
without this endpoint returns an actionable sync error; there is no legacy event fallback. The
database URL field is masked and not prefilled, so credentials are not shown on screen or in the
JSON status output. See [Resolve validation](docs/resolve-projectdb.md) before live deployment.

**DaVinci Resolve render hook.** An installer, not a sync integration, since the hook itself runs
inside Resolve's own Python interpreter and takes no config beyond an optional
`integrations.resolve.scriptsDir` override (see [`hooks/resolve/README.md`](hooks/resolve/README.md)).
The branchDAM window's **Integrations** panel shows whether it is installed, with **Install** and
**Reveal** buttons, so no terminal is needed.

Installing always targets the most-writable candidate directory (the per-user `Scripts/Utility`
folder on macOS, so an unprivileged operator never hits `EACCES` against the admin-owned
system-wide one) unless the hook is already installed somewhere else, in which case it reinstalls
in place. The status is cached: it is checked at tray startup and again after an install or a settings
reload, never on every status poll, since a filesystem stat plus a checksum read on a
possibly-networked `scriptsDir` could otherwise stall it. The same install logic is also available
headlessly, for a workstation that never runs the tray:

```sh
branchdam-agent resolve-hook -install [-dir <path>] [-config <path>]
```

On Linux, `tray` builds and runs, but immediately returns an error (`tray: unsupported on this
platform`) -- the tray is scoped to Windows/macOS; a Linux workstation still has the fully-tested
headless `ingest` path.

**First run.** If no config exists yet, the tray no longer just exits: it writes a starter config
(same one `init` writes) and continues in gray **not configured** mode. Use Settings to provide the
server URL, API key, agent ID, and ingest destinations. Every startup failure -- a broken
config, a bind conflict, an update that failed to restart -- is both logged to a durable per-OS log
file (`%LOCALAPPDATA%\branchDAM\logs\agent.log` on Windows, `~/Library/Logs/branchDAM/agent.log` on
macOS) and, best-effort, shown as a dialog naming that log path -- see issue #30 and
[`docs/platform-support.md`](docs/platform-support.md#startup-diagnostics-and-first-run-setup) for
what's verified and what isn't yet.

**Settings.** All commonly-changed fields are configured through the native branchDAM window
("Open branchDAM" in the tray menu), not through hand-editing `config.yaml`: checkboxes for
start-at-login, update checking (and its interval), and require-unbuffered-verify; text fields for
the server URL and API key; and the naming template, shown read-only because it is synced from the
server on every handshake. The Storage panel opens with an **Archive method**
radio (`ingest.uploadStream`): "Upload to server (recommended)" or "Copy to a mounted NAS folder".
The working copy folder (`ingest.localEditRoot`) shows in both modes; the archive folder
(`ingest.archiveRoot`) and path mappings show only in NAS mode. Most changes apply
immediately; the window says when one only takes effect after a restart (`tray.statusAddr`,
`offline.queueDbPath`, `offline.drainIntervalSecs`, turning prune on, `prune.intervalMinutes`,
`selfUpdate.*`; see [`docs/tray-settings-inventory.md`](docs/tray-settings-inventory.md)). In NAS mode, the Storage panel
sets `pathMappings` by picking which server location the archive folder is (with a "Custom mappings"
editor for the rest). The window's Advanced
panel covers the remaining tuning keys (poll/drain intervals, the offline queue, prune, the update
repository, the status server address, exiftool), so every key, including the DaVinci Resolve scripts folder
(`integrations.resolve.scriptsDir`), can be edited in the window (see
[`docs/tray-settings-inventory.md`](docs/tray-settings-inventory.md)). `config.yaml` stays
hand-editable: the tray's own "Advanced" submenu keeps "Open config.yaml" and "Reveal config
folder". See
[`docs/platform-support.md`](docs/platform-support.md#advanced-menu-formerly-settings) for what's
verified.

Self-update support is compiled into every build; no build tag is required. Checking is **on by
default** and periodic (`selfUpdate.enabled: false` opts out entirely) but passive -- it's a
read-only GitHub API call and never downloads or applies anything by itself. Installing is
always a separate, explicit action: confirm "Install and restart" in either the tray menu or the
native branchDAM window. The action checksum-verifies against the release's `SHA256SUMS.txt`,
applies, and restarts the tray. On macOS and Windows, when the tray starts on a different version
than its previous start (after a self-update, rollback, or manual install), it stops any open
branchDAM window from that install, waits for it to exit, and opens a fresh one.
Headless hosts (Linux, or a Windows/macOS console-only install) get the same thing via
`branchdam-agent update -config
config.yaml [-check] [-yes]`.

**Rollback.** A successful apply keeps the version it replaced (a `.previous` backup next to each
binary, plus a version sidecar written only once every binary has been swapped -- a failed apply
restores the binaries already replaced, so it never leaves mixed versions behind). A crash part
way through an apply can leave the install on a mix of both versions, with no rollback offered;
running the update again finishes it. A crash after the last binary swapped (for a single-binary
install, any crash after its one swap) leaves the new version with no rollback until the next
update. The tray menu shows "Roll back to vX.Y.Z" whenever one is available; the headless equivalent is `branchdam-agent update -rollback [-yes]`. Rollback makes no
network call at all, so it works even with `selfUpdate.enabled: false`. Once used, the backup is
consumed and the affordance disappears until the next update. A later update replaces it with
the version that update replaced, and withdraws it if that update fails after replacing any
binary. An update that reports a failure before replacing anything (download, checksum or
signature) keeps it, but the label is withdrawn as soon as the update starts, so a crash or kill
at any point after that -- even during the download, with the install unchanged -- loses the prior
rollback; see [`docs/platform-support.md`](docs/platform-support.md#rollback-issue-33).

See [`docs/platform-support.md`](docs/platform-support.md) for the
full per-platform breakdown (why Windows ships two `.exe`s, the `fyne.io/systray` cross-compile
matrix, login-item registration, and known gaps like the unverified macOS Dock-icon behavior and
the queue-status stub).

## Development & Contributing

See [`CONTRIBUTING.md`](CONTRIBUTING.md) for local development setup, testing (`make test`), linting (`make lint`), cross-compiling for Windows/macOS, and pull request guidelines.

## Security

- This project follows the [s3ntin3l8 Global Security Policy](https://github.com/s3ntin3l8/.github/blob/main/SECURITY.md).
- Security scans (CodeQL) and dependency reviews are automated in the CI pipeline.
- `detect-secrets` runs in pre-commit and CI against `.secrets.baseline`.

## Workstation hooks

`hooks/` holds standalone scripts that run on a workstation outside this repo's Go
service, for tools that don't have their own agent client. See
[`hooks/resolve/README.md`](hooks/resolve/README.md) for the DaVinci Resolve
post-render `.dam.json` hook.

## Releases

Releases are cut automatically via [Release Please](https://github.com/googleapis/release-please)
-- use [Conventional Commits](https://www.conventionalcommits.org/) to trigger version bumps.
When release-please creates a GitHub Release, a chained CI job
(`.github/workflows/release-please.yml` -> `release-binaries.yml`) cross-compiles and attaches
per-platform archives plus a `SHA256SUMS.txt`, with no manual step. No Docker image is
published -- this is a desktop CLI/tray binary, not a service.

**No paid code-signing certificate is purchased for either platform.** Windows binaries are
unsigned; expect a SmartScreen warning on first run. The macOS bundle is ad-hoc signed in CI (see
[`docs/platform-support.md`](docs/platform-support.md#ad-hoc-signing-not-notarization)) but not
notarized, so it still shows Gatekeeper's ordinary unidentified-developer warning -- right-click
the app and choose **Open** to get past it.

## Third-party software

The macOS app and the Windows installer ship **ExifTool 13.68** by Phil Harvey
(<https://exiftool.org>), unmodified (the Windows executable is renamed from `exiftool(-k).exe` to
`exiftool.exe`). ExifTool is free software, licensed under the same terms as Perl itself; we
distribute it under the Artistic License. The agent only runs it as a separate program.

- **macOS:** `branchdam-agent.app/Contents/Resources/exiftool/` (run with the system `/usr/bin/perl`).
- **Windows:** the `exiftool\<version>\` folder in the install directory (with its Perl runtime in `exiftool_files\`).
- **Licence and notices:** `LICENSE` and `THIRD_PARTY_NOTICES.md` sit next to ExifTool in both packages;
  see [`THIRD_PARTY_NOTICES.md`](THIRD_PARTY_NOTICES.md).
- **Source:** the Standard Version of this exact release is at
  <https://sourceforge.net/projects/exiftool/files/> (`Image-ExifTool-13.68.tar.gz`).
- **Your own copy:** set `ingest.exiftoolPath` to the executable you want; it overrides the bundled one.
- **Linux tarball:** ExifTool is not bundled; install it from your distribution.

branchDAM Agent is not affiliated with or endorsed by ExifTool's author.

## License

Copyright (C) 2026 Björn Hansen

This program is free software: you can redistribute it and/or modify it under
the terms of the GNU Affero General Public License as published by the Free
Software Foundation, either version 3 of the License, or (at your option) any
later version (SPDX: `AGPL-3.0-or-later`). See [LICENSE](LICENSE).
