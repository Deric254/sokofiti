#!/usr/bin/env bash
# Enforces spec 1.1: "No gallery button rendered in the UI at any point; camera plugin, not image_picker".
# Fails if any gallery/file-picking dependency or API appears in this package's manifest or source.
set -euo pipefail
cd "$(dirname "$0")/.."
pattern='image_picker|file_picker|photo_manager|gallery_saver|image_gallery|ImageSource\.gallery|FilePicker|pickImage|pickMedia'
if grep -rnE "$pattern" pubspec.yaml lib; then
  echo "FAIL: gallery or file-picking code found; captures must come from the live camera only." >&2
  exit 1
fi
echo "ok: no gallery access paths"
