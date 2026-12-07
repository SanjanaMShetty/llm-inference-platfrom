#!/usr/bin/env bash
# Capture missing environment details, summarize results, and archive an M8 run.
set -Eeuo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
DEFAULT_RUN_FILE="$ROOT/experiments/m8-cloud-gpu/raw/.latest-run"
RUN_DIR="${1:-${M8_RUN_DIR:-}}"
if [[ -z "$RUN_DIR" && -f "$DEFAULT_RUN_FILE" ]]; then
  RUN_DIR="$(cat "$DEFAULT_RUN_FILE")"
fi
[[ -n "$RUN_DIR" && -d "$RUN_DIR" ]] || {
  echo "Pass M8_RUN_DIR or run hack/m8-suite.sh first." >&2
  exit 2
}
RUN_DIR="$(cd "$RUN_DIR" && pwd)"
if [[ ! -f "$RUN_DIR/environment.txt" ]]; then
  bash "$ROOT/hack/capture-m8-env.sh" "$RUN_DIR/environment.txt"
fi
python3 "$ROOT/hack/m8-evidence-summary.py" "$RUN_DIR" | tee "$RUN_DIR/evidence-summary.txt"
ARCHIVE_DIR="$ROOT/experiments/m8-cloud-gpu/archive"
mkdir -p "$ARCHIVE_DIR"
name="$(basename "$RUN_DIR")"
archive="$ARCHIVE_DIR/$name.tar.gz"
tar -czf "$archive" -C "$(dirname "$RUN_DIR")" "$name"
echo "Archived M8 evidence: $archive"
