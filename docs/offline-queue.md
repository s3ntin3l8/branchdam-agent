# The offline queue (M2, issue #4)

`internal/queue` (`queue.db`, `modernc.org/sqlite`) plus `internal/ingest`'s `IngestCardOffline`
and `Drain` implement the offline-ingest case: a travelling workstation with no route to the NAS
that still hosts the Tier-3 archive and the branchDAM server. This document is the state-machine
writeup the code comments point at.

## Server-side prerequisite: read this first

**The whole offline flow depends on branchDAM having a `TIER0_LOCAL_STAGING` storage location
configured, and as of this PR that is NOT deployed anywhere real.** Verified directly, not
assumed:

- `branchdam`'s `config.example.yaml` and `config.dev.yaml` list `TIER0_LOCAL_STAGING` only in a
  comment enumerating valid `tier:` values -- neither has an actual entry.
- `ansible-playbooks`' `ansible/playbooks/docker/branchdam/templates/config.yaml.j2` says outright,
  in its own header comment: "No PROJECTS, TIER0_LOCAL_STAGING, or TIER1_LOCAL_SCRATCH entries —
  none are mounted." `compose.yml.j2` has no matching staging volume either.

Both are the plan's prerequisites **P1** (`branchdam` config) and **P2** (`ansible-playbooks`
mount), and neither is done. This PR implements and tests the offline flow against a **local**
branchDAM dev instance with a hand-added `TIER0_LOCAL_STAGING` location (see the M2 gate section
below) -- exactly as issue #4 anticipates ("implement and unit-test this PR against a local
branchdam dev instance where you add a Tier-0 location to config.yaml yourself"). Until P1/P2 land
in the real deployment, `ingest -offline` against the production server will resolve its Tier-0
container path to `ErrUnknownLocation`, burn three retries, and land the row's `node_created` step
in permanent backoff (see "Failure modes" below) -- not silently broken, but not usable in
production either.

## The three-step state machine

One `queue_nodes` row per file queued for archiving, with three independent status columns:

| Step | Values | What it means |
|---|---|---|
| `node_created` | `PENDING` → `SUBMITTED` \| `FAILED` | `EVENT_NODE_CREATED` was accepted (202) against the row's Tier-0 container path. `SUBMITTED` means *enqueued* server-side, not *applied* -- branchDAM's own drainer applies it asynchronously (contract gap 3: no feedback channel). `FAILED` is terminal and reached only by `409 EVENT_UUID_CONFLICT`; `queue-drain -retry-failed` re-queues it under a new event UUID. |
| `archive_copy` | `PENDING` → `DONE` \| `FAILED` | The row's local edit copy has been copied into the final Tier-3 archive path and cache-defeating-verified against the hash computed at ingest time. `FAILED` is terminal: a different file already occupies the archive path (it is never overwritten), or the local copy no longer matches its queued hash. A row whose archive copy failed never reaches `rebase`. |
| `rebase` | `PENDING` → `DONE` \| `FAILED` | `POST /api/v1/agent/rebase` moved the tracked node's `file_path` from the Tier-0 path to the real Tier-3 path. `FAILED` is terminal (a classified-fatal server error, e.g. the node was `ARCHIVED`) -- Drain never retries it on its own; `queue-drain -retry-failed` re-queues it. |

A `SIDECAR`-kind row (`.xmp`/`.srt`) only ever needs `archive_copy`: `node_created` and `rebase`
are `SKIPPED` at insert time, matching the online path's own "sidecars are copied but never
tracked as their own node" behavior.

### Online ingest rows (`origin = ONLINE`)

When the queue is on (the default), online ingest (`IngestCard`, the tray's normal path and plain
`ingest`) also writes one row per media file, with `origin = ONLINE` -- in dual-write mode; upload
mode (`-upload`) writes a row only for a held file (`origin = UPLOAD`), see "Upload mode
on a metered connection" and "Upload mode when the server is unreachable" below. By then both copies are
written and verified and `EVENT_NODE_CREATED` already targets the Tier-3 archive path, so the row
starts with `archive_copy = DONE` and `rebase = SKIPPED`; only `node_created` is left. The row is
inserted before the POST (ordering invariant 1 below applies to online ingest too). If the POST is
not accepted -- server down, a 5xx, the ingest cancelled -- the file is reported as queued, not
failed, and `Drain`'s `node_created` phase retries it with the same `nodeUuid` and event UUID. An
`ONLINE` row is pending until the registration is accepted (it counts in the "uploaded, confirming
archive" bucket meanwhile) and is never a `prune` candidate: online ingest keeps its edit copies.
Rows written before schema v3 are `OFFLINE`.

Two more online-ingest rules close the "copied but never registered" gap without a queue:

- The archive path's container mapping (`pathMappings`) is resolved before the copy, so a missing
  mapping fails the file while both destinations are still empty.
- A re-run that finds identical copies already at both destinations no longer takes that as proof
  of registration. It skips only when a queue row claims the copies or `check-content` finds a live
  (`ACTIVE` or `HIDDEN`) node with their BLAKE3 (hashed from the local copy, not the card, and looked
  up by full hash directly, with the fast hash and size alongside; the same per-pass rules as the
  fresh-copy dedup apply -- a 400 retries as a plain full-hash lookup, a transport error, 404/501,
  401/403 or 429 stops asking for the rest of the pass). A live node at the file's own archive path is its own
  registration, not a duplicate. A node anywhere else counts only when it is server-held (see below).
  Otherwise it verifies the archive copy against that hash --
  honouring `ingest.requireUnbuffered` -- and registers the copies (the server ignores an
  `EVENT_NODE_CREATED` whose `full_hash` a live node already has). A fresh copy that fails a
  required unbuffered verify is removed, so the next run copies and checks again instead of finding
  it "already ingested".

A `check-content` match is evidence only when the server holds the bytes itself: the node's
`filePath` lies under a `TIER3_MASTER_ARCHIVE` root of the handshake's `storageLocations`, asked for
at the first match of a pass. A `TIER0_LOCAL_STAGING` node can be another workstation's unarchived
scratch copy, so it never justifies deleting a fresh copy; neither does a node under no listed root,
or any node when the handshake fails or the server sends no list. The agent then keeps its copies and
registers the file, and the server records the new uuid as an alias of the existing node (its later
rebase is answered `ALIASED`, which completes the row).

## Ordering invariants

**1. `queue.db`'s row commits before any network mutation.** `Engine.ingestFileOffline` writes the
local copy under its temp name (hashing it in flight), optionally queries `GET
/api/v1/agent/check-content` with those hashes (fast-hash pre-screen, then a full-hash confirm only
on a possible match; a confirmed live, server-held duplicate removes the temp copy and queues nothing), verifies
the copy, then `Store.InsertPending` -- the durability boundary -- *then* makes one best-effort
opportunistic `PostNodeCreated` attempt. A crash between the POST succeeding and the row being written
would leave a server-side node nothing local remembers, with no read endpoint to recover it; getting
the order backwards was the first thing worth getting wrong here, so it isn't.
When the full-hash response confirms a trashed match, offline ingest verifies and places the local
copy and reports `trashed on server`. It creates no row or event for that file.

**2. Nothing is ever written to, or deleted from, a final name except by renaming the agent's own
complete copy into a free one.** Both offline copies -- the local edit copy at ingest and the archive
copy at drain -- are written to a deterministically-named temp file next to their destination
(`.<final-name>.branchdam-agent-tmp`, plus the extension again for the local copy) and renamed into
place, refusing to replace anything already there, only once complete: the archive copy after a
successful fsync+close *and* a BLAKE3 match against the queued hash. The local copy moves after
verification and after its queue row commits when archive work is queued. A crash mid-copy leaves
only a temp file, which the next attempt removes before
redoing the copy -- the agent's temp names are the only files it deletes on its own initiative. In
particular:

- Offline ingest never removes a file it finds at a destination name. An unclaimed file there (an
  online ingest's edit copy, a user's file) keeps its name and the new file takes the next suffix; an
  identical file there is trusted as "already ingested" only if a queue row claims it or the reachable
  archive holds the same file. When the archive is reachable at ingest time, a name a different
  archive file already holds is not handed out either.
- `CopyToArchive` never removes a file at the archive path that it did not just place there. A
  matching file means the copy is already done; a different one fails the row's `archive_copy` with
  `FAILED` and an `archive_copy_last_error` naming the path -- move or rename one of the two files.
- Nothing creates `ingest.archiveRoot` itself. A root that is missing, or empty while `queue.db`
  records finished archive copies under it, is treated as an unmounted share: the archive copy fails
  as "archive unavailable" and retries. A first run into a new, empty archive works. If you emptied
  the archive on purpose, put any file in its root. A queued row whose archive path is outside the
  configured root (the setting changed after it was queued) waits until the old value is restored.
- If a rebase is refused because the server sees no file, and the archive is available but holds
  nothing at that path, `archive_copy` goes back to `PENDING` and the file is copied again.
- A resumed row whose local copy never reached its final name (a crash between the queue insert and
  the rename) is completed on the next ingest of the same card: from the verified temp copy, or by
  copying the file from the card again.

**3. `POST /api/v1/agent/rebase` never fires until the archive copy is verified `DONE`.** This is
issue #4's headline property. `resolveRebaseTarget` (branchDAM server-side) refuses a rebase to a
read-only Tier-3 target with 400 unless the file already exists there -- `Drain`'s phase ordering
(node_created, then archive_copy, then rebase, each a separate pass over the row set) makes this
structural, not a race to avoid.

**4. Rebase additionally waits `MinRebaseDwell` (4s) after `node_created` was marked `SUBMITTED`.**
This is a *different* race than #3, and a more dangerous one because it fails silently instead of
with a 400: `EVENT_NODE_CREATED` is applied asynchronously by branchDAM's own event-queue drainer
(polling every 2s), while `/rebase` is synchronous. If `/rebase` reaches the server before the
Tier-0 create has been applied, `handleAgentRebase`'s unknown-`NodeUUID` branch takes over: it
inserts a **new** `media_nodes` row directly at the Tier-3 path using only what the rebase request
body carries (`fastHash`, size, mtime) -- no `fullHash`, no pHash, no promoted EXIF columns. The
Tier-0 event then arrives, `applyNodeCreated`'s own idempotency check finds the `NodeUUID` already
exists, and returns a silent no-op -- discarding every promoted column **permanently**, with
nothing to notice it happened (there is no agent-reachable lookup-by-path/uuid endpoint, contract
gap 5). `MinRebaseDwell` is a heuristic, not a proof, chosen as roughly 2x the server's own poll
interval to make this astronomically unlikely without depending on anything the server promises.

**5. A re-run resumes a file only when its queue row still describes it.** `ingestFileOffline`
looks up the newest row for the file's source path and treats it as a resume (no copy, no new
`NodeUUID`, reported as *resumed* rather than *queued*) only when the row's `size_bytes` and
`mtime_unix` match the file on the card. Finished rows are kept for months (see "Row garbage
collection") and cameras restart their file counters after a format, so a second card mounted at the same path presents the same source paths
with different files; those are ingested as new work under their own suffixed destination. The
size and mtime come from the stat the ingest already does -- the card is still read once, by the
copy (invariant 1). A file that ends up neither copied, resumed nor deliberately skipped counts as
failed, so the card is never reported safe to eject on its strength.

A resume also looks at the row's steps. A row with a `FAILED` step (`node_created`, `archive_copy`,
`rebase` or `upload_status`) fails the file, with the step's recorded error, so the card is not reported safe to
eject. The one exception is an `archive_copy` that failed because the local edit copy no longer
matches its queued hash: the card is copied again under a free name beside the edited file (which is
left as it is), verified against the row's hash, and the row is pointed at the new copy and put back
to `PENDING`. This is offline ingest only. A card file skipped as already ingested because an
identical local copy is claimed by a row (a card mounted at another path) fails the same way when
that row has a `FAILED` step.

## Retry policy

Each of the three steps has its own attempt counter and `next_attempt_unix` column. A failure
schedules the next attempt at `2s * 2^(attempts-1)`, capped at 5 minutes (`backoffFor` in
`internal/ingest/drain.go`). `Drain` is stateless across calls -- it is the persisted
next-attempt timestamps that turn repeated calls (`queue-drain -watch`, a cron job, or the tray's
own `offline.drainIntervalSecs` timer, issue #32) into backoff rather than a tight retry loop.

`node_created` retries indefinitely for every failure but one (`409 EVENT_UUID_CONFLICT`, below), and so does `archive_copy` for every failure that can clear by
itself (network down, NAS unmounted). `archive_copy` turns terminal `FAILED` only for the cases
retrying can't fix -- a different file at the archive path, a local copy that no longer matches its
queued hash (edited in place before or during the copy: the copy hashes the bytes as it reads them,
so the edited bytes never reach the archive name), or an archive copy that reads back with the
wrong hash on two attempts in a row (once is retried: a flaky mount can do that; twice means the
archive isn't storing the bytes it is given) -- and all show up in the queue's failed count with
the reason in `archive_copy_last_error`. A file already at the archive path with exactly the local
copy's size counts as a read-back mismatch, not a conflict: it is typically the agent's own copy,
left in place when an earlier attempt's post-rename read-back errored. Unlike a copy the attempt
just placed, it is never removed, since the agent can't prove it wrote it. `rebase` also has a terminal `FAILED`
state, reached only when the server's rebase handler itself refused the request for a reason that
won't change on its own (`internal/branchdam.HTTPError`'s `Classification()`: a problem+json
400/404/409/410/413/422 such as an `ARCHIVED` node on a server that sends no `code`, a `fullHash` conflict or a read-only non-Tier-3
target, or a recognised fatal `code`); 401/403/408/429, every 5xx and transport errors stay
`PENDING` with backoff. `NODE_NOT_FOUND` is in between: the server also answers it while the
`EVENT_NODE_CREATED` is still unapplied, so the rebase is retried and turns `FAILED` only on the
150th such answer in a row (the count is kept in `rebase_last_error`), which covers a trashed or
archived node. With the backoff that is almost 12 hours of draining, longer than the roughly ten
hours the server keeps retrying a deferred `EVENT_NODE_CREATED`. `node_created` turns terminal
`FAILED` for one answer only: `409 EVENT_UUID_CONFLICT`, an event UUID already used by another
device or event type. The reason is kept in `node_created_last_error`, and a `rebase` still
`PENDING` fails with it (it could never run); the archive copy still goes ahead. Retrying the row
sends the registration under a new event UUID. Any other rejection, even a permanent one, stays
`PENDING` and is retried with backoff, so such a row is found by its growing
`node_created_attempts` and the server's reason in `node_created_last_error`.

A disabled account is none of the above. While the person who paired the device is disabled,
branchDAM answers every agent route with `403` `ACCOUNT_DISABLED`. A drain pass stops at that answer
(normally at its handshake, so it sends one request): no archive copy, no attempt counted, no backoff,
no row failed. Each later pass handshakes again and drains as usual once an admin re-enables the
account. Nothing needs re-pairing. The tray shows "Your branchDAM account is disabled. Ask an admin
to re-enable it." meanwhile.

What the operator does depends on which step failed:

- **`node_created` FAILED** -- the server refused the event UUID. Run `queue-drain -retry-failed`.
- **`rebase` FAILED** -- read `rebase_last_error`, fix the server-side cause (e.g. un-archive the
  node, or correct the storage location), then run `queue-drain -retry-failed`.
- **`archive_copy` FAILED** -- read `archive_copy_last_error`. For a conflict, move or rename the
  file already at the archive path (it is never overwritten); for a read-back mismatch, check the
  archive mount and move or rename any file the error says was left in place. Then run
  `queue-drain -retry-failed`. For a local-copy mismatch, either restore the local edit copy to the
  bytes that were ingested and run the same command, or ingest the card again with offline ingest
  (`ingest -offline`), which makes a new copy and re-queues the row itself (ordering invariant #5).
  An online ingest does not repair the row.

`queue-drain -retry-failed` puts every failed registration, archive copy, rebase and upload back to `PENDING`
(`queue.Store.ResetFailed`) and drains. With the tray running, the branchDAM window's
Storage & ingest page does the same without a terminal: its Queue section lists every failed row
with the step that failed and its last error, and offers "Retry" per row
(`queue.Store.ResetFailedNode`) or "Retry all" (`ResetFailed`). A retried row is back to
`PENDING` and goes out on the next drain pass (the timer's, or "Drain now").

One `archive_copy` failure mode does NOT self-clear, and there's no terminal state to catch it: if
the local edit copy is deleted (by the user, by disk cleanup, by anything) before `archive_copy`
completes, `CopyToArchive`'s `open local copy` fails every single pass forever, backing off to the
5-minute cap and staying there indefinitely. `local_path` in `queue.db` is the thing to check if a
row's `archive_copy_attempts` climbs without bound. If the card still holds the file, ingesting it
again restores the local copy (see ordering invariant #2's resume note).

## Archive-copy parity with online ingest

The archive copy `Drain` places is held to the same standard as an online `DualWrite` master: it
gets the local copy's mtime (which ingest set to the card file's own) before the rename, so the
Tier-3 file carries the capture-side mtime rather than the moment the NAS came back, and the
archive directory is fsynced after the rename so the new name survives a power cut. The offline
local copy's rename into place gets the same directory fsync. A failed `Chtimes` or directory fsync
is logged at WARN and does not fail the step: the bytes are in place and verified.

A Finder duplicate with a known extension followed by a space and digits, such as
`X.SRT 2`, uses the logical name `X 2.SRT` for destination naming and sidecar matching.
The extension keeps its original case. The real card path still identifies the source
for reads, `SourcePath`, `sourcePathHash`, and queue lookups by `SourcePath`.
Ingest marks these files as `Duplicate`, along with numbered copies such as `X 2.MP4`
when `X.MP4` also exists in the same directory (case-insensitive). The flag is
informational only and has no effect on ingest outcomes or auto-ejection.

## Timelapse and panorama folders

DJI cameras write each timelapse and panorama into its own `NNN_NNNN` card folder, and every set
restarts at frame 0001. A file named `TIMELAPSE_NNNN.*` or `PANO_NNNN.*` (ignoring case) whose
immediate parent folder has that form gets one extra folder,
`<timelapse|panorama>_<camera model>_<card folder>`, between the template's folders and the file
name, in every ingest mode. Only the parent folder's name counts, so importing one set folder gives
the same paths as importing the whole card. The template's date folders come from the first frame of
the set in the ingest, so a set never splits across midnight. A clashing name is suffixed inside the
set folder. Each upload, single-request or resumable, sends the parent folder's name as
`sourceFolder` (`X-Source-Folder`); Drain derives it from the queue row's `source_path`. The cases
the agent and server must agree on are in
`internal/branchdam/testdata/contract/frame_set_paths.json`.

## Deleted local edit copies (`local_copy_state`)

The tray reports a local edit copy the user deleted (`EVENT_NODE_DELETED`, scope per the handshake's `deleteAction`, or `deleteDefault` when `deleteAction` is missing or unknown: `trash` sends `everywhere`, `ignore` `here`, `hide_and_review` `review` without asking, and `ask` asks; with a `deleteAction` in the handshake the question also offers "Hide and review", and a server that sends none never receives `review`), once. A row is a candidate once the server knows its node (`EVENT_NODE_CREATED` submitted, or the upload finished), whatever its archive-copy state. `local_copy_state` records the outcome: `''` (nothing yet), `AGENT_REMOVED` (prune or a server-requested removal deleted it, never reported), `DELETED` (found gone, not yet reported or awaiting the "ask" answer), `DELETED_HELD` (gone as part of a mass deletion, awaiting an answer) and `REPORTED`, plus `SKIPPED` (found gone while the server sent no `deleteDefault`; never reported, collectable). The v7 migration backfills every earlier row to `AGENT_REMOVED`: only deletions of rows created after the upgrade are reported (a pre-upgrade row's copy is never reported, even if it still exists at upgrade). A candidate outside the current `localEditRoot` found gone is marked `AGENT_REMOVED`. Row GC never collects a candidate row still at `''`, `DELETED` or `DELETED_HELD`, so a deletion cannot be swallowed before it is sent, nor any row still `MOVING`. While the agent itself moves a copy (a re-sort, or the drain's move to the server's path after an upload) the row is `MOVING`, which the sweep ignores; the drain sets it in the same update that marks the upload `DONE`. `local_copy_alt_path` (v8) records the path moved from. The tray reads the rows a crash left `MOVING` at startup (and keeps that list across settings reloads) and releases each at whichever of the two paths holds the copy (at neither, and with `localEditRoot` available, it is then reported as deleted). A queued offline copy found missing while its verified temp copy is still there is not a deletion: the sweep finishes the rename, and leaves a temp copy that does not verify. The edit root counts as unavailable when it is missing, unreadable, or empty while a row whose copy is still accounted for (state `''`, `MOVING`, `DELETED` or `DELETED_HELD`, reportable or not) lies under it (an unmounted volume that leaves its mount point behind): nothing is marked, sent or acked then. A sweep that newly finds more than 20 copies gone and more than half of the tracked ones under the root marks them `DELETED_HELD`: they are never sent automatically, under any delete default, and the "Also trash on server?" prompt asks instead. Each path is checked again right before it is sent; a file that is back returns to `''`. Detection runs from the tray's own once-a-minute sweep, not from headless `queue-drain`/`queue-prune`: without the tray, deletions are neither reported nor are those rows collected.

Server-requested removals: when a handshake reports `pendingRemovalsCount > 0`, the tray's once-a-minute sweep fetches `GET /api/v1/agent/removals` and handles each one before it detects deletions. The node's row is found by `node_uuid` or `server_node_uuid`; only its local edit copy under `ingest.localEditRoot` is ever touched (paths are resolved through symlinks first, and a symlink or a path resolving outside the root is acked `declined`). A copy whose size and mtime still match `size_bytes`/`mtime_unix` goes to the OS trash (deleted if the trash is unavailable) and is acked `removed`; an edited copy is kept (`kept_modified`); no row or no file is `not_found`. An unchanged copy is only trashed or deleted once its bytes are known to exist elsewhere: `archive_copy_status = DONE` for an offline or online row, `upload_status = DONE` for an upload row. Until then (`PENDING`, `FAILED`, or a row that never had the step) the copy is kept and the removal is not acked, so it stays queued on the server while the drain keeps working on the row; the agent warns once per row per run, naming the pending step. The row is marked `AGENT_REMOVED` first, so the removal is never reported back as a user deletion. An unavailable `localEditRoot` (as above) acks nothing, so the removals stay queued. The status page shows the last pass.

## Edit inbox files (`inbox_files`)

Schema v9 adds the `inbox_files` table, separate from `queue_nodes`: one row per file of
`ingest.editInboxFolder`, keyed by path, with size, mtime, BLAKE3 and a state (`PENDING`, `SENT`,
`REJECTED`). The `PENDING` row is written before any network call. `SENT` rows are kept so an unchanged
file is never sent again; a `PENDING` or `REJECTED` row goes when its file leaves the folder. `prune`,
`queue-drain` and the queue counts do not read this table.

## Row garbage collection

`Drain` sweeps `queue.db` for rows nothing needs any more, at most once a day per process
(`queue.GCInterval`; the sweep stats each candidate's local copy, which is fine daily and wasteful
on every 5-second tick). A row is deleted only when it **finished successfully** (terminal and not
`FAILED`), was **created more than 90 days ago** (`queue.GCRetention`), and its **local edit copy is
gone**. So:

- pending rows (Drain's work list) and `FAILED` rows (waiting for an operator or `queue-drain
  -retry-failed`) are never collected, however old;
- a row whose local copy still exists is kept: it is what `prune` checks before deleting that copy,
  and what marks the name as the agent's own for later offline ingests. With `prune` disabled,
  rows are therefore collected only after the operator deletes the local copies themselves --
  deliberately conservative;
- the 90 days protect resume detection: a card ingested offline and re-inserted within that window
  is still recognised as a resume even if its local copies were pruned.

## A note on the archive-copy temp file and concurrent scans

`CopyToArchive` writes to a dotfile-prefixed temp name (`.<final-name>.branchdam-agent-tmp`)
**inside** the Tier-3 archive directory during the copy window, then renames into place --
same-filesystem-atomic, and the reason a leftover from a killed copy is unambiguous on restart (see
ordering invariant #2). branchDAM's `internal/indexer.Walk` does not skip dotfiles or any other
name pattern -- it reports every regular file `fs.WalkDir` finds, full stop. A server-side scan of
the archive location that happens to run while a copy is in flight will index the temp file as its
own `media_nodes` row; once the rename completes, that row's path no longer exists on disk and it
becomes `MISSING` on the next scan sweep -- permanently, since rows are never deleted (see
branchDAM's own schema invariants). This is inert (no data loss, no wrong lineage -- just a
noise row that shows up as `MISSING` in an audit view) but real: avoid scanning a Tier-3 archive
location while `queue-drain` is actively copying into it, or expect the occasional orphaned
`MISSING` row named after this pattern.

## Reconnect handshake

`Drain` calls `POST /api/v1/agent/handshake` once per pass, log-only. Per the plan's contract gap
2, this is **not** a resume mechanism: `lastProcessedEventUuid`/`clientVersion` are accepted and
never read server-side, `pendingEventsCount` is server-global (not scoped to this agent), and
`acknowledgedEventUuid` only ever names a `PROCESSED` row (silently skips a `FAILED` one). A
handshake failure never aborts the rest of the pass -- `queue.db` is the only source of truth for
what's outstanding.

The handshake is also how a rotated API key arrives -- see "Rotated API keys" below.

## Rotated API keys

When an operator rotates this device's key in branchDAM (`POST
/api/v1/companion/pairings/{id}/rotate`), the old key keeps working for a grace window and the
server hands the new key out on the device's next handshake: `currentKeyId` names the key the
request used, and `pendingRotation.sealedApiKey` carries the new key sealed for it (branchDAM's
`docs/agent-api.md`, "Key rotation delivery"). The first request made with the new key adopts it,
which revokes every older key at once. `internal/branchdam` (`keyrotation.go`) handles it inside
`Client.Handshake`, for every client built by `newServerClient` (`cmd/branchdam-agent/serverclient.go`:
the tray at startup and on settings reload, `ingest`, `queue-drain`):

1. **Open.** `OpenRotatedKey` opens the sealed value with the key the handshake authenticated with
   (AES-256-GCM, key = HMAC-SHA256(current key, `"branchdam-key-rotation-v1"`), `"v1:"` +
   base64(nonce || ciphertext || tag)). A value that does not open is ignored and logged; there is
   no other fallback. A plaintext `pendingRotation.apiKey` is never used.
2. **Store first.** `config.SetRotatedAPIKey` writes the new key as `server.apiKey` through the
   same surgical `yaml.Node` patch as the Settings menu (comments and other `${VAR}` placeholders
   survive; temp file + rename at 0600, now fsynced before the rename). If `server.apiKey` is a
   `${VAR}` placeholder, nothing is written: the agent logs a `Warn` telling the operator to set
   that environment variable to the new key (shown on branchDAM's Companion Pairing page) and
   restart before the old key expires, and stays on its current key.
3. **Then switch.** Only after the write succeeds does the client swap its in-memory key, and it
   adopts the new key at once with a second handshake (whose response `Handshake` returns).
4. **Fall back once.** If the server refuses the new key on its first use (`401`), the client goes
   back to the old key and retries that request with it; once the server accepts the old key it is
   written back to `config.yaml`, and the refused key id is not tried again in this process. An
   upload refused this way is not replayed (its body is a stream) but the next request goes out on
   the old key. Until some request on the old key is accepted, `config.yaml` still holds the refused
   key: an agent that exits in that window (say, right after a refused upload) starts on the refused
   key and gets `401`s, so let it make one more server request first; failing that, re-pair it with
   `branchdam-agent pair <branchdam-url>`. If both keys are refused, `config.yaml` keeps the new key
   and memory the old one, and the device has to be re-paired.

Commands that never handshake (`prune`, `luminar-sync`, `applephotos-sync`, `preflight`) build plain clients and pick
the new key up from `config.yaml` on their next run. A rotation the server cannot deliver (no
`BRANCHDAM_SECRET_KEY` on the server, so `sealedApiKey` is empty) is logged at `Warn` with the old
key's expiry: re-pair with `branchdam-agent pair` before then.

## Failure modes worth knowing about

- **Tier-0 location unconfigured server-side**: `EVENT_NODE_CREATED`'s `PostNodeCreated` call
  itself still succeeds (202 -- the payload isn't validated at enqueue time), but branchDAM's own
  drainer fails applying it (`ErrUnknownLocation`) and marks the *server-side* event `FAILED` after
  three retries, invisibly to the agent (contract gap 3). The agent's `queue.db` row stays
  `SUBMITTED` forever, `archive_copy` and eventually `rebase` still complete against the Tier-3
  path (a rebase of an *unknown* `NodeUUID`, since the Tier-0 create never actually landed, takes
  the `CREATED` branch -- see ordering invariant #4's failure mode, minus the "silent" part since
  in this case there was never a promoted-columns node to begin with). Net effect is worse than
  "just missing metadata": the `CREATED` branch's `InsertMediaNode` call stores only what the
  rebase body carries (`fastHash` and `fullHash`, the latter as an agent-asserted hash), so the
  node lacks every promoted column the Tier-0 create would have set. Symptom to look for:
  `queue.db` rows stuck `SUBMITTED` + `DONE` + `DONE` whose `media_nodes` counterpart has a
  `full_hash` but no camera/EXIF columns.
- **Genuinely offline for a long time**: every step backs off up to 5 minutes between attempts.
  `queue-drain -watch` (or repeated manual invocation, or the tray's own timer) is expected to be
  running continuously or periodically for the queue to actually drain once connectivity returns.

## Single writer once the tray is running (issue #32)

`branchdam-agent tray` now opens `queue.db` itself (unless `offline.queueEnabled: false`) and runs its
own drain and prune passes on independent timers (`offline.drainIntervalSecs`,
`prune.intervalMinutes`) via `internal/tray.Runner.TriggerDrain`/`TriggerPrune` -- see
`cmd/branchdam-agent/queueagent.go`. With the tray running, it is the one long-lived process
holding `queue.db` open, the same role `queue-drain -watch` used to play alone. Running
`queue-drain -watch` (or `prune -watch`) *alongside* a running tray is redundant, not unsafe:
`queue.Store`'s WAL journal mode plus `busy_timeout=5000` (see `internal/queue/store.go`) make
concurrent writers from two processes correct, just pointless double work. There is no new lock
file or exclusion mechanism -- this is a documentation note, not an enforced invariant.

`Runner.TriggerDrain` and `Runner.TriggerPrune` use deliberately different locking (see their doc
comments in `internal/tray/trigger.go`): drain uses its own dedicated mutex, entirely independent of
the ingest/self-update gate, so a 5s drain tick is never dropped during an ingest and never blocks
one either; prune shares that gate (via `TryLockIdle`) because it deletes from
`ingest.localEditRoot` while an ingest can be writing into it -- a hazard that only exists once
prune and ingest share a process, which `prune -watch` running standalone never had to guard
against.

## M2 gate: verifying this against a local branchDAM instance

1. Add a `TIER0_LOCAL_STAGING` location and a `TIER3_MASTER_ARCHIVE` (`readOnly: true`) location to
   a local branchDAM `config.yaml` (see `branchdam`'s `config.example.yaml` for the
   `storageLocations` shape). Both root paths just need to exist as empty directories.
2. With the branchDAM server **stopped**: `branchdam-agent ingest -config ... -card ... -offline`.
   Confirm the local copy exists, `queue.db` has one row with all three steps `PENDING`, and the
   archive path is untouched.
3. `curl -X POST .../api/v1/agent/rebase` for that row's `nodeUuid`/target path before starting the
   server (or before running `queue-drain`) -- confirm **400**, `no file exists there yet`.
4. Start the server. `branchdam-agent queue-drain -config ...`. Confirm `node_created` submits and
   `archive_copy` completes in the same pass, but `rebase` stays `PENDING` (dwell not yet elapsed).
5. Wait past `MinRebaseDwell` (4s) and run `queue-drain` again. Confirm `rebase` completes (200),
   and that the server's `media_nodes` row for that `nodeUuid` has `storage_location_id` pointing
   at the Tier-3 location, `file_path` at the Tier-3 path, and `full_hash`/`fast_hash` populated
   from the *original* `EVENT_NODE_CREATED` payload (proof the dwell gate worked -- a rebase that
   raced ahead of the Tier-0 create would show a `NULL full_hash` instead).

This exact sequence was run manually against a local `go run ./cmd/branchdam` during this PR's
development; see the PR description for the resulting `media_nodes` row.

## Direct HTTP Streaming Ingest vs. Offline Queue

Workstations connected over LAN or VPN can bypass local NAS storage mounts (`ArchiveRoot`) by using direct HTTP streaming ingest:

```sh
branchdam-agent ingest -config config.yaml -card /media/$USER/UNTITLED -upload
```

- **Online HTTP Streaming (`-upload`)**: Per file, the agent reads the card **once** into a
  temp file under `LocalEditRoot` (`.<name>.branchdam-agent-tmp`), computing BLAKE3 and FastHash
  as the bytes pass, and cache-defeating-verifies that copy. It then uploads the verified local
  copy -- never a second read of the card -- to `POST /api/v1/agent/upload` with `X-Blake3-Hash`
  and `Content-Length` set. The server checks the stored bytes against that hash (400
  `CHECKSUM_MISMATCH` otherwise) and answers a file it already has with `200 DEDUPLICATED`
  without receiving it. The agent refuses a returned `relativePath` that is empty, absolute,
  contains a backslash or has any `..` element, then renames the temp copy to
  `LocalEditRoot/relativePath`. An identical file already at that name (an earlier pass) is
  kept; a different one is never overwritten -- the file fails with an error naming it.
  - **No total timeout.** Uploads use their own HTTP client: connect and TLS handshake are
    bounded at 30s, the wait for the response after the body is sent at 5 minutes, and the body
    itself by an idle watchdog (`branchdam.DefaultUploadIdleTimeout`, 2 minutes without the
    transport taking a byte). The JSON calls keep their 30s `DefaultTimeout`.
  - **Signing.** A body up to 16 MiB (`branchdam.UploadSignMaxBytes`) carries
    `X-Timestamp`/`X-Nonce`/`X-Signature` like every other agent request. A larger one is sent
    with the API key only: the signature covers the whole body, which would have to be held in
    memory, and the server buffers a signed body the same way and refuses one over
    `agent.signedMaxBodyBytes` (16 MiB by default) -- which is why its default
    `agent.skipSignaturePaths` exempts `/api/v1/agent/upload`.
  - **Sidecars** (`.xmp`, `.srt`) are handled immediately after their master in all ingest modes.
    An operator stop lets the current master and its sidecars finish. Parent context cancellation
    starts no further files. In copy-to-archive and offline mode, a sidecar is placed with its
    master's camera model and capture time (the master's mtime when it has none), so the path
    template renders both into one directory. In upload mode, sidecars carry their master's camera
    model, capture time and final (possibly server-suffixed) stem, so the server's
    naming template puts them next to the master under the master's name -- the server pairs
    XMP and DJI telemetry sidecars only within one directory and stem. The server accepts every
    extension on this endpoint; sent with its own metadata, a sidecar used to land in an
    `unknown_camera` folder, detached. A sidecar whose master failed in the same pass is held
    back with an error. Orphan sidecars are handled after the walk.

- **Offline Field Ingest (`-offline`)**: Used when disconnected from the server. Writes the local NVMe copy immediately and persists queue state to `queue.db`. On reconnect, `queue-drain` submits `EVENT_NODE_CREATED`, copies files to the archive, and rebases paths.

### Upload mode on a metered connection

With `ingest.pauseUploadOnMetered: true` and a metered (or unprobeable) link, the upload and its
sidecars are skipped: the verified local copy is placed under the agent's own `pathTemplate`
(collision-suffixed like dual-write mode) and, with the queue on (the default), recorded in
`queue.db` as an `origin = UPLOAD` row (below). The file is then reported **Queued** -- success,
the summary is OK and the card can auto-eject, as in offline mode -- because nothing depends on the
card any more. Without a queue, or when the insert fails (logged at WARN), the file is reported
**Deferred** as before: the summary is not OK, the card is not ejected, and re-inserting it is the
only retry. Re-inserting the card while still metered finds the copy (identical bytes at the planned
name) and reuses it rather than failing on the existing file -- and the pending row that claims
it, rather than inserting a second. On an unmetered link a re-insert uploads from the card itself,
and the server's `relativePath` decides the final name: when
that differs from the deferred copy's (a server collision suffix, or a camera model the server
probed itself), the deferred copy is moved there -- only if it still holds exactly the uploaded
bytes (full BLAKE3) and nothing is at the server's path yet. A sidecar's copy is found under the
card's name as well as under its master's new stem. When the server's path is already taken, the
verified copy stays where it is, the fresh one is placed at the server's path, and a WARN names
both (one WARN per verified copy found). Each candidate name is also swept through the collision
suffixes a deferred copy takes when its name was taken (`_2`, `_3`, ...), so a suffixed deferred
copy is found too; a single absent suffix does not end the sweep (a hand-deleted `_2` must not
strand a live `_3`), a run of absent suffixes ends the sweep. The lookup compares only a
regular file of the uploaded size against the hash already computed, so the card is not read
again.

### Upload mode when the server is unreachable

In upload mode (`ingest.uploadStream: true`) a server that cannot be reached never costs a file. It
is held back exactly like a metered one (above) -- the verified local copy is kept under the agent's
own `pathTemplate` and recorded as an `origin = UPLOAD` row that Drain sends later -- with its own
reason (`ingest.HoldUnreachable`; the file's `SkipReason` reads "server unreachable -- queued,
uploads automatically"). Two ways in:

- **Down at card insert.** The tray probes the server (`Hello`, 2 seconds) before an ingest. In
  upload mode a failed probe runs `IngestCard` under `ingest.WithUploadHold(HoldUnreachable)`:
  every file is read from the card once into a verified local copy and queued, without any upload
  attempt. `IngestCardOffline` -- NAS mode's offline ingest, which needs `ingest.archiveRoot` and
  `offline.tier0ContainerRoot` -- is never used in upload mode.
- **Drops mid-card.** An upload that fails transport-class (`branchdam.IsTransportError`: no HTTP
  response at all -- dial, DNS, TLS, connection reset, the upload idle watchdog, a deadline -- or a
  502, 503 or 504) does not delete the verified temp copy. It is placed where a deferred copy goes
  (collision-suffixed by comparing against the temp copy, so the card is not read again) and
  queued. The pass then latches unreachable: every later file and sidecar of the card is held at
  once instead of each waiting out its own timeout, so only one upload is attempted after the first
  transport error. Everything else still fails the file as before and queues nothing:
  `ErrUploadHashMismatch` (and the server's 400 `CHECKSUM_MISMATCH`), every fatal classification,
  401/403, 429, and other 4xx and 5xx statuses.

A redirect (`branchdam.RedirectError`) is held the same way, from either entry, under its own
reason, `ingest.HoldRedirected`: the file, the summaries and the tray tooltip say the server
redirects and `server.baseUrl` needs correcting. It is never waited out; queued rows stay pending
and are sent once the URL is corrected.

Sidecars follow their master exactly as for a metered deferral: a sidecar of a held master is held
too, and its row links to the master's (`MasterNodeUUID`). Queued files are success -- the summary
is OK and the card may be ejected. The window's last-ingest summary and the tray notification show
the count per reason ("3 queued -- server unreachable, uploads automatically"), and while queued
work waits on a server the last probe could not reach the tray tooltip ends in "upload paused
(server unreachable)". Without a queue (`offline.queueEnabled: false`), or when the insert fails,
the file is **Deferred** instead: the copy is kept, the card is not ejected, and re-inserting it is
the only retry.

The queue is on by default: with `offline.queueDbPath` empty it is `queue.db` in the agent's config
directory (the agent config directory, next to the default `config.yaml`;
`config.Config.QueueDBPath()` resolves it), and
`offline.queueEnabled: false` turns it off. `offline.tier0ContainerRoot` is required only in NAS
mode with an explicit `queueDbPath` (the tray refuses to start, and a settings reload is refused,
without it); NAS mode on the default queue keeps its online ingest and simply has no offline
fallback until a Tier-0 root is set.

The tray's drain timer keeps running while probes fail. A drain pass whose upload hits a
transport-class error stops sending further rows in that pass: that row counts one attempt with the
usual backoff, the rest wait for the next pass, so no row is retried in a tight loop and a pass does
not wait out one timeout per row against a server that is down. Once the server is back, Drain
uploads the rows and moves each copy to the server's `relativePath`.

#### Queued uploads (`origin = UPLOAD`, schema v4)

Upload mode has no `EVENT_NODE_CREATED` to persist -- the server registers the node inside the
upload request -- so an `UPLOAD` row has a different shape from the three-step rows above. It has
one step, `upload_status` (`PENDING` → `DONE` \| `FAILED` \| `TRASHED_ON_SERVER`; the last is terminal: the server answered `DEDUPLICATED` with `lifecycleState: TRASHED`, so the file is kept locally, never retried or pruned, and a later live upload of the same file moves the row to `DONE`); `node_created`, `archive_copy` and
`rebase` are `SKIPPED` from insert (the server writes the archive copy during the upload).

- **Key.** `node_uuid` stays `NOT NULL UNIQUE`: an `UPLOAD` row gets a client-minted UUID that is
  never sent to the server. The server's own `nodeUuid` and `relativePath` are recorded in
  `server_node_uuid` / `server_relative_path` once the upload is accepted.
- **Inputs.** The row carries what the upload request needs and the card is no longer there to
  supply: `upload_name` (`X-Filename`), `camera_model`, `capture_timestamp`, `source_path_hash`,
  the BLAKE3 and size of the local copy, and `local_edit_root` (where the copy moves afterwards).
- **Sidecars.** A sidecar's upload name derives from its master's *final* name, which is only known
  after the master uploads (the server may collision-suffix it). A sidecar row therefore links to
  its master's row (`master_node_uuid`, `sidecar_tail`, `sidecar_by_name`) and Drain names it from
  the master's `server_relative_path` -- the same rule as a card re-insert. A sidecar whose master
  was deferred *without* a row is not queued either: a row would upload it detached.
- **Resume URL (schema v5).** `upload_resume_url` holds the tus upload URL
  (`…/api/v1/agent/uploads/tus/<id>`) of a `PENDING` row's upload in progress, so a resumed Drain
  can continue it after a restart; `''` means "no upload in progress" and is what every row
  written before v5 migrates to. `SetUploadResumeURL` writes it only on a `PENDING` upload row and
  errors when no row matched; `ClearUploadResumeURL` empties it and is idempotent;
  `MarkUploadDone`, `MarkUploadFailed` and the upload reset of `ResetFailed`/`ResetFailedNode` empty
  it in the same `UPDATE`, so a `PENDING` row's URL is either live or empty. *Rollback:* an older
  binary on a v5 database ignores the column, so a row it finishes with its own `MarkUploadDone`
  keeps its URL on a `DONE` row. That is harmless: nothing reads the URL of a non-`PENDING` row,
  and the server reclaims the partial upload after 24 h.
- **Target archive (schema v6).** `storage_location_id` records the Tier-3 target chosen at ingest
  (`ingest.uploadTargetLocationId`); `Drain` sends that instead of the current setting, and `0`
  (every row written before v6) means the server default. A duplicate is still resolved by BLAKE3
  alone, so a file the server already holds is reported at its existing node, whichever archive
  that node lives in.
- **Drain's upload phase** runs last in a pass, for `MEDIA` and `SIDECAR` rows alike. A row is held
  back while a sidecar's master is still `PENDING` (including while it backs off) and fails with it
  if the master `FAILED`. Before streaming it re-stats the local copy: a size or mtime that differs
  from the baseline recorded at enqueue (the same one `prune` re-checks), or a missing file, fails
  the row -- the recorded BLAKE3 would no longer describe the bytes. The upload sends that BLAKE3 in
  `X-Blake3-Hash`; on an `UPLOADED` answer the response's hash must match, while a `DEDUPLICATED`
  completion skips that check (the server's hash may differ or be empty when the existing node was
  rewritten in place); on any other status a missing hash counts as a mismatch. A transient error
  (network, 5xx, a stalled upload, or a 2xx answer with no `nodeUuid`, which is not an upload
  response) backs off like the other steps; a hash mismatch or a fatal HTTP classification (same
  classifier as rebase) is `FAILED`, which `queue-drain -retry-failed` and the tray's Retry reset.
  The server's `CHECKSUM_MISMATCH` (tus: `ERR_CHECKSUM_MISMATCH`) is not fatal: the bytes were
  damaged on the way, so the row backs off and sends them again (a dead tus upload is DELETEd and
  the next attempt creates a new one).
  `200 DEDUPLICATED` is success once the local copy re-hashes to that BLAKE3 (#401): the server
  answers a hash it already holds before reading the body, so no byte of the copy was checked, and
  the size/mtime baseline misses a same-size rewrite. The re-hash (`Verify`) runs only on a
  `DEDUPLICATED` answer; a mismatch fails the row and leaves the copy in place, and a read error
  backs off like a transient upload error.
- **After the upload** the local copy moves to `local_edit_root/<relativePath>`, never overwriting:
  if something is already there, or the move fails, the copy stays where it is, a WARN is logged,
  the upload still counts, and the row records the path the file is *actually* at.
- **Timeout.** The tray's drain pass has a two-minute deadline, which suits the quick phases but
  would cancel any longer archive copy or upload and retry it forever. Both are bounded by the tray's
  own lifetime instead (`ingest.WithUploadContext`; `queue-drain` passes its Ctrl-C context), and an
  upload also by the client's idle-stall and response-header timeouts. A copy cancelled that way
  counts no attempt and no further copy starts. Copy results and the closing bookkeeping are recorded
  on contexts that outlive the deadline, so finished work is never lost; a pass that has spent its
  deadline leaves the rebases to the next one.
- **Metered.** The tray skips the whole drain pass on a metered link, and both the tray and
  headless `queue-drain` also pass a gate (`ingest.WithUploadGate`; the tray's is
  `Runner.UploadGate`) that holds queued uploads back while the link is metered or the probe fails,
  checked before each upload. A pass that starts unmetered therefore stops sending as soon as the
  link turns metered: the upload in flight finishes, the rest stay `PENDING` with no attempt
  counted. Both apply the metered check only with `ingest.pauseUploadOnMetered` set. The tray's
  gate also holds while the tray is paused: Pause never cancels the upload in flight, but a pass
  already running sends no further queued uploads.
- **Re-insert races.** A card re-insert can upload the same file while Drain streams it (Drain holds
  no ingest gate, so a long upload never blocks a card). Closing a row is a compare-and-set on
  `upload_status = PENDING` (`MarkUploadDone`): whichever finishes second leaves the local copy
  alone, and Drain re-reads the row before moving anything. A re-insert that uploads the file also
  closes a row Drain had given up on (`FAILED`), so it does not stay in the failed list. A *metered*
  re-insert over such a row re-queues it instead of adding a second row for the same copy -- but only
  while the copy still has the size and mtime recorded for it; if it changed, the file stays
  `Deferred` and the card remains the other copy. The server deduplicates by hash, so a
  double upload cannot corrupt bytes.
- **Prune and GC.** `prune` only considers `OFFLINE` rows (an allowlist, `upload-ingest=` in its
  report counts the skips): an `UPLOAD` row's local copy is the only copy off the card until the
  upload is confirmed, and afterwards still not an offline ingest's to delete. A row with a
  `PENDING` upload is not terminal, so the daily GC never collects it, however old -- and a finished
  master row is kept while an unfinished (`PENDING` or `FAILED`) sidecar row links to it, since only
  that row remembers the server-assigned name the sidecar is uploaded under.
- **Counts.** A `PENDING` upload counts as "waiting to upload" (`AwaitingUpload`, `PendingBytes`); a
  `FAILED` one counts in `Failed` and appears in the tray's failed-rows list with step `upload`.

#### Resumable uploads (tus)

A file of at least `ingest.resumableUploadMinBytes` (default 256 MiB when `0` or unset; a negative
value disables this) goes through branchDAM's tus endpoint (`/api/v1/agent/uploads/tus`,
branchDAM `docs/agent-api.md` §4.1) instead of one `POST /api/v1/agent/upload`, so a dropped
connection or a stalled mount resumes from the server's offset instead of starting over. Smaller
files keep the single-request upload. Both paths read the verified local copy, opened afresh and
seeked to the offset for every `PATCH` -- never the card (invariant 1) -- and send its BLAKE3 as
the upload's `blake3` metadata.

- **Pre-screen (`tusPreScreen`, invariant 16).** A single-request upload is deduplicated before the
  server reads the body, but a tus upload only at completion. So before *creating* a tus upload,
  online and queued, the agent asks `check-content` with the BLAKE3 alone. A definitive `found` with
  a node in a live state and a safe `relativePath` is handled as a `200 DEDUPLICATED`: no tus
  request is sent, and the copy is placed (or the row finished) as for any completion. Anything
  else falls through to the tus upload: an error, a timeout, not found, `possibleMatch` alone, or no
  `relativePath` (a server without branchdam#832). The request is bounded by
  `ingest.preflightTimeoutSecs` (5 s online, 2 s in Drain; `-1` disables it), and a transport
  error, `404`/`501`, `401`/`403` or `429` skips it for the rest of the pass. A queued row with a
  saved URL resumes without asking. A queued hit is accepted only after the local copy is re-hashed
  (`Verify`) against the row's recorded BLAKE3; a mismatch fails the row without sending it, and
  only a read error falls through to the tus upload, whose server-side hash check decides.
- **Queued uploads (`drainUploadOne`) resume across passes and restarts.** The upload is created and
  its URL written to the row's `upload_resume_url` (`SetUploadResumeURL`) *before* the first byte is
  sent (invariant 3); if that write fails the upload is DELETEd and the row is retried next pass
  without counting an attempt. A later pass -- in the same process or after a restart -- asks the
  server for its offset (`HEAD`) and sends only the rest. A transient error (network, stall,
  401/429/5xx) backs off like the single-request upload and keeps the URL.
- **Online uploads (`IngestCard` in upload mode) hand an interrupted upload to the queue.** After a
  transient error the agent re-reads the offset once and sends the rest once. If that fails too with
  a transport-class error (`branchdam.IsTransportError`: the file is held, the verified copy kept
  and queued), the partial is *not* DELETEd: its URL goes onto the new `UPLOAD` row, in the same
  insert (`queue.NewRecord.UploadResumeURL`), so the drain `HEAD`s it and sends only the rest. If no
  row takes the URL (no queue, the insert fails, another row already owns the copy) the upload is
  DELETEd instead, so a URL is never left on the server with nothing pointing at it. Any other
  error (a rejection, a hash mismatch) still DELETEs the upload and fails the file.
- **Expiry.** The server forgets a partial upload after 24 h idle; its URL then answers `404`. The
  agent clears the URL and creates a fresh upload, once per attempt.
- **Cap.** A device may hold at most 8 partial uploads (`429` beyond that, handled as a transient
  error). The agent therefore DELETEs every upload it gives up on: one the server rejects for good
  (`400`/`403`/`413`, which also fails the row; `403` `ACCOUNT_DISABLED` is the exception, see
  the disabled-account paragraph above), an online one no queue row could take, and a
  queued one whose local copy changed or vanished (the row fails, as for a single-request upload).
- **Lost completions.** The final `PATCH` makes the server ingest the file before it answers. If
  that answer is lost, a retried `PATCH` (or a `HEAD` showing every byte held) completes without the
  result headers. The agent then looks the node up with `check-content` on the BLAKE3: only a
  definitive `found` match with a node in a live state completes the upload; otherwise the row stays
  `PENDING` with its URL and asks again next pass. No byte is sent on that path, so the server's hash
  check never covers the local copy: the match is accepted only after `Verify` re-hashes the copy
  against the BLAKE3 the upload was sent under (#393). A mismatch (a same-size rewrite the
  size/mtime tripwire misses) forgets the URL and fails the row -- online, the file reports an
  error -- and the copy is never moved to the server's path; a read error leaves the row `PENDING`
  with its URL for the next pass. It never sends another `PATCH` for an upload the server already
  holds in full. Every completion -- normal, deduplicated or found by hash -- goes through the same
  completion path: the response BLAKE3 check (for `UPLOADED` answers; `DEDUPLICATED` skips it and
  re-hashes the local copy instead), `MarkUploadDone` (which clears the URL) and move as a
  single-request upload.
- **Older servers.** A server without tus answers the create `404`/`405`; the agent uses the
  single-request upload for that file and the rest of the pass (one IngestCard or Drain pass, not
  for good, so an upgraded server gets tus on the next pass). A server without branchdam#832 sends no
  `X-Relative-Path` (and no `relativePath` from `check-content`): a queued copy then stays where it
  is (WARN), and an online copy is placed at the agent's own planned path (WARN) rather than thrown
  away -- the node is uploaded either way.


### Upload mode when the server's disk is full

branchDAM's handshake carries `ingestTarget {freeBytes, totalBytes, lowSpace}` (the disk uploads
land on) and the server answers a write it cannot fit with `507 STORAGE_FULL`. The agent keeps
every file and never burns a retry on it:

- **Before a run.** An upload-mode `IngestCard` with no hold in force sizes the card (the same walk
  that feeds the run progress), reads `ingestTarget` with one handshake (10 seconds) and refuses to
  start -- before any copy or upload -- when the card is larger than `freeBytes` minus
  `ingest.ServerSpaceMargin` (1 GiB, the margin the server keeps too). The error and a tray
  notification say how much the run needs and how much is free. It fails open: a failed handshake or
  a server with no `ingestTarget` (older, or its disk unreadable) means "unknown", never "full".
- **During a run.** A 507 (`branchdam.IsStorageFull`: the `STORAGE_FULL` code, or a plain-text tus
  body starting with it) is held like an unreachable server, with its own reason
  (`ingest.HoldStorageFull`): the verified copy is queued as an `origin = UPLOAD` row with no attempt
  counted, and the pass latches so the rest of the card is queued without another request. The
  tray reports the import run to `PUT /api/v1/agent/imports/{runId}` as `paused`, with
  `currentPhase` "paused: server storage full" (the report has no reason field), instead of
  `finished`.
- **Draining.** Drain reads `ingestTarget` from its handshake: with free space inside the margin it
  skips the upload phase (`DrainStats.StorageFull`); a 507 on a queued upload stops the pass and
  counts no attempt and no backoff. A later pass whose handshake shows room sends the rows -- that
  is the resume, and "Drain queue now" is the manual retry.

The tray's Overview shows the server's free space (`Status.ServerStorage`, from the last drain
pass) next to the working-copy figure.

### Upload in place (`ingest -in-place`, no local copy, never queued)

"Import from folder…" in the tray and window, and `ingest -in-place`, can upload a folder from where
it sits (`ingest.WithInPlace`). Per file the engine hashes the source once (BLAKE3 and FastHash,
no write), asks `check-content` and skips a file the server holds (reported as deduplicated), and
otherwise uploads the source itself -- one request or tus, chosen by `resumableUploadMinBytes` as
usual -- with `X-Blake3-Hash`. It then re-`stat`s the source: a changed size or mtime fails that
file, not the pass. Sidecars keep their pairing and follow their master's server name.

Nothing is created under `localEditRoot` (no temp file, no rename, and no tus resume state: the
upload URL is never recorded), and the source is only ever opened for reading.

**It is not queued.** The source is not a verified copy the agent owns, so none of the holds above
(metered link, unreachable server, full server) writes a row. Each such file is reported
`Deferred` -- "not uploaded ... run the import again later" -- and the tray notification says to
run the import again. A transport error or a 507 latches the pass like an unreachable server, so
the remaining files are reported without a request each. Running the import again uploads only the
files the server does not hold yet, through the same `check-content` lookup.

`prune` only acts on `queue.db` rows, so it never touches in-place files, and the catalog
integrations (Luminar, Apple Photos) already find files by content hash through `check-content`,
so no source path is recorded in `queue.db` or the node index. In place is upload mode only, and
only for a folder: a detected card always copies.

## Soft-Delete Trash Buffer Lifecycle

When an agent emits `EVENT_NODE_DELETED` (or when files are deleted from the DAM):
1. **Gallery Purge**: The asset is immediately removed from live UI indexing and Immich gallery libraries.
2. **Buffer Isolation**: The server relocates the master file into the `.trash/` directory under `TIER3_MASTER_ARCHIVE` rather than permanently unlinking it from disk.
3. **30-Day Safety Window**: The server's background prune worker retains `.trash/` files for 30 days (governed by `trash.retentionDays`), protecting against accidental deletions before final unlinking.
