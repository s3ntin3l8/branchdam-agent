# Apple Photos library — schema mapping and verification record

`internal/applephotos` reads an Apple Photos library read-only and, in branchDAM's graph, links:

- each edited photo's full-size render to its untouched original, as an `EVENT_EDGE_ATTACHED`
  `DERIVED_FROM` edge (tier 2, confidence 0.89, resolver `apple_photos_library`; issue #46);
- each Live Photo's video half to its still, as a `DERIVED_FROM` edge (tier 1, confidence 1.00,
  resolver `apple_photos_live_photo`; issue #397, see [Live Photos](#live-photos)).

It runs as `branchdam-agent applephotos-sync` (`cmd/branchdam-agent/applephotossync.go`) and
follows the `luminar-sync` pattern ([`luminar-catalog.md`](luminar-catalog.md)).

## Verification record

| Date | macOS | Photos `PLModelVersion` | `LibrarySchemaVersion` | Library size | Notes |
|---|---|---|---|---|---|
| 2026-12-04 | 26.6.2 (25G83) | 19607 | 5001 | 437 library assets, 1004 shared-album assets | Read from a copy of a real library; one edited JPEG confirmed after an edit in Photos.app |

The schema facts below were read from a **copy** of the library, for inspection only. The agent
itself never copies it (see "Opening the database").

**If you validate against another macOS or Photos version, add a row to the table above** and
bump `SchemaMappingVersion` (`internal/applephotos/query.go`, currently `photos-model19607`) if
anything the query or the path rules depend on changed. Every edge's `evidenceJson` carries that
version, so a later correction can find the edges a given mapping produced.

## Library layout

- **Bundle:** `~/Pictures/Photos Library.photoslibrary/` (the `-library` default).
- **Database:** `database/Photos.sqlite`, in WAL mode with a live `-wal`/`-shm` while Photos runs.
- **Original:** `originals/<ZDIRECTORY>/<ZFILENAME>`. `ZFILENAME` is always `<ZUUID>.<ext>`, and
  `ZDIRECTORY` is the UUID's first character. All 50 sampled files existed. Originals are stored
  unchanged (size equals the import), so an original has the same BLAKE3 as the file branchDAM
  ingested from the card or phone.
- **Full-size edited render:** `resources/renders/<ZDIRECTORY>/<ZUUID>_1_201_a.<ext>`. It is a
  real full-size JPEG at the original's dimensions and keeps the EXIF, including GPS. Next to it
  is `<ZUUID>.plist`, the adjustment data, which is not a media file and is ignored.
  - The extension is **not fixed**: a JPEG original rendered to `.jpeg`, and a HEIC original's
    render extension is unobserved. The agent lists the directory for `<ZUUID>_1_201_a.*` and
    requires **exactly one** regular file: none is "render missing", more than one is
    "render ambiguous". It does not use `filepath.Glob`, which would misread `[` in a library path.
- **Shared albums** (`ZBUNDLESCOPE=2`) live under `scopes/cloudsharing/data/…`, have no master
  resource row, and 14 of 50 sampled files were missing. They are excluded.
- **Live Photo video half:** `originals/<ZDIRECTORY>/<ZUUID>_3.mov`, next to the still. See
  [Live Photos](#live-photos).

## Schema (`internal/applephotos/query.go`)

Tables and columns `DefaultLibraryQuery` and `LivePhotoQuery` read (`RequiredColumns`):

| Table | Column | Meaning |
|---|---|---|
| `ZASSET` (not `ZGENERICASSET`; 135 columns) | `Z_PK`, `ZUUID`, `ZDIRECTORY`, `ZFILENAME` | Identity and path parts |
| | `ZKIND` | 0 photo, 1 video |
| | `ZKINDSUBTYPE` | 2 = Live Photo (read by `LivePhotoQuery` only) |
| | `ZMEDIAGROUPUUID` | Set only on Live Photos; carried into the Live Photo evidence as `mediaGroupUuid`, never filtered on |
| | `ZDATECREATED` | Seconds since 2001-01-01 UTC; add `978307200` for Unix time. Carried into the evidence as `dateCreatedUnix` |
| | `ZADJUSTMENTSSTATE` | Non-zero = edited. There is **no** `ZHASADJUSTMENTS` column |
| | `ZTRASHEDSTATE`, `ZHIDDEN` | Carried into the evidence, never filtered on |
| | `ZBUNDLESCOPE` | 0 = the user's library, 2 = iCloud Shared Album |
| `ZADDITIONALASSETATTRIBUTES` (joins on `ZADDITIONALASSETATTRIBUTES.ZASSET = ZASSET.Z_PK`) | `ZORIGINALFILENAME` | Import name, e.g. `IMG_1234.HEIC` |
| | `ZEDITORBUNDLEID` | The editor, e.g. `com.apple.Photos`; carried into the evidence |
| `ZINTERNALRESOURCE` (joins on `ZINTERNALRESOURCE.ZASSET = ZASSET.Z_PK`; stores **no path**) | `ZRESOURCETYPE`, `ZDATASTORESUBTYPE`, `ZVERSION`, `ZRECIPEID` | Which resource a row is |
| | `ZLOCALAVAILABILITY` | 1 = the file is on this disk |
| | `ZDATALENGTH` | The file's size |

Other verified facts, not read by the query:

- `ZADDITIONALASSETATTRIBUTES.ZORIGINALFILESIZE` equals the on-disk original's size for every asset.
- `ZADDITIONALASSETATTRIBUTES.ZORIGINALSTABLEHASH` is an opaque Apple fingerprint (21 bytes,
  base64, not SHA-1). It cannot be recomputed, so it is not used for node matching.
- After an edit, the full-size render row's `ZFINGERPRINT` equals
  `ZADDITIONALASSETATTRIBUTES.ZADJUSTEDSTABLEHASH`.
- `ZADDITIONALATTRIBUTES` and `ZSAVEDASSETTYPE` exist on `ZASSET`; neither is needed here.

Resource rows, per edited asset:

| Row | Selected by | Notes |
|---|---|---|
| Original master | `ZDATASTORESUBTYPE=1`, `ZVERSION=0`, `ZRECIPEID=0`, `ZRESOURCETYPE` 0 (photo) or 1 (video) | Stays at `ZVERSION=0` after an edit; the `originals/` file keeps its size and mtime |
| Full-size render | `ZRESOURCETYPE=0`, `ZDATASTORESUBTYPE=2`, `ZVERSION=2` | Observed with `ZRECIPEID=65938`, but selected **without** the recipe id, which may vary by size |
| Thumbnail (ignored) | `ZDATASTORESUBTYPE=5`, `ZVERSION=2` | 360×480, not local |

The query returns one row per edited library photo: `ZBUNDLESCOPE = 0 AND ZKIND = 0 AND
ZADJUSTMENTSSTATE != 0`. Each resource is read through an aggregated subquery (row count, any
local), so an asset never fans out into several rows and is never dropped for lacking a resource
row. A count other than exactly 1, or a resource that is not local, is a counted skip in Go.

v1 handles photos only (`ZKIND=0`). Edited videos, the rendered video half of an edited Live
Photo, and edits by a third-party editor extension were not observed. (A Live Photo's two
*originals* are paired separately; see [Live Photos](#live-photos).) A third-party
`ZEDITORBUNDLEID` is still processed, and its value rides in the evidence.

## Matching by content, not by path

Photos keeps its own copies inside the bundle, so a `internal/nodeindex` path lookup never matches
them. Both ends are resolved by content instead:

1. BLAKE3 (lowercase hex) of the file, with the same `github.com/zeebo/blake3` package
   `internal/ingest` uses for `fullHash`.
2. `GET /api/v1/agent/check-content?fullHash=<hex>` through `(*branchdam.Client).CheckContent`.
3. Only `found` with a non-empty `nodeUuid` in a live `lifecycleState` (`ACTIVE` or `HIDDEN`, or
   none from an older server) resolves. A `MISSING`, `ARCHIVED` or `TRASHED` node counts as
   unresolved, and `possibleMatch` alone never resolves.

A digest is kept in memory for as long as the file's size and mtime stay the same, so the tray's
later passes read only new and changed files. The server is still asked on every pass, because a
node's state can change. Each render directory is listed once per pass.

An edge is emitted only when **both** the original and the render resolve. branchDAM's
`applyEdgeAttached` resolves both node UUIDs, and an unknown UUID silently burns the event's retry
budget ([`luminar-catalog.md`](luminar-catalog.md), "Node resolution scope"). A render resolves
only if branchDAM already holds that exact file, e.g. an export that was ingested, so expect few
edges. The render is hashed only after the original resolves.

`-dry-run` still hashes and calls check-content (read-only); it only skips the POST. So it needs
`server.baseUrl`/`server.apiKey` in config, unlike `luminar-sync -dry-run`.

### Outcome counts

Every edited asset lands in exactly one bucket, checked in this order:

| Bucket | Meaning |
|---|---|
| original missing or not local | not exactly one master row, the master is not local, or the `originals/` file is absent |
| render ambiguous | more than one render row, or more than one render file |
| render missing | no render row, the render is not local, or no `<ZUUID>_1_201_a.*` file |
| original unresolved | branchDAM has no live node with the original's BLAKE3 |
| render unresolved | branchDAM has no live node with the render's BLAKE3, or it resolves to the original's own node |
| emitted | edge posted (or, in a dry run, would have been) |
| error | an I/O error other than "not found", a check-content failure, a validation failure, or a failed POST |

So, after a complete run, `edited = emitted + every skip + errors`. Any error makes the command exit non-zero.

### Evidence

`evidenceJson` holds `schemaMapping`, `libraryPath`, `assetUuid`, `originalFilename`,
`originalPath`, `renderPath`, `matchRule: "photos-adjustment"`, `editorBundleId`,
`dateCreatedUnix` (the asset's capture time, `ZDATECREATED` as Unix seconds), `trashed` and
`hidden`. Every payload passes `branchdam.ValidateEdgeAttached` before it is sent (and in a dry
run).

## Live Photos

A Live Photo is two files, a still (HEIC/JPEG) and a short `.mov`. `applephotos-sync` links the
video half to its still in the same pass as the edit edges. `-live-photos` (default on) controls
it; `-live-photos=false` skips the pairing entirely: no query, no hashing, no counts, and the
summary says the pairing was skipped. `-dry-run` covers both kinds of edge, and the summary has
one line per kind.

### Verified layout

Verified 2026-12-04 on macOS 26.6.2, Photos `PLModelVersion` 19607, from a copy of a real library
(the same verification-table row as above):

- **Asset row:** `ZASSET` has `ZKIND=0`, `ZKINDSUBTYPE=2`, `ZPLAYBACKSTYLE=3` and `ZMEDIAGROUPUUID`
  set. Only Live Photos had `ZMEDIAGROUPUUID` set. `ZPLAYBACKSTYLE` is not read.
- **Still:** `originals/<ZDIRECTORY>/<ZFILENAME>` (`<ZUUID>.<ext>`). Its master
  `ZINTERNALRESOURCE` row has `ZRESOURCETYPE=0`, `ZDATASTORESUBTYPE=1`, `ZVERSION=0`.
- **Video half:** `originals/<ZDIRECTORY>/<ZUUID>_3.mov` (checked with `ls` on 3 Live Photos). Its
  `ZINTERNALRESOURCE` row has `ZRESOURCETYPE=3`, `ZDATASTORESUBTYPE=18`, `ZVERSION=0`,
  `ZRECIPEID=0`, and `ZDATALENGTH` equals the `.mov`'s size (a mismatch is logged as a warning,
  not a skip).
- Rows with `ZRESOURCETYPE=3` and `ZDATASTORESUBTYPE` 6 or 7 (recipes 131275/131277) are non-local
  video derivatives. They are ignored.
- `ZLOCALAVAILABILITY=1` means the file is local.
- Both originals are stored as imported, so their BLAKE3 equals that of the same files ingested
  elsewhere (e.g. by branchdam-mobile).

`LivePhotoQuery` (`internal/applephotos/query.go`) returns one row per library Live Photo:
`ZBUNDLESCOPE = 0 AND ZKIND = 0 AND ZKINDSUBTYPE = 2`, edited or not. The still master is selected
by `ZRESOURCETYPE=0, ZDATASTORESUBTYPE=1, ZVERSION=0`; the video half by
`ZRESOURCETYPE=3, ZDATASTORESUBTYPE=18, ZVERSION=0`. Each is read through an aggregated subquery
(row count, any local, and the video's `ZDATALENGTH`), as `DefaultLibraryQuery` does.

Unlike `DefaultLibraryQuery`'s original-master subquery, the still-master subquery has **no**
`ZRECIPEID=0` filter, on purpose: the verified layout pins the still's master by type, subtype and
version only, and its recipe id was not recorded. A second matching row would make the count 2,
and the pair is then counted as still missing, never guessed. Add the filter only once a real
library shows the still's master carries `ZRECIPEID=0`.

Not covered: the rendered video half of an **edited** Live Photo (its layout was not observed),
shared-album Live Photos (`ZBUNDLESCOPE != 0`), and Live Photos whose halves were imported as
separate assets.

### Edge: matching branchdam-mobile's convention

branchdam-mobile already links Live Photo halves (iOS: `LivePhotoExtractor.swift`, resolver
`ios_apple_live_photo_video`; Android Motion Photos through `MOTION_PHOTO_CONTAINS` →
`DERIVED_FROM`). Both emit the **video as `DERIVED_FROM` the still at confidence 1.00**, and the
agent does the same:

| Field | Value |
|---|---|
| `relationshipType` | `DERIVED_FROM` |
| `sourceNodeUuid` | the still's node (the graph parent) |
| `targetNodeUuid` | the video half's node (the child) |
| `tier` / `confidence` | `1` / `1.00` |
| `resolver` | `apple_photos_live_photo` |

Tier 1 at 1.00 is not a heuristic: Photos records both files as resources of the one asset, and
branchDAM auto-accepts tier 1 at ≥ 0.90. The edit edges stay at tier 2 / 0.89, consistent with
mobile, which never auto-emits in-phone edits.

branchDAM has no Live Photo logic of its own, and its `media_edges` table is
`UNIQUE (source_node_id, target_node_id, relationship_type)` with an upsert. So when mobile and
the agent report the same pair, which they resolve to the same two nodes by content, the two edges
merge into one. No server change is needed.

Both halves are resolved by BLAKE3 through `check-content`, exactly as in
[Matching by content](#matching-by-content-not-by-path): only a live `found` node resolves,
`possibleMatch` never does, and the video is hashed only after the still resolves.

### Live Photo outcome counts

Every Live Photo lands in exactly one bucket, checked in this order:

| Bucket | Meaning |
|---|---|
| still missing or not local | not exactly one still master row, it is not local, or the `originals/` still is absent |
| video row not exactly one | zero or more than one video-half row (type 3, subtype 18, version 0) |
| video missing or not local | the video row is not local, or `<ZUUID>_3.mov` is absent |
| still unresolved | branchDAM has no live node with the still's BLAKE3 |
| video unresolved | branchDAM has no live node with the video's BLAKE3, or it resolves to the still's own node |
| emitted | edge posted (or, in a dry run, would have been) |
| error | an I/O error other than "not found", a check-content failure, a validation failure, or a failed POST |

So, after a complete run, `live photos = emitted + every skip + errors`, separately from the edit
identity. Any error of either kind makes the command exit non-zero.

### Live Photo evidence

`evidenceJson` holds `schemaMapping`, `libraryPath`, `assetUuid`, `originalFilename`, `stillPath`,
`videoPath`, `matchRule: "photos-live-pair"`, `mediaGroupUuid`, `trashed` and `hidden`. Trashed
and hidden Live Photos are not filtered out. Every payload passes `branchdam.ValidateEdgeAttached`
before it is sent (and in a dry run).

## Running from the tray (Settings → Integrations → Apple Photos)

The tray runs the same sync as `applephotos-sync` on its own timer, configured under
`integrations.applephotos` (the shared `CatalogSyncConfig` shape: `enabled`, `catalogPath`,
`dryRun`, `syncIntervalMinutes`, `timeoutSecs`). `catalogPath` is the `.photoslibrary` bundle;
empty means `~/Pictures/Photos Library.photoslibrary`. The syncer registers once it is enabled
and the server address, API key and agent ID are set: no node index is needed, because both ends
resolve by content, but even a dry run calls the server. Live Photo pairing is always on in the
tray. A dry run still calls `check-content`, and only skips posting edges.

The first pass after a start hashes every edited photo and Live Photo pair, so the defaults are
longer than the catalog readers': one pass a day (`syncIntervalMinutes: 0` → 1440) and a 30-minute
timeout (`timeoutSecs: 0` → 1800). The library is opened per pass, so a missing Full Disk Access grant
shows up as that pass's error in the tray's status. The tray persists each integration's last
successful sync timestamp in its runtime state file (`runtime.json`), so restarting the tray,
logging in, or self-updating does not immediately re-run a recent pass; failed, timed-out, or
cancelled passes do not update the stamp and retry after the next startup.

Off macOS the integration never registers a syncer, even when enabled, and Settings says it is
unavailable. A scheduled pass is bounded only by its own `timeoutSecs` (the timer's outer bound is
3 hours, above the 2-hour maximum Settings offers), and the window's "Sync now" waits up to
2 h 15 min for the result (11 minutes for the other integrations); the agent finishes a pass the window stopped waiting for.

## Full Disk Access

macOS protects the whole library bundle. Without Full Disk Access, every read inside it,
including a plain `ls`, fails with `EPERM` ("Operation not permitted"). macOS shows **no**
permission prompt for direct file access; the "allow access to Photos" prompt exists only for
PhotoKit apps.

Grant Full Disk Access (System Settings → Privacy & Security → Full Disk Access) to whatever runs
the agent: the terminal app for a manual run, or the `branchdam-agent` binary itself under
launchd. `applephotos.Open` stats the bundle and the database and opens the database file before
SQLite is involved, and maps a permission error to `ErrNoFullDiskAccess`, whose message carries
that instruction. (SQLite would report the same failure as its own `CANTOPEN`, which says nothing
about permissions.) The command then exits 1.

## Opening the database: `mode=ro`, never a copy, never `immutable=1`

- `file:<live path>?mode=ro` reads the WAL, so rows Photos has not yet checkpointed are visible.
  This is the same result as `TestModeROSeesLiveWAL` in `internal/luminar/catalog_wal_test.go`,
  and `TestOpenModeROSeesLiveWAL` in `internal/applephotos` repeats it on a Photos-shaped database.
  `mode=ro` also refuses writes at the VFS layer, and `_query_only` is set as well.
- A copy of `Photos.sqlite` without its `-wal`/`-shm` fails `?mode=ro` with SQLite error 14.
  Copying only the main file is never correct.
- `?immutable=1` silently ignores WAL rows. Never use it.
- The path is percent-escaped into the `file:` URI (as `internal/queue` does), because the default
  library path contains a space and SQLite treats `?`, `#` and `%` as URI syntax.

## Correcting the mapping for another version (`-dump-schema`)

Before running the query, `applephotos.Open` checks every table and column in `RequiredColumns`
with `PRAGMA table_info`. A missing one is an error naming it (e.g.
`ZINTERNALRESOURCE.ZVERSION`); there is no fallback guess.

To diagnose another macOS version:

```sh
branchdam-agent applephotos-sync -dump-schema [-library <path>]
```

prints each required `TABLE.COLUMN` with `present` or `MISSING`, and how many are missing. It works
even when the schema check would fail (it skips that check) but still needs Full Disk Access.
If something is missing, find its replacement in the real schema (e.g. with `sqlite3` on a full
copy of `database/` including `-wal`/`-shm`), update `DefaultLibraryQuery`/`LivePhotoQuery` and
`RequiredColumns` together, bump `SchemaMappingVersion`, and add a row to the verification table. There is no
`--query-file` override: unlike Luminar, the render-path rules live in Go next to the query.

## Post-merge verification (human, on a Mac)

Grant Full Disk Access to the runner, then run `branchdam-agent applephotos-sync -dry-run`
against a real library with at least one edited photo and at least one Live Photo. The summary
should count the edited photo with its render found, and the Live Photo as found with both halves
on disk (not under "still missing" or "video missing"). Record the macOS and `PLModelVersion` in
the verification table.
