# Live testing from your own computer (free)

Runs the real stack on your machine and gives your phone a public **https** address through a free
Cloudflare quick tunnel (no account needed). Nothing here changes how the services run.

**For testing only.** The stack uses dev settings (a dev database password, OTP codes printed in the logs, dev
attestation). Do not give the tunnel URL to real users, and stop the tunnel when you finish.

## Needs

- Docker with Compose v2, about 8 GB of free RAM, Go 1.22+
- A Unix shell for `make`: on Windows use **WSL2** (Ubuntu) or Git Bash, with `openssl` and `uuidgen`
- `cloudflared`: Windows `winget install Cloudflare.cloudflared`, macOS `brew install cloudflared`,
  Linux: https://developers.cloudflare.com/cloudflare-one/connections/connect-networks/downloads/

## One-click (Windows)

Double-click `sokofiti.bat`. It starts Docker Desktop if needed, creates `.env` on the first run (using Docker, so no Go or
openssl is needed), builds and starts the stack, opens the tunnel, and copies the public address to your clipboard.
When it is running, the window shows a menu: sign-up codes, latest API log, stop everything, or quit and leave it running. The commands also work from a Command Prompt: `sokofiti.bat stop`, `otp`, `status`, `logs`, `reset`. The manual steps below do the same thing.

## Steps

```bash
make init      # once: creates .env with signing keys and secrets
make up        # builds and starts everything, waits until healthy (first build takes a while)
make tunnel    # prints https://<random-words>.trycloudflare.com : keep this window open
```

Check from any device: `curl https://<your-url>/healthz`

The address changes every time you restart the tunnel.

## Point the phone at it

In the app that wraps `sokofiti_capture`, use the tunnel address as the API base URL:

```dart
CaptureClient(baseUrl: 'https://<your-url>', accessToken: ...)
```

Android blocks plain `http://` by default, which is why the https tunnel is used rather than your LAN address.

## Sign up and find the OTP

SMS is off in dev (`SMS_PROVIDER=log`); the code is printed in the API log:

```bash
docker compose logs api --since 2m | grep "Your SokoFiti code"          # bash / WSL
docker compose logs api --since 2m | Select-String "Your SokoFiti code"  # PowerShell
```

## M-Pesa sandbox (optional)

Add the `MPESA_*` values from `.env.example` to `.env` and set `MPESA_CALLBACK_BASE` to the current tunnel
address, then `docker compose up -d api scheduler` so both pick it up. Re-do this whenever the tunnel address changes.

## Stop

`Ctrl+C` in the tunnel window, then `make down` (add `-v` via `docker compose down -v` to wipe all data).
