# CI and keeping changes away from users

| Workflow | When | What it proves |
|---|---|---|
| `ci` (backend, mobile, modelrunner) | every push and PR, and nightly | gofmt, vet, `-race` unit and integration tests, Flutter analyze and tests, model runner tests |
| `smoke` | every push to `main`, every PR, nightly, manual | the real stack boots and a user can sign up: signed event to derived state, OTP signup, `/auth/me`, refresh, a bad event rejected |

Nightly runs (03:30 and 03:00 UTC, 06:30 and 06:00 in Nairobi) catch upstream drift (a new runner image, a floating
Docker tag, a new package release) the next morning. GitHub emails you when a scheduled run fails.
The nightly smoke run also checks the scheduler, analytics and model runner. The verifier is excluded because it needs LLM keys.

Dependabot (`.github/dependabot.yml`) opens a weekly PR for each outdated dependency, and CI runs on it, so an update
reaches `main` only when it is green.

## Make `main` refuse red code (do this once, in GitHub)

Settings, Branches, Add branch protection rule for `main`:
- Require a pull request before merging
- Require status checks to pass: select `backend`, `mobile`, `modelrunner` and `smoke`
- Require branches to be up to date before merging

Private repositories need GitHub Pro, Team or Enterprise for branch protection. On the free plan, make it a habit to merge
only from green PRs.

## Pin the floating images

`docker-compose.yml` still uses `minio/minio:latest` and `minio/mc:latest`. Pin both to a release you have tested:

```bash
docker compose pull minio minio-init
docker image inspect minio/minio:latest --format '{{index .RepoDigests 0}}'
docker image inspect minio/mc:latest --format '{{index .RepoDigests 0}}'
```

Put each printed `name@sha256:...` value in the `image:` line. Dependabot then proposes updates as PRs.

## Run the smoke test yourself

```bash
make up && bash scripts/smoke.sh        # needs bash, curl, python3 and Go (use WSL on Windows)
```
