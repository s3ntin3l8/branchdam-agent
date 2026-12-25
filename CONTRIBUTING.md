# Contributing — branchdam-agent

## Branch protection

`main` requires these status checks:

- `test-go / lint-and-test`
- `golangci-lint`
- `CodeQL`
- `dependency-review / dependency-review`
- `File length / File length`
- `test (windows/amd64, native)`
- `build (windows/amd64)`
- `build (darwin/arm64, excl. tray)`
- `python / lint`
- `python / type-and-test`

`strict` is `false` (branches need not be up to date
with `main` to merge) and `enforce_admins` is `false`. There are no required reviews (solo repo).

CI runs detect-secrets on changed files through `ci-python.yml`. If a baselined secret moves to another line, refresh `.secrets.baseline` in the same change.

One expected wrinkle: release-please's own release PR never gets a CI check reported --
`release-please-action` opens/updates that PR using the default `GITHUB_TOKEN`, and GitHub's
Actions recursion guard means refs/PRs created by `GITHUB_TOKEN` don't trigger
`on: push`/`on: pull_request` workflows. With required status checks in place, that PR's merge
button reads as blocked/"Expected" forever, not just slow -- that's expected, not a bug. Merge
it via the "merge without waiting for requirements" path, which `enforce_admins: false` makes
available to the repo owner.

`required_conversation_resolution` is also on: every review thread (Hermes's or a human's) must
be replied to and resolved before a PR is mergeable, even with `enforce_admins: false`. Thread
resolution is GraphQL-only (`resolveReviewThread`), not a `gh pr` verb; [`AGENTS.md`](AGENTS.md)'s
Workflow Conventions have the exact commands.

## Automated review

Every non-draft PR gets an automated review from the `s3ntin3l8-hermes[bot]` GitHub App,
posted once on `opened` (or once on `ready_for_review` if the PR started as a draft). Ask for
another look at any point -- including after addressing feedback -- by commenting
`@s3ntin3l8-hermes Review` on the PR (or `@s3ntin3l8-hermes Triage` on an issue). Agents
request reviews through the Mullion review relay instead (see [`AGENTS.md`](AGENTS.md)).

Because `required_conversation_resolution` is on, any inline comment Hermes (or a human
reviewer) attaches to a review thread blocks merge until that thread is replied to and resolved.
This does *not* gate on the review's overall verdict (`APPROVED`/`CHANGES_REQUESTED`) -- a
`CHANGES_REQUESTED` review whose findings live only in the summary body, with no inline comments,
does not block. That's a deliberate trade-off (see PR #89): it keeps a Hermes outage from ever
wedging a merge, since a human can resolve threads without the bot.

Auto-review only runs for PRs from this repo, not forks -- `hermes.yml`'s `auto-review` job is
gated on `head.repo.full_name == github.repository`, since a `pull_request` event otherwise runs
a fork's own copy of the workflow file on the self-hosted runner (this repo is public). A
maintainer can still get a review on a fork PR by commenting `@s3ntin3l8-hermes Review` --
`issue_comment` always runs the default branch's copy of the workflow, in the base repo's
context, gated by commenter trust rather than fork origin.

## queue.db schema changes

Releases are normal releases. `release-please-config.json` has no `prerelease` flag: #169 removed it, and it never
produced a pre-release anyway (release-please doesn't re-version an existing release PR when the config changes). So a
PR that touches `internal/queue/store.go` or `internal/queue/migrations.go` reaches every auto-updating agent with the
next release, with no pre-release stage in front of it.

The safety comes from the migration contract instead (`internal/queue/migrations.go`, see
[`docs/offline-queue.md`](docs/offline-queue.md)):

- Migrations are forward-only and keyed on `PRAGMA user_version`; each one runs in one transaction with its
  `user_version` bump, so a failure leaves the old schema untouched and the next `Open()` retries it.
- An older binary opens a newer `queue.db` without error (`migrate` only rejects a version *below* its own), and a
  self-update rollback runs exactly that combination. A schema change must therefore be additive: new tables, or
  `ADD COLUMN` with a `DEFAULT`, never a rename, drop, or new constraint that older code would violate.
- Call out a schema change in the PR description so the release notes can mention it.

## Updating the bundled ExifTool

The macOS app and Windows installer ship the ExifTool pinned in `third_party/exiftool/`. To update it:
bump `VERSION` to the current production release (https://exiftool.org/ver.txt), update `SHA256SUMS` for
`Image-ExifTool-<ver>.tar.gz` and `exiftool-<ver>_64.zip` from https://exiftool.org/checksums.txt (and check
both archives exist in the SourceForge file archive), and run `make fetch-exiftool`. Then check that
`THIRD_PARTY_NOTICES.md` still matches what ships: the version and URLs, the copyright line in
`third_party/exiftool/LICENSE`, and the list of licence and readme files under `exiftool_files/`. A test fails
if `VERSION` and the notices disagree.

<!-- mullion:pointer:start -->
See `AGENTS.md`'s Workflow Conventions section for our process rules.
<!-- mullion:pointer:end -->
