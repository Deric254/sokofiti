#!/bin/sh
# archive_command: copy one WAL segment to /wal-archive, atomically, and never overwrite.
# DEV: /wal-archive is a local volume. PRODUCTION must ship to durable storage on another machine
# (for example WAL-G or pgBackRest to Cloudflare R2); a WAL archive on the database's own disk does not
# survive the loss of that disk. See docs/ACID.md.
set -eu
src="$1"; name="$2"; dest="/wal-archive/$name"
if [ -f "$dest" ]; then
  cmp -s "$src" "$dest" && exit 0   # already archived, identical: success
  echo "archive-wal: $name already exists and differs" >&2; exit 1
fi
cp "$src" "$dest.tmp"
sync "$dest.tmp"
mv "$dest.tmp" "$dest"
