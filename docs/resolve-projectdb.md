# Resolve database sync: workstation validation

The tray reads Resolve's local SQLite databases, a configured PostgreSQL
Project Server, or both, without writing to any of them. The branchDAM server must expose
`POST /api/v1/agent/resolve-snapshot` before turning off `dryRun`; a 404 is
an upgrade-required error, not a successful legacy sync.

Empty Resolve timelines are intentionally omitted: the query only returns
timelines with at least one non-null `MediaFilePath`, so a timeline with no
media produces no virtual node or memberships. If a previously populated
timeline becomes empty, a successful empty snapshot deactivates its automatic
edges while retaining the virtual timeline node and audit rows. A database
query failure is reported as an error and is never submitted as an empty
snapshot.

A timeline item whose `MediaFilePath` is an empty string (not null) passes that
query filter and is skipped on its own: the rest of the project still syncs, and
the pass logs an info line with the number of items skipped. If every returned
row has an empty path, the pass fails as a likely schema mismatch and posts no
snapshot.

Set `integrations.resolvedb.enabled: true` and keep `dryRun: true` for the first
pass. Workstation clip paths are resolved automatically from `queue.db` and
BLAKE3 content hashing; `integrations.nodeIndexPath` and `pathRewrites` are
optional (used as a fallback for existing JSON node-index setups keyed on
server paths). The connection
is forced read-only even if a SQLite URL requests a writable mode. PostgreSQL
scope identity retains database-selecting query parameters such as `dbname`,
`service`, `host`, `port`, and `search_path`, while credentials and transport
settings are excluded. Logged connection URLs redact userinfo and sensitive
query parameters such as `password`, `passfile`, and TLS key/certificate paths.

## Which databases are synced

`databaseUrl` names one `file:` or `postgres://` database.
`includeLocal` adds every local database on this machine. Unset, it is on when
`databaseUrl` is empty and off when it is set; `true` with a `databaseUrl`
syncs both.

Local discovery runs on every pass. It takes the single-file database at
`.../Support/Manager/Cache/sqlite/DaVinciResolveDatabase.db` when it exists,
and every `Project.db` under `Resolve Projects/Users/<user>/Projects` in the
default project library, nested project folders included. Symlinks below
`Users` are not followed. The library is at:

| OS | Project library |
| --- | --- |
| macOS | `~/Library/Application Support/Blackmagic Design/DaVinci Resolve/Resolve Project Library` |
| Windows | `%APPDATA%\Blackmagic Design\DaVinci Resolve\Support\Resolve Project Library` |
| Linux | `~/.local/share/DaVinciResolve/Resolve Project Library` |

The macOS path is that of Resolve 21.2. The Windows and Linux paths are not
verified against a real install. A library moved elsewhere is not discovered.

Each database is its own pass with its own snapshot and scope, the configured
one first. `timeoutSecs` bounds each database, not the whole pass. A database
that fails is named in the pass's error; the others still sync.

## Retiring a database

The agent remembers every scope the server confirmed. A live pass posts one
empty snapshot for a stored scope that is no longer a source, which
deactivates its unreviewed edges, then forgets it. It does so only when:

- the source was removed from the config (`databaseUrl` changed or cleared, or
  `includeLocal` turned off), or
- the whole project library was read without an error and the project's
  database is gone (renaming or moving a project folder counts: it is a new
  database).

A missing or unreadable library, or a database that fails to open or query,
never retires anything, and neither does a pass whose `databaseUrl` cannot be
used (a malformed URL or an unset `${VAR}`). A project behind a symlink is
never retired. A dry run posts nothing and changes no stored scope.
A scope stored by an older agent version has no recorded origin, so with
`includeLocal` on it is retired only after the library was read whole.

## Live acceptance checklist

Record the workstation OS, Resolve version, and database driver in issue
[#184](https://github.com/s3ntin3l8/branchdam-agent/issues/184). Run the
same sequence for an active local SQLite database and a PostgreSQL Project
Server when both are available:

1. In dry run, confirm timeline count, rewritten container paths, and node
   index hits; no server graph change should occur.
2. Turn dry run off and use **Sync now**. Confirm each timeline has one
   virtual Resolve node and each resolved media/timeline pair has one
   `PROJECT_SIDECAR` edge at confidence 1.00.
3. Sync unchanged again. Confirm `unchanged` increases with no duplicate
   edges or evidence changes.
4. Edit a clip's in-point/start/duration, rename a timeline, and use the
   same media file twice in one timeline. Confirm refreshed evidence holds
   both placements and the current timeline name. If two Resolve path spellings
   map to the same node UUID, confirm they produce one edge with both aliases
   and placements in its evidence.
5. Remove a clip from a timeline. Confirm its automatic edge remains in
   the database for audit with `is_active=0` but disappears from lineage.
   A human `CONFIRMED`/`REJECTED` edge must remain and produce a warning.
6. Temporarily remove the clip from the node index while it is still in
   Resolve. Confirm the existing edge is protected, not detached. Restore
   the index and sync again.
7. Restart the tray and repeat sync. Confirm the last-handshake timestamp
   and Resolve scopes survive restart. Change the configured database, or
   delete a local project, only when intending to retire its scope.

A failed query, schema check, path lookup, server request, or partial
snapshot must never remove graph edges. The server commits a snapshot in
one transaction; a runtime scope is stored or dropped only after a successful
response.

When the sync timeout expires while clips are still being resolved, the pass
posts the snapshot anyway: the remaining clips stay in it as unresolved
members, which protects their edges.
