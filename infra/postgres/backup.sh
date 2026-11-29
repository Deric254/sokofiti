#!/bin/sh
# Take a base backup of the running dev database into ./backups/<timestamp> (needs the compose stack up).
# Together with the WAL in the walarchive volume this restores to any point after the backup.
# Restore procedure and the measured numbers: docs/ACID.md. The automated proof is TestBackupDestroyRestore.
set -eu
cd "$(dirname "$0")/../.."
ts=$(date -u +%Y%m%dT%H%M%SZ)
mkdir -p "backups/$ts"
docker compose exec -T postgres pg_basebackup -U postgres -D - -Ft -X none --checkpoint=fast | tar -xf - -C "backups/$ts"
echo "base backup: backups/$ts (WAL is in the walarchive volume)"
