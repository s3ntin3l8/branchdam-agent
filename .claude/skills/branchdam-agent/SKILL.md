---
name: branchdam-agent
description: Correctness invariants for branchdam-agent (SD-card ingest, dual-write/verify, offline queue.db, prune, tray Runner gates and status API, card-volume scope, config patching, API-key rotation, self-update, Resolve/Luminar readers, exiftool pool, cross-platform builds). Read this before changing or reviewing anything under internal/ or cmd/, the release workflow, or a platform-tagged file.
---
<!-- mullion:scaffold:branchdam-agent -->

# branchdam-agent invariants

`docs/invariants.md` is the full statement of each numbered rule (AGENTS.md "Key Invariants" has one-line summaries). This file lists the mistakes that most often break them. Each entry gives the edit that looks reasonable, why it is wrong, and where the rule lives.

## Ingest data path (`internal/ingest`)

- **Never read the card a second time.** `DualWrite` (`writer.go`) streams the card once to both destinations and computes xxHash64 + BLAKE3 while copying. Do not hash the card again, re-open the source in `Verify`, or `checkContentDedup`. Upload mode is the same: the card goes once into a verified local temp copy, and the upload streams that copy with `X-Blake3-Hash`. If "just hash the source first" appears anywhere, it is a bug.
- **Verify must bypass the page cache.** `Verify` (`verify.go`) does fsync, close, then reopens unbuffered (`O_DIRECT` / `F_NOCACHE` / `FILE_FLAG_NO_BUFFERING`).
  - The buffered fallback is chosen once, when the file is opened. It never happens mid-stream.
  - The fallback is allowed only for the "unbuffered unsupported" errors: `EINVAL`/`EOPNOTSUPP` on Linux, `ENOTSUP` on macOS, and `windowsUnbufferedUnsupported` (`verify_fallback.go`) on Windows. Widening that error set, or falling back on any other open error, silently turns verify into a cache read.
  - Never bypass `requireUnbuffered`, including the "identical copies already exist" re-run path.
- **Dedup runs after the copy and before Verify, and it fails open.**
  - A confirmed live match (`ACTIVE`/`HIDDEN`) online deletes only the two O_EXCL copies `DualWrite` itself just created. Offline, it returns before the queue row is written.
  - A pre-existing copy is never deleted.
  - A match at this file's own archive container path is not a duplicate.
  - A match is a duplicate only under a Tier-3 root from the handshake's `storageLocations` (`serverHeld`). A Tier-0 node, an unlisted path or a missing list keeps the copies and registers the file.
  - Any dedup failure must fall open (ingest continues).
  - In `dedupState`, a 400 on the pre-screen sets `fullOnly`. It must never latch `unavailable`. Only transport errors, 404/501, 401/403 and 429 latch `unavailable`.
- **Re-runs never skip silently.** Identical copies at both destinations are skipped only when there is evidence the file was registered: a queue row claims it, or `check-content` reports a live node at its own container path or under a server-held root. Without that evidence, the file is registered.
- **Translate the path before writing.** Map through `ToContainerPath` (longest-prefix `pathMappings`) before `DualWrite` and before any payload is sent. A workstation path in a payload is a bug.
- **Cancellation:** check `ctx` per file and per read buffer. `CancelIngest` uses `WithFileBoundaryCancel`: the file in flight still finishes copy, verify and registration/queue row. The summary must report `Canceled` and never `OK()`, so the card does not auto-eject.
- `internal/ingest` must not import UI or windowing packages (no `fyne.io/systray`).

## Offline queue (`internal/queue`, `ingest/drain.go`, `offline*.go`)

- **Write intent to the queue before any network call.**
  - Offline ingest always writes a row first.
  - Online ingest with the queue on (the default; read the path only through `config.Config.QueueDBPath()`) writes an `origin = ONLINE` row before the `EVENT_NODE_CREATED` POST. A POST that is not accepted leaves the row for `Drain`, and the file reports `Queued`, not failed.
  - An upload held back (metered link, server unreachable: failed probe at insert or a transport-class upload error, `branchdam.IsTransportError`, or server redirecting: `HoldRedirected`) writes an `origin = UPLOAD` row before it is reported `Queued`, not `Deferred`. Without a queue, or if the insert fails, it stays `Deferred`. A transport error never deletes the verified local copy, and a local read error of that copy is not transport-class.
  - Reordering an insert to after the POST loses files when the network fails mid-ingest.
- **Migrations:** forward-only and idempotent. Each step runs in one transaction together with its `PRAGMA user_version` bump. Pragmas go in the DSN `_pragma` list, so every pooled connection gets them; a one-off `db.Exec("PRAGMA …")` covers only one connection. The path is escaped as a `file:` URI.
  - Any schema change (`store.go`, `migrations.go`) ships to every agent with the next normal release (there is no pre-release stage), and an older binary (self-update rollback) opens a newer `queue.db` as is. Keep changes additive: new tables or `ADD COLUMN ... DEFAULT`, never a rename, drop or new constraint (CONTRIBUTING.md "queue.db schema changes").
- **GC and terminal states:**
  - A row with a `PENDING` upload is never terminal.
  - GC deletes only rows that finished successfully, are older than 90 days, and whose local copy is gone.
  - Never collect `FAILED`/pending rows, or rows `prune` still needs.
- **`CopyToArchive`** copies the local file's mtime to the archive copy and fsyncs the directory after the rename.
  - An archive file of exactly the local copy's size that reads back wrong is a read-back mismatch. It is not a conflict and is never removed.
  - Two consecutive mismatches set `archive_copy FAILED`.
- `Drain` waits `MinRebaseDwell` (4s) before `/rebase`. Do not shorten it or "optimise" it away.
- A queued upload re-stats the local copy against the recorded size and mtime before sending, and fails the row if the copy changed.

## Prune (`internal/prune/prune.go` `Pass`)

- Prune candidates are allowlisted to `origin = OFFLINE` with archive copy `DONE`. Never broaden this to a denylist; `ONLINE` and `UPLOAD` rows must stay excluded.
- A file is deleted only when node-status reports found, live (`ACTIVE`/`HIDDEN`), `TIER3_MASTER_ARCHIVE`, `verified`, **and** the server's `fullHash` equals the BLAKE3 hash `queue.db` recorded (case-insensitive compare). `verified` alone is not enough.
- A missing server hash, a mismatch, or no local hash means **keep the file**, counted as `no-server-hash` / `hash-mismatch` / `no-local-hash`. Each gets a `[SKIP]` line plus a pass-level `slog.Warn`, because the tray throws away per-file output.
- Re-check local containment and on-disk mtime/size immediately before deleting.
- Only `queue.KindMedia` rows are candidates (sidecars are skipped before node-status is asked), and a dry run never deletes.

## Tray Runner concurrency (`internal/tray`)

- **`gate`:** `TriggerIngest` serialises ingests behind `gate`.
  - Window/API-driven ingest uses `TriggerIngestNoWait` (`TryLock` → `ErrGateBusy`, plus a notification naming the volume). Adding a blocking `Lock` there leaves a batch stuck where `CancelIngest` cannot reach it.
  - `Reconfigure` never waits on `gate`. It records the newest call and applies it when the gate frees. Never swap the engine under a card that is mid-copy, and `Close` the engine it replaces (that shuts down its exiftool pool).
  - A settings reload never restarts the detector directly, because that would cancel a detection-triggered ingest running on the detector's context. Record the interval/requireDCIM change and let `Reconfigure` restart the detector after the gate frees.
  - Rollback uses `TryLockIdle` then `applyMu`, the same as `StartApply`.
  - MCP action tools (`internal/mcpserver`) are drivers over `Runner` through the tray loopback API only. They must not import `internal/tray` or call `Runner` in-process, and they must not expose prune, self-update, rollback, pair, settings writes, or hook install. The session token is read on every call and never logged.
- **Pause:**
  - `paused` is session-only. Never persist it.
  - Pausing holds detector insertions (`pausedInserts`). It never drops them and never cancels an in-flight ingest.
  - `pauseUploadOnMetered` is persisted config.
- **Metered-link gate:** `TriggerDrain`'s gate is `metered || mErr != nil`, using a synchronous probe; it fails closed.
  - The menu loop must never call the probe. It reads the cached value in `metered.go`.
  - `UploadGate` returns `metered = true` along with the probe error, and also holds while paused.
- **Handshake timestamp:** a failed drain carries forward the prior non-zero `LastHandshakeAt`. The startup seed from the runtime state file sets `HandshakeOK=false`. A state-file write failure is only `slog.Warn` and must never block a drain.
- **Auto-eject** happens only for a detection-triggered ingest of exactly a card volume root that is itself a mount point (`eject.IsMountPoint`; an error means no eject), and only when the summary is `OK()`. Manual paths never eject. `OK()` is false while any upload is `Deferred`.
- Failed rows are re-queued with `ResetFailedNode`/`ResetFailed`. This takes no lock, because a drain never selects a FAILED row.
- The loopback status server rejects any non-loopback `Host` (protection against DNS rebinding). Do not relax that check.
- **Status API (`statusapi.go`):** `/api/*` routes are registered only when the configured address is loopback and the bound address is a loopback IP. Every route is wrapped in `withAPIAuth`: `originAllowed` rejects `Sec-Fetch-Site: cross-site` and any foreign `Origin`, then a constant-time Bearer token compare runs. An empty `Token` rejects everything; it never means "auth off".
- **Card scope (`cardscope.go`):** a card volume is an immediate child of a `cardRoots` parent (or a Windows removable drive root) that neither contains nor sits inside the archive or local edit root. This keeps ingest and eject away from the NAS share and edit SSD, which mount under the same parents. "Ingest now" ingests each `selectCardVolumes` entry, never a `cardRoots` parent.
- **IngestGate and detector:** a dialog render error is never added to the skip set (only an explicit refusal is). Resume re-offers held volumes through `TriggerDetectedIngest`, so the skip set and IngestGate still apply. Empty `cardRoots` stops the detector except on Windows, which also polls removable drives. `PathTemplate` is overwritten by every handshake. Empty `allowedExtensions` means accept all. Settings saves are serialised by `configSettings.saveMu`.
- **Runtime state file (`internal/runtime`):** 0600 file, 0700 directory (chmod after `MkdirAll`), atomic temp+rename then directory fsync (`F_FULLFSYNC` on macOS). chmod/fsync failures are WARN; a failed write never blocks a drain.

## Config and keys (`internal/config`, `internal/branchdam`)

- **Config writes** go through `Patch` (`patch.go`), which edits the `yaml.Node` AST.
  - Never marshal a struct and overwrite the file: that strips comments and expands `${VAR}` placeholders.
  - Writes are atomic: 0600, temp file fsynced, rename, then directory fsync.
  - Writes are serialised by `patchMu`.
  - A symlinked `config.yaml` has its target replaced, never the link itself.
- **Key rotation** (`keyrotation.go`):
  - Open `sealedApiKey` with the key that authenticated the handshake. Never use a cleartext `apiKey`.
  - Persist the new key durably via `SetRotatedAPIKey` *before* swapping the key in memory.
  - Never overwrite a `${VAR}` placeholder. Return `ErrAPIKeyPlaceholder` and never echo the placeholder text.
  - A 401 on the new key's first use reverts to the old key, retries once, and never re-adopts that key id.
  - Each request reads `currentKey` once and signs with that same value.
- **Secrets in logs:** log an `*HTTPError` only via `err.Error()`, never `%+v`/`%#v` (that dumps the raw body). Pairing URLs and keys go through `redactKey`/`redactKeyInRaw`.
- **Redirects:** no request that carries the device key follows one. `New` copies both HTTP clients with redirects refused (caller-supplied ones too); each send path turns a 3xx into a `*RedirectError` before `observeAuth`. It is not an `*HTTPError` and is transport-class, so queued rows stay pending; it is never waited out or resumed within a pass.
- **Events:** the `/events` payload is a double-encoded JSON string, but `evidenceJson` inside `EVENT_EDGE_ATTACHED` is a raw JSON object. `ValidateEdgeAttached` requires confidence in [0.50, 1.00] and an allowed relationship type, and rejects any agent-supplied `reviewState`.

## Locked ports

- `internal/naming.Stem` is a byte-for-byte port of branchDAM's own function. Never add suffixes to it, Luminar-specific or otherwise. Luminar pairing uses its own local `stem` in `internal/luminar/derive.go`.
- The branchDAM DTO fixtures in `internal/branchdam/testdata/contract/` come from `make contract-sync BRANCHDAM=<checkout>`, which also rewrites `SOURCE`, `ContractVersion` and `contract_version.golden.txt`. Never edit any of them by hand (`TestContractSourceMatchesContractVersion`).
- `internal/hashing`'s golden vectors were transcribed by hand from branchDAM's own tests at a pinned commit (see `hashing_test.go`); `contract-sync` does not touch them. A failing vector means the port is wrong: fix the code, never the vector.

## Ingest extras

- **Never overwrite or delete a file the agent did not create.** `CopyToArchive` hitting a conflicting archive file ends the row in terminal `archive_copy FAILED`; offline ingest takes the next suffix instead of removing an unclaimed destination file; upload never overwrites a different local file at `relativePath`.
- **Content dedup** (`checkContentDedup`, invariant 16) runs after the copy and before `Verify`, on in-flight hashes, with a per-file timeout (5 s online, 2 s offline); every failure falls open. Upload mode runs no `checkContentDedup` and relies on the server's `DEDUPLICATED`, except for a file routed through tus: before creating the upload (and only with no saved resume URL), `tusPreScreen` sends the in-flight `fullHash` to check-content. A live `found` with a safe `relativePath` is handled as `DEDUPLICATED`; anything else falls open to tus. It shares the pass's `dedupState` latch and the `preflightTimeoutSecs` bound, where `-1` disables it. The offline fallback when the NAS is unreachable is gated on `queueReader != nil` plus NAS mode with a Tier-0 root (`offlineFallback`); upload mode never calls `IngestCardOffline`.

## Self-update (`internal/selfupdate`, `cmd/branchdam-agent`)

- Every download passes both the Sigstore check (issuer pinned to `token.actions.githubusercontent.com`, SAN regex pinned to this repo's `release-binaries.yml` at `refs/heads/main` or `refs/tags/vX.Y.Z`) and the SHA-256 check against `SHA256SUMS.txt`. Never drop either or widen the SAN regex.
- The release tag is unsigned, so `Apply` also verifies the signature on `SHA256SUMS.txt` and requires it to list this platform's archive under the version being installed, with the downloaded bytes' digest (`release_statement.go`). A missing statement is refused. Do not pin the SAN to tag refs alone: normal releases are signed at `refs/heads/main`. The archive names carry the version, so a rename breaks every agent's update.
- Apply only when `GreaterThan` holds. Never call go-selfupdate's `UpdateCommand` (it compares with `Equal` and can downgrade).
- The multi-target swap is all-or-nothing: withdraw the rollback sidecar first, swap siblings before the primary, write the sidecar only after every target swapped; any failure restores the targets already swapped.
- `cmd/branchdam-agent-ui` has no self-update path. Release asset names, signing steps and identity are locked by `release_workflow_contract_test.go`; change the workflow and the test together.
- Checking is on by default; applying is always an explicit action (tray click or `update` confirmation / `-yes`) that `selfUpdate.enabled` does not authorise.

## External readers and subprocesses

- **Resolve (`internal/resolve`):** a project-DB query failure is an error, never submitted as an empty snapshot (an empty snapshot deactivates the timeline's automatic edges). Connections are forced read-only (SQLite `mode=ro`, PostgreSQL `default_transaction_read_only=on`), and logged URLs are redacted (`docs/resolve-projectdb.md`).
- **Luminar (`internal/luminar`):** open the catalog only as `file:<path>?mode=ro`, never `immutable=1` (it skips the WAL and returns stale reads). Pair only on exactly one match.
- **exiftool pool (`internal/exiftool`):** never send `--`, or a path that starts with `-`, `#` or whitespace or contains CR/LF, through the `-stay_open` pool; it wedges the process permanently. `Execute` routes such requests to a one-shot fork, so add `--` only when `NeedsSeparator` is true.

## Cross-platform

- Platform-tagged files (`verify_*`, `internal/eject`, `internal/netgate`, `internal/tray` windows/darwin split) need `make build-windows` / `make build-darwin`. `build-darwin` excludes `internal/tray` and `cmd/branchdam-agent`, because the darwin tray needs cgo.
- macOS `F_NOCACHE` is advisory. Do not document or test a macOS unbuffered verify as a guaranteed cache bypass.
