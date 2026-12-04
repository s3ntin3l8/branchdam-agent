# Apple Photos library — schema mapping and verification record

`internal/applephotos` reads an Apple Photos library read-only and links each edited photo's
full-size render to its untouched original in branchDAM's graph, as an `EVENT_EDGE_ATTACHED`
`DERIVED_FROM` edge (tier 2, confidence 0.89, resolver `apple_photos_library`). It runs as
`branchdam-agent applephotos-sync` (`cmd/branchdam-agent/applephotossync.go`, issue #46) and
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
- **Live Photo video half** (out of scope, recorded for a follow-up):
  `originals/<X>/<UUID>_3.mov`, resource row `ZRESOURCETYPE=3`, `ZDATASTORESUBTYPE=18`.

## Schema (`internal/applephotos/query.go`)

Tables and columns `DefaultLibraryQuery` reads (`RequiredColumns`):

| Table | Column | Meaning |
|---|---|---|
| `ZASSET` (not `ZGENERICASSET`; 135 columns) | `Z_PK`, `ZUUID`, `ZDIRECTORY`, `ZFILENAME` | Identity and path parts |
| | `ZKIND` | 0 photo, 1 video (`ZKINDSUBTYPE` 2 = Live Photo, not read) |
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
Photo, and edits by a third-party editor extension were not observed. A third-party
`ZEDITORBUNDLEID` is still processed, and its value rides in the evidence.

## Matching by content, not by path

Photos keeps its own copies inside the bundle, so a `internal/nodeindex` path lookup never matches
them. Both ends are resolved by content instead:

1. BLAKE3 (lowercase hex) of the file, with the same `github.com/zeebo/blake3` package
   `internal/ingest` uses for `fullHash`.
2. `GET /api/v1/agent/check-content?fullHash=<hex>` through `(*branchdam.Client).CheckContent`.
3. Only `found` with a non-empty `nodeUuid` resolves. `possibleMatch` alone never does.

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
| original unresolved | branchDAM has no node with the original's BLAKE3 |
| render unresolved | branchDAM has no node with the render's BLAKE3, or it resolves to the original's own node |
| emitted | edge posted (or, in a dry run, would have been) |
| error | an I/O error other than "not found", a check-content failure, a validation failure, or a failed POST |

So, after a complete run, `edited = emitted + every skip + errors`. Any error makes the command exit non-zero.

### Evidence

`evidenceJson` holds `schemaMapping`, `libraryPath`, `assetUuid`, `originalFilename`,
`originalPath`, `renderPath`, `matchRule: "photos-adjustment"`, `editorBundleId`,
`dateCreatedUnix` (the asset's capture time, `ZDATECREATED` as Unix seconds), `trashed` and
`hidden`. Every payload passes `branchdam.ValidateEdgeAttached` before it is sent (and in a dry
run).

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
copy of `database/` including `-wal`/`-shm`), update `DefaultLibraryQuery` and `RequiredColumns`
together, bump `SchemaMappingVersion`, and add a row to the verification table. There is no
`--query-file` override: unlike Luminar, the render-path rules live in Go next to the query.

## Post-merge verification (human, on a Mac)

Grant Full Disk Access to the runner, then run `branchdam-agent applephotos-sync -dry-run`
against a real library with at least one edited photo. The summary should count it as edited with
its render found. Record the macOS and `PLModelVersion` in the verification table.
