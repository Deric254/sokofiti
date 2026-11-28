# CI and keeping changes away from users

| Workflow | When | What it proves |
|---|---|---|
| `guard` | every push and PR, nightly | every image in `docker-compose.yml` and the Dockerfiles is version-pinned and still exists in its registry; the compose file is valid with every profile on |
| `backend` | every push and PR, nightly | gofmt, vet, `-race` unit and integration tests, then the 20,000-listing latency budgets without `-race` |
| `mobile` | every push and PR, nightly | Flutter analyze and tests, no gallery dependency |
| `modelrunner` | every push and PR, nightly | model runner tests and the Go-to-ONNX live tests |
| `smoke` | every push and PR, nightly, manual | the real stack boots and a user can sign up: signed event to derived state, OTP signup, `/auth/me`, refresh, a bad event rejected |

Nothing is filtered by path: every PR runs every check. A skipped workflow reports no status, so a path-filtered check can never be
required, and a change in one place (a compose edit, a base image) can break another. The checks are fast enough to run always.
The backend tests run against a Postgres image built from `.github/postgres` (PostGIS plus pgvector, installed on the official `postgres:16-bookworm` image because the `postgis/postgis` tag sits on Debian bullseye, whose pgdg apt repo is gone), cached between runs.

Nightly runs (03:30 and 03:00 UTC, 06:30 and 06:00 in Nairobi) catch upstream drift (a new runner image, a floating
Docker tag, a new package release) the next morning. GitHub emails you when a scheduled run fails.
The nightly smoke run also checks the scheduler, analytics and model runner. The verifier is excluded because it needs LLM keys.

Dependabot (`.github/dependabot.yml`) opens one grouped PR per ecosystem each month, and CI runs on it, so an update
reaches `main` only when it is green. Major versions of the compose images and the Go image are not proposed; upgrade
those deliberately.

## Make `main` refuse red code (do this once, in GitHub)

Without this, a red check is only a warning. Settings, Branches, Add branch protection rule for `main`:
- Require a pull request before merging
- Require status checks to pass: `guard`, `backend`, `mobile`, `modelrunner`, `smoke` (all five report on every PR)
- Require branches to be up to date before merging

Private repositories need GitHub Pro, Team or Enterprise for branch protection. On the free plan, merge only from green PRs, and
run `make check` before every push: it does the format, vet, image-pin and unit-test checks locally in about a minute.

## When a check fails

Fix the cause, never the check. `guard` failing on `MISSING` means an image was withdrawn upstream: replace it, as was done for
MinIO, then re-run. `smoke` failing prints the container logs. A nightly failure means something upstream changed overnight; GitHub
emails you, and `main` is untouched until you fix it.

## Images

Every image in `docker-compose.yml` is pinned to a version. Capture images are stored in a local volume in development and CI
(`BLOB_DIR`), so no third-party object store is pulled. (MinIO withdrew its public images in 2026, which is what broke the
`smoke` job on `minio/mc`.) Production uses Cloudflare R2. Dependabot proposes image updates as PRs, and `guard` fails any change that adds a floating or missing image.

The default stack is the core only. Optional services start with `--profile analytics` (ClickHouse and the analytics writer)
and `--profile models` (the model runner); the nightly smoke run starts both.

## Run the smoke test yourself

```bash
make up && bash scripts/smoke.sh        # needs bash, curl, python3 and Go (use WSL on Windows)
```
