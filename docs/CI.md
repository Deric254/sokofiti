# CI and keeping changes away from users

| Workflow | When | What it proves |
|---|---|---|
| `backend` | push to `main`, PRs touching `backend/`, nightly | gofmt, vet, `-race` unit and integration tests, then the 20,000-listing latency budgets without `-race` |
| `mobile` | push to `main`, PRs touching `mobile/`, nightly | Flutter analyze and tests, no gallery dependency |
| `modelrunner` | push to `main`, PRs touching `tools/modelrunner/` or `backend/`, nightly | model runner tests and the Go-to-ONNX live tests |
| `smoke` | push to `main`, PRs touching the stack (`backend/`, `tools/modelrunner/`, `docker-compose.yml`, `scripts/`, `Makefile`), nightly, manual | the real stack boots and a user can sign up: signed event to derived state, OTP signup, `/auth/me`, refresh, a bad event rejected |

PR runs are filtered by path so a change only runs what it can affect; `main` and the nightly runs always run everything.
The backend tests run against a Postgres image built from `.github/postgres` (PostGIS plus pgvector), cached between runs.

Nightly runs (03:30 and 03:00 UTC, 06:30 and 06:00 in Nairobi) catch upstream drift (a new runner image, a floating
Docker tag, a new package release) the next morning. GitHub emails you when a scheduled run fails.
The nightly smoke run also checks the scheduler, analytics and model runner. The verifier is excluded because it needs LLM keys.

Dependabot (`.github/dependabot.yml`) opens one grouped PR per ecosystem each month, and CI runs on it, so an update
reaches `main` only when it is green. Major versions of the compose images and the Go image are not proposed; upgrade
those deliberately.

## Make `main` refuse red code (do this once, in GitHub)

Settings, Branches, Add branch protection rule for `main`:
- Require a pull request before merging
- Require status checks to pass: select `backend`, `mobile`, `modelrunner` and `smoke` only if you also remove the `paths`
  filters from the workflows. A workflow skipped by a path filter reports no status, so a required check would wait forever
- Require branches to be up to date before merging

Private repositories need GitHub Pro, Team or Enterprise for branch protection. On the free plan, make it a habit to merge
only from green PRs.

## Images

Every image in `docker-compose.yml` is pinned to a version. Capture images are stored in a local volume in development and CI
(`BLOB_DIR`), so no third-party object store is pulled. (MinIO withdrew its public images in 2026, which is what broke the
`smoke` job on `minio/mc`.) Production uses Cloudflare R2. Dependabot proposes image updates as PRs.

The default stack is the core only. Optional services start with `--profile analytics` (ClickHouse and the analytics writer)
and `--profile models` (the model runner); the nightly smoke run starts both.

## Run the smoke test yourself

```bash
make up && bash scripts/smoke.sh        # needs bash, curl, python3 and Go (use WSL on Windows)
```
