# CI and keeping changes away from users

There is **one** workflow, `.github/workflows/ci.yml`. It branches inside; the only required status check is **`gate`**.

```
changes ─▶ guard ─┬─▶ backend ───┬─▶ smoke ──┐
                  ├─▶ mobile     │           ├─▶ gate ─▶ release (version tags only)
                  ├─▶ modelrunner│  restore ─┘
                  └──────────────┘  (nightly)
```

| Job | Runs | What it proves |
|---|---|---|
| `changes` | always | which areas the change touches, from plain `git diff` (no third-party action). `main`, tags, nightly and manual runs turn everything on; a change to `.github`, `scripts` or the `Makefile` turns everything on |
| `guard` | always | the pipeline's own decision logic (`scripts/ci_selftest.sh`); exactly one workflow file; applied migrations were only added to; every image is version-pinned **and still exists in its registry**; compose is valid with every profile; this workflow passes `actionlint` (pinned 1.7.7, checksum-verified) |
| `backend` | if backend, infra or models changed | gofmt, vet, every command builds, `-race` tests, the **ACID suite** (`make acid`), then the 20,000-listing budgets without `-race` |
| `mobile` | if mobile changed | Flutter analyze and tests, no gallery dependency |
| `modelrunner` | if its inputs changed | model runner tests and the Go-to-ONNX live tests |
| `smoke` | with `backend` | build and boot the stack, walk signup, require the **outbox to drain** and the **invariant checker to pass**. Nightly and manual runs also pull every image of every profile and run a 10-minute soak |
| `restore` | nightly and manual | back up a real PostgreSQL cluster, delete its data directory, restore it from base backup plus archived WAL, check the invariants, and report the measured restore time and data-loss window |
| `gate` | always | fails on any failure or cancellation, **and on any skip the change flags do not justify**. A skipped required job can never look like a pass |
| `release` | version tags `v*`, after `gate` | builds each service image once and records its digest as an artifact. There is no deploy step until the infrastructure it would deploy to exists |

Nothing is filtered by path at the trigger. Path-filtered triggers produce no status for a skipped workflow, so they can never be
required. Here the skipping happens *inside* the run, where `gate` can tell a justified skip from a missing check.

## Rules every job follows

- `timeout-minutes`, `permissions: contents: read`, and a pinned runner (`ubuntu-24.04`).
- Third-party actions are pinned by **full commit SHA** with the release in a trailing comment. Dependabot rewrites both.
- Retries (3, with backoff, `scripts/ci_retry.sh`) are used **only** on network steps: image pulls, module downloads, package installs.
  They are never used on tests. A flaky test is a bug: fix it or delete it. Never retry until green, never quarantine.
- Concurrency: a newer push to a pull request cancels the older run; `main` and tags are never cancelled.
- On failure: logs are uploaded as artifacts (`backend-logs`, `smoke-logs`, `restore-logs`; `smoke-logs` includes
  `compose-ps.txt` with every container's exit code and OOM flag) and the step summary names each failing step and the exact fix.

## Make `main` refuse red code (do this once, in GitHub)

Settings, Branches, add a rule for `main`:
- Require a pull request before merging
- Require status checks to pass: **`gate`** (only this one; it reports on every PR and covers all the others)
- Require branches to be up to date before merging

Private repositories need GitHub Pro, Team or Enterprise for branch protection. On the free plan, merge only from green PRs, and run
`make check` before every push (format, vet, image-pin and unit tests locally in about a minute) and `make acid` after touching
transactions, constraints or reducers.

## When a check fails

Fix the cause, never the check. The step summary tells you the command to run locally. `guard` failing on `MISSING` means an image
was withdrawn upstream: replace it. A nightly failure means something changed overnight: GitHub emails you and `main` is untouched.

## Migrations

Applied migrations are history. `guard` fails a pull request that edits, renames or deletes an existing file in
`backend/migrations`; change the schema with a **new** file. New files are linted by `TestEveryShippedMigrationIsSafeOrReviewed`
(drops, renames, type changes, `SET NOT NULL`, `NOT NULL` without a default, deletes). A risky statement needs a line above it,
`-- destructive-ok: <why this is safe>`, which is the review record. Expand first, contract in a later release.

## Images

Every image in `docker-compose.yml` and every Dockerfile is pinned to a version, and `guard` proves each still resolves in its
registry. The database image is built from `infra/postgres` (PostgreSQL 16 on Debian bookworm, with PostGIS and pgvector installed
from the PostgreSQL apt repository; the `postgis/postgis` tag sits on Debian bullseye, whose repository is gone). Capture images use a
local volume in development and CI (`BLOB_DIR`); production uses Cloudflare R2.

The default stack is the core only. Optional services start with `--profile analytics` and `--profile models`; nightly runs start both.

## Run it yourself

```bash
make check                                  # format, vet, image pins, unit tests
make acid                                   # the ACID suite (TEST_DATABASE_URL set; ACID_PG_BIN=/usr/lib/postgresql/16/bin adds backup/restore)
make up && bash scripts/smoke.sh            # the real stack (needs bash, curl, python3, Go; use WSL on Windows)
make invariants                             # check a running database
```
