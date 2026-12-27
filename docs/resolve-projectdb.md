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
the pass logs an info line with the number of items skipped.

If every returned row has an empty path, what happens depends on the database.
A discovered `Project.db` holds one project, which may consist of titles and
generators only: it syncs as an empty snapshot, deactivating any automatic edges
it had. For every other database (`databaseUrl`, even one naming a
`Project.db`, a project server, and the single-file local database) the pass
fails as a likely schema mismatch and posts no snapshot.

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

## Clips the agent cannot identify

A clip that is in neither `queue.db` nor the node index is identified by its
content. How depends on the server.

A server whose handshake lists `resolveClipMatching` does the match itself. The
agent sends each such clip's `fastHash` (6 MiB read per file), `sizeBytes` and
evidence, and asks `check-content` nothing. Hashes are kept in memory while the
file's size and mtime are unchanged. One file's read is given up on after 5
seconds, and at most 8 such reads are left running. A clip that is missing,
empty, not a regular local file, unreadable or not reached before the pass
timeout is sent without a hash, so its existing edge stays.

Online-only files in a cloud folder (Google Drive, OneDrive, iCloud Drive) are
not downloaded and so are not identified, with any server: their clips stay
unresolved and their edges stay. A hash the agent already took while the file
was stored locally is still used while its size and modification time are
unchanged; hashes do not survive a restart. Such files are detected on macOS
and Windows from the file's flags, without opening it. A provider that mounts a
virtual drive without setting them is not detected. Each pass logs how many
files were left and one of their paths.

With any other server, and before the first handshake, the agent hashes the
whole file (BLAKE3, up to 2 GiB per pass) and asks `check-content`. A timeline
that uses large files straight from a network share may not finish that way.

The window's Resolve row shows how many clips could not be identified.

## Finished films (render jobs)

A server whose handshake lists `resolveRenders` also gets the finished jobs of
Resolve's render queue, so it can link a film to the clips it was cut from.
Without the capability, or before the first handshake, they are not read.

Read from the table `SyRecordInfo`, on the same connection as the clips: the
rows with `Status` `COMPLETE`, their job ID, timeline, first and last frame,
frame count and frame rate, and from `FieldsBlob` the output path
(`RenderFilePath`) and the start time (`StartRecordingTime`). Only PostgreSQL
jobs have been checked against a real library; SQLite databases have the same
columns.

A job is sent when its timeline is in the snapshot and its output is a regular
file on this machine that is not older than the job. An online-only output is
not downloaded, so its job is not sent. Of several jobs that name
one path only the newest counts. The agent sends the file's `fastHash` and size,
the job's length, and the clips of the timeline that overlap the rendered range
(a clip whose position cannot be read is included). The file itself is not
uploaded. A file that changes while it is read is left for the next pass. A
missing table or column, or a job that cannot be read, is logged; the clips
sync as usual.

For a film to be linked:

- the job must still be in Resolve's render queue at the next sync (the server
  keeps a job once it has seen it), and
- the film itself must be in branchDAM, for example through ingest or the edit
  inbox. It may arrive later.

A file exported as "individual clips" names only the first one; the server tells
it apart by its length.

The window's Resolve row shows how many films are linked, in a dry run too.

## Which databases are synced

`databaseUrl` names one `file:` or `postgres://` database.
`includeLocal` adds every local database on this machine. Unset, it is on when
`databaseUrl` is empty and off when it is set; `true` with a `databaseUrl`
syncs both.

### In the settings window

The DaVinci Resolve block has two boxes, **Use the project server set up in
Resolve** (`detectServer`) and **Also read projects stored on this computer**
(`includeLocal`), each showing the effective value while its key is unset, and
a form for a server that is not detected or has its own login: host, port
(default 5432), database, user, password and **Use TLS**. **Save server** has
the agent build `databaseUrl` from them (`POST /api/settings/resolve-server`):

- User and password are needed only when the server does not use Resolve's
  default login. With both empty the URL has no login.
- **Use TLS** off writes `sslmode=disable`; on writes `sslmode=require`, or
  keeps a stored `verify-ca`/`verify-full`. Other query parameters of the
  stored URL are kept. A file for those modes' certificates still has to be
  named in `config.yaml`.
- The stored password is never shown. An empty password field keeps it while
  host, port and user are unchanged; otherwise the save is refused until the
  password is entered again. To drop a stored password, remove the server and
  enter it again without one.
- A `file:` URL, a `${VAR}` placeholder, several hosts, a `hostaddr` or
  `service` parameter, a setting given two different values (in the URL and as
  a query parameter), an unescaped `@` after the host, or a URL that does not
  parse is shown only as set in the config file. The form returns after **Remove server**, which clears
  `databaseUrl`.

The box for the detected server is off while a server is entered, because
`databaseUrl` turns detection off.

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

### Project servers Resolve lists

With `detectServer` on (unset means on) and `databaseUrl` empty, each pass also
syncs every PostgreSQL server in Resolve's `dblist.conf`, on port 5432 with
`sslmode=disable`. A set `databaseUrl` turns detection off; use it for TLS or
another port. Only the host and database of a server line are read. The
password Resolve stores there is never read out, used or logged.

| OS | Server list |
| --- | --- |
| macOS | `~/Library/Preferences/Blackmagic Design/DaVinci Resolve/dblist.conf` |
| Windows | `%APPDATA%\Blackmagic Design\DaVinci Resolve\Preferences\dblist.conf` |
| Linux | `~/.local/share/DaVinciResolve/configs/dblist.conf` |

The Windows and Linux paths are not verified against a real install. A line the
agent does not understand is skipped, including one whose password or other
field contains a `:`.

A detected server has the same scope as a hand-written `databaseUrl` with the
same host, port (written out as `:5432`) and database.

### Login

A PostgreSQL URL with no password, whose user is empty or `postgres`, is first
tried as `postgres` with Resolve's publicly known default password. Only when
the server rejects that login (SQLSTATE `28P01` or `28000`) is it tried once
more with the driver's own lookup (`PGPASSWORD`, `~/.pgpass`). A URL with a
password, another user or a `service` is used as written.

Each database is its own pass with its own snapshot and scope: the configured
one first, then local databases, then listed servers. `timeoutSecs` bounds each database, not the whole pass. A database
that fails is named in the pass's error; the others still sync.

## Retiring a database

The agent remembers every scope the server confirmed. A live pass posts one
empty snapshot for a stored scope that is no longer a source, which
deactivates its unreviewed edges, then forgets it. It does so only when:

- the source was removed from the config (`databaseUrl` changed or cleared,
  `includeLocal` or `detectServer` turned off), or
- a detected server is gone from a server list that was read whole, or
- the whole project library was read without an error and the project's
  database is gone (renaming or moving a project folder counts: it is a new
  database).

A missing or unreadable library, or a database that fails to open or query,
never retires anything, and neither does a pass whose `databaseUrl` cannot be
used (a malformed URL or an unset `${VAR}`). A project behind a symlink is
never retired. A dry run never retires a database and changes no stored scope.
While detection is on, a missing, unreadable, empty or partly understood server
list says nothing: no server scope (nor one of unknown origin) is retired, even
one that came from a `databaseUrl` since cleared.

A scope stored by an older agent version has no recorded origin, so with
`includeLocal` on it is retired only after the library was read whole.

## Live acceptance checklist

Record the workstation OS, Resolve version, and database driver in issue
[#184](https://github.com/s3ntin3l8/branchdam-agent/issues/184). Run the
same sequence for an active local SQLite database and a PostgreSQL Project
Server when both are available:

1. In dry run, confirm timeline count, rewritten container paths, and node
   index hits; no server graph change should occur. A server listing
   `resolveClipMatching` receives the snapshot with `dryRun: true` and returns
   the counts; any other server receives nothing.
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
logs how many and posts the snapshot anyway: the remaining clips stay in it as
unresolved members, which protects their edges.
