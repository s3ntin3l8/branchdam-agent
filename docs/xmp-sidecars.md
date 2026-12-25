# XMP sidecar ratings and flags

The tray looks for `.xmp` sidecars under `ingest.localEditRoot` every 5 minutes
and sends what they say to `POST /api/v1/agent/catalog-snapshot` with the
catalog app `xmp-sidecar`. It only reads the folder. A person's own value on
the server always wins.

Switch it off with `integrations.xmp.enabled: false`, or in the Settings window
under Integrations → XMP sidecars. It is on by default.

## What is sent

| Sidecar | Sent as |
| --- | --- |
| `xmp:Rating` 1 to 5 | rating |
| `lc:flag` `pick` / `reject` | pick / reject |
| `xmp:Rating="-1"` without `lc:flag` | reject, no rating |
| `xmp:Label` Red, Yellow, Green, Blue, Purple | colour label |
| `lc:settings` present | edited, at the sidecar's mtime, with no tool list |

`lc:flag="none"` also wins over `Rating -1`.

## Which file a sidecar belongs to

`IMG.ARW.xmp` belongs to `IMG.ARW`. `IMG.xmp` belongs to the RAW with that
name, else the still, else the video; two files of the same kind are not
guessed between. A camera's `.lrf` proxy counts only when nothing else has the
name. The file is found through `queue.db`, then the node index
file, then by content. A sidecar whose file is unknown is skipped and counted,
and looked up again on the next pass. A node found by content is remembered
until the file changes, the server URL changes, or the server says it no longer
knows a node in a posted snapshot.

## When values are removed

A snapshot marked complete replaces the previous one, so a deleted sidecar
drops its values with the next complete snapshot. A snapshot is not complete if
a sidecar could not be read (empty or half-written) or a lookup got no answer.
A missing or empty local edit folder (an unmounted volume) posts nothing.

`xmp-sidecars.json`, beside the config file in use, holds what each sidecar said and the
node it belongs to. It is why an unchanged pass sends nothing, and why a copy
removed by `prune` keeps its values while its sidecar stays. If the file is
lost, values of already pruned copies can be dropped by the next pass.

## Older servers

A server that refuses the app (400, 404 or 405) is reported once and not asked
again until the agent restarts.
