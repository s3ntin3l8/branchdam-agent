# Code-health audit: branchdam-agent

**Scope.** The Go agent, its tray, command line and settings window at `12a3a11` (release 1.29.1): ingest and the offline queue, the server client and local deletes, self-update, configuration, the Resolve, Luminar and Apple Photos readers, CI, tests and docs.

**Status.** By the owner's decision the findings are filed as Task Master issues under epic #576, including the P0 and P1 findings the audit rules would normally fix alongside the report. The security hardening findings were fixed directly in their own PRs, all merged; they are listed separately below.

## How the audit was run

Four parallel sub-audits each read one area against `docs/invariants.md` and the repo skill, and tried to refute their own findings. The P0 and P1 findings were then checked again against the source before filing.

| Layer | Method |
|---|---|
| Ingest and queue | Read `internal/ingest`, `queue`, `hashing`, `naming`, `nodeindex`, `eject` and `netgate`. Compared hashing, stems and metadata with branchDAM. `go test -race` on ten packages. |
| Client and deletes | Read `internal/branchdam`, `prune`, `localdelete`, `ostrash`, `selfupdate`, `mcpserver` and the pairing link. Compared the error codes and fixtures with the server. |
| Tray, commands, window | Read `internal/tray`, `cmd/`, `config` and the window's JavaScript. `go test -race`. |
| Catalogs and operations | Read the catalog readers and workflows. Ran golangci-lint, `deadcode`, coverage per package, and queried branch protection. |

### What the code already does well

These were checked and left alone. Changing them would be a regression.

- **Copying.** `CopyToArchive` uses a temp name, fsync and a no-clobber rename, and never removes a file it did not place. Re-sort never overwrites.
- **Queue.** Rows are written before the network call, durable marks ignore cancellation, and each migration shares a transaction with its version bump.
- **Prune.** Allowlist, containment, server hash equality, and a second stat right before the delete.
- **Key rotation.** Persist, switch, confirm, revert.
- **tus.** Same-origin upload URL, and the hash and node uuid are required.
- **Loopback server.** Host and Origin checks, constant-time token, token file 0600.
- **Pairing link.** Always confirmed, and validated before anything is written.
- **Settings.** Saves are serialised, validated and atomic. The window escapes interpolated values.
- **Catalogs.** Opened with `mode=ro`, never `immutable=1`. Partial results are marked incomplete, so the server drops nothing.
- **Tooling.** golangci-lint is clean, no file is over the length limit, and the contract fixtures match branchDAM.

## Severity model

- **P0:** loss or corruption of an original, or deleting a local copy that is not safely backed up.
- **P1:** silent library or lineage corruption, files silently never uploaded, credential exposure, or a crash or outage in normal use.
- **P2:** wrong behaviour the user can see, with a workaround; a silent failure; a resource leak; a missing guardrail or test on a data-loss path; or a maintainability hazard the next change is likely to trip over.
- **P3:** minor bugs, drift, cleanup.

## Findings

50 issues: 2 P0, 5 P1, 19 P2, 24 P3. The file and line, failure scenario and fix are in each issue. "Reproduced" means a throwaway test showed the behaviour; "traced" means it was established by reading the code and its callers.

| # | Finding | Evidence | What changed |
|---|---|---|---|
| 1 | **P0** `fix(ingest): keep a local copy the server asked to remove until its archive copy is done` | Reproduced in part, rest traced | Filed as #577 |
| 2 | **P0** `fix(ingest): re-ingesting a card must repair a FAILED archive copy, not report it as resumed or duplicate` | Reproduced | Filed as #578 |
| 3 | **P1** `fix(ingest): do not report a mass deletion when the edit volume is gone but its folder remains` | Reproduced | Filed as #579 |
| 4 | **P1** `fix(tray): bind the single-instance port before touching the session token or the queue` | Reproduced in part, rest traced | Filed as #580 |
| 5 | **P1** `fix(autostart): do not start a second tray, or stop the running one, when "Start on login" is toggled on macOS` | Traced | Filed as #581 |
| 6 | **P1** `fix(ingest): do not treat another copy's Tier-0 staging node as proof that a file is archived` | Reproduced in part, rest traced | Filed as #582 |
| 7 | **P1** `fix(ingest): a large archive copy must not outlive the drain pass deadline and wedge the queue` | Reproduced in part, rest traced | Filed as #583 |
| 8 | **P2** `fix(agent): treat a trashed or missing Resolve source as unresolved instead of rejecting the snapshot` | Reproduced in part, rest traced | Filed as s3ntin3l8/branchdam#1583 |
| 9 | **P2** `fix(branchdam): require the node uuid and hash in a single-request upload answer` | Reproduced in part, rest traced | Filed as #584 |
| 10 | **P2** `fix(tray): relaunch after an update even when a window request is still open` | Reproduced | Filed as #585 (after #580) |
| 11 | **P2** `fix(tray): keep offering a card whose import prompt was interrupted by a settings save` | Reproduced | Filed as #586 |
| 12 | **P2** `fix(tray): tell the user when an import fails or its prompt expires` | Reproduced | Filed as #587 (after #586) |
| 13 | **P2** `fix(tray): notice a card swapped while another import is running` | Reproduced | Filed as #588 (after #586) |
| 14 | **P2** `fix(tray): enable "Ingest now" on Windows when no card folders are configured` | Traced | Filed as #589 |
| 15 | **P2** `fix(tray): pick up the server's naming template after an offline start` | Traced | Filed as #590 |
| 16 | **P2** `fix(tray): do not auto-import every card from a drive letter after "Always auto-import" on Windows` | Traced | Filed as #591 |
| 17 | **P2** `fix(ui): do not reload the settings form over a half-typed field` | Traced | Filed as #592 |
| 18 | **P2** `fix(ingest): hold the row while a local copy is moved, so the deletion sweep cannot trash the server's node` | Reproduced | Filed as #593 |
| 19 | **P2** `fix(ingest): give an IMG_1.CR3.xmp sidecar its master's collision suffix in NAS and offline modes` | Reproduced | Filed as #594 |
| 20 | **P2** `fix(ingest): write NAS-mode copies to a temp name so a killed ingest leaves no truncated master` | Reproduced | Filed as #595 |
| 21 | **P2** `fix(ingest): refuse to archive into an unmounted archive root` | Reproduced | Filed as #596 |
| 22 | **P2** `fix(nodeindex): carry content-hash progress across passes so later and large files resolve` | Reproduced | Filed as #597 (after #599) |
| 23 | **P2** `fix(resolve): do not lose the whole pass when hashing outlasts the 30 s timeout` | Reproduced in part, rest traced | Filed as #598 (after #597) |
| 24 | **P2** `fix(nodeindex): treat an unreadable file as unresolved instead of aborting the sync` | Reproduced | Filed as #599 |
| 25 | **P2** `ci: require the Windows tests, cross-builds and Python checks before merging` | Tool output | Filed as #600 |
| 26 | **P2** `test(ostrash): cover the Windows and macOS trash paths` | Traced | Filed as #601 |
| 27 | **P3** `test(contract): add Google Pixel RAW burst names to the filename stem fixture` | Traced | Filed as s3ntin3l8/branchdam#1584 |
| 28 | **P3** `fix(branchdam): use the server's real error codes in the retry classification` | Reproduced | Filed as #602 |
| 29 | **P3** `fix(branchdam): bound the JSON and attestation response reads` | Traced | Filed as #603 |
| 30 | **P3** `fix(config): keep ${VAR} placeholders when a list setting is saved` | Reproduced in part, rest traced | Filed as #604 |
| 31 | **P3** `fix(tray): honour pause for an import that has not started copying` | Reproduced in part, rest traced | Filed as #605 (after #587) |
| 32 | **P3** `fix(tray): send "Also trash on server?" only for the copies the prompt counted` | Traced | Filed as #606 (after #579) |
| 33 | **P3** `fix(tray): show that Quit is waiting for the running import` | Traced | Filed as #607 (after #605) |
| 34 | **P3** `fix(config): warn about unknown keys in config.yaml` | Traced | Filed as #608 |
| 35 | **P3** `fix(ingest): do not cut a large card off after 10 minutes on the command line` | Traced | Filed as #609 |
| 36 | **P3** `fix(ui): label the settings fields and announce errors for assistive technology` | Traced | Filed as #610 |
| 37 | **P3** `docs(config): bring config.example.yaml and the README in line with the code` | Compared | Filed as #611 |
| 38 | **P3** `fix(ingest): strip the Pixel .RAW-NN marker in the naming.Stem port` | Reproduced | Filed as #612 |
| 39 | **P3** `fix(ingest): read the camera serial from the same tags as the server` | Traced | Filed as #613 |
| 40 | **P3** `fix(ingest): a local read error in a queued upload must not count as an unreachable server` | Reproduced | Filed as #614 |
| 41 | **P3** `fix(queue): opening a new queue.db from two processes at once must not fail` | Reproduced | Filed as #615 |
| 42 | **P3** `fix(luminar): escape the catalog path when building the SQLite URI` | Reproduced in part, rest traced | Filed as #616 |
| 43 | **P3** `fix(luminar): wait briefly when the catalog is locked` | Reproduced | Filed as #617 |
| 44 | **P3** `fix(luminar): do not pair a derivative with a same-named source in another folder` | Reproduced | Filed as #618 |
| 45 | **P3** `fix(resolve): skip a timeline item without a media path instead of failing the sync` | Reproduced | Filed as #619 |
| 46 | **P3** `fix(resolve): keep the render hook running after one failed manifest` | Traced | Filed as #620 |
| 47 | **P3** `refactor(resolve): remove the unused non-snapshot sync path` | Traced | Filed as #621 (after #598, #619) |
| 48 | **P3** `ci: stop a missing macOS runner from turning main red` | Tool output | Filed as #622 |
| 49 | **P3** `test(ingest): cover sidecars of a master that is trashed on the server` | Traced | Filed as #623 |
| 50 | **P3** `docs: bring AGENTS.md and CONTRIBUTING.md in line with the code` | Compared | Filed as #624 |

### Security hardening

Fixed after the audited commit, on `main` for the release after 1.29.1.

| # | Finding | Evidence | What changed |
|---|---|---|---|
| S1 | **P1** Requests that carry the device key followed redirects | Reproduced | #627: every such request refuses a redirect and names the target host; queued rows stay pending until `server.baseUrl` is corrected. Follow-up: #629 |
| S2 | **P2** Self-update did not check that the signed files state the version being installed | Traced | #628: `Apply` requires the signed `SHA256SUMS.txt` to list this platform's archive under that version, with the downloaded digest |
| S3 | **P3** `start_ingest` over MCP accepted any readable folder | Traced | #626: only detected cards and folders at or below `ingest.autoImportPaths`; the window's folder import is unchanged |
| S4 | **P3** The update signature was accepted from a workflow run at any ref | Traced | #630: only `main` or a `vX.Y.Z` tag. Found while fixing S2 |

## Guardrails

Each code fix names the test that must fail before the fix and pass after it; the CI and documentation issues name a check instead. The security fixes are pinned by `TestRedirectsAreRefused`, `TestApplyRequiresSignedVersionStatement`, `TestApplyAcceptsOnlyReleaseRefs` and the tests in `internal/tray/ingestscope_test.go`. The platform jobs that would catch Windows and macOS regressions are not required checks yet; that is one of the findings.

## Evidence

```sh
make check
go test -race ./...
go run golang.org/x/tools/cmd/deadcode@latest -test ./...
gh api repos/s3ntin3l8/branchdam-agent/branches/main/protection --jq .required_status_checks.contexts
```

## Not covered

- Nothing was run on Windows or macOS. Findings about launchd, the Windows menu and drive letters come from reading the code.
- No real Resolve, Luminar or Apple Photos database was used.
- About half of the low-priority items in #112 were not checked again.

## Deferred backlog

Everything in the first findings table, and #629, is open work, tracked by epic #576. GitHub's `blocked_by` holds the order where one fix builds on another.
