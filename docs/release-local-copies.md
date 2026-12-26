# Release local copies

Frees space under `ingest.localEditRoot` by removing local copies the server already holds. It is
not a delete: the server's archive and Immich are not touched, and nothing is reported to the
server. It only runs when asked (`internal/release`).

- Window: **Storage & ingest → Free up space**, "Choose folder…" or "Choose files…". The list shows
  what would go, how much space that frees, and what stays and why. Nothing is removed until it is
  confirmed; the confirmation is always asked.
- Command line: `branchdam-agent release [-dry-run] [-yes] <folder or file>...`

## What may go

A file goes only when all of these hold, checked again (hash included) right before it is removed:

- node-status reports a node for it that is live, `TIER3_MASTER_ARCHIVE` and `verified`, with the
  BLAKE3 hash of the local file as it is now;
- its size and mtime did not change since that check;
- its sidecars (`.xmp`, `.srt`, `.aae`) have nothing left to send: the XMP sidecar sync had its
  ratings, flags, label or edit state accepted, or the same bytes are on the server or in
  `ingest.archiveRoot`;
- no queue row for it is pending, failed or being moved;
- it is a regular file, not a link, resolving inside the edit root and outside the archive folder.

Hidden files are ignored. A `name.xmp` shared by several files goes with the last of them. Folders
left empty are removed, never the edit root or the edit inbox folder.

## Why it is never reported as deleted

Before a file goes, its `queue.db` rows are marked `AGENT_REMOVED`, so the local-deletion sweep
skips them even if the agent stops midway, and a sweep already running asks for the row's state
again before it reports. A released `.xmp` the sidecar sync had read is recorded in `xmp-released/`
beside the config, and the sync keeps sending its values; without that a complete snapshot would
remove them on the server. When the server skips any item of a snapshot (unknown node or invalid),
no sidecar in it counts as sent; an unknown node is also sent again on the next pass.

## Trash

Files go to the system trash, so space is freed only once the trash is emptied. Where there is no
trash for a file, the list and the confirmation say that deleting is final:

- Linux and macOS: the file is on another filesystem than the home trash.
- Windows: the file is not on a fixed drive (network share, removable drive). On a fixed drive the
  Recycle Bin's own settings still apply: with the bin switched off, or a file larger than the
  bin, Windows deletes it for good. The confirmation says so.

A file planned for the trash is never deleted instead when the trash fails; it stays.
