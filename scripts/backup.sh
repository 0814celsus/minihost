#!/usr/bin/env bash
# Snapshot the database plus data/ and sites/ into /var/lib/platform/backups.
# Copy the resulting tarball off the machine (e.g. from a nightly cron entry).
set -euo pipefail
cd "$(dirname "$0")/.."
# the control plane is either the Go (minihost) or the Python one
docker compose exec -T controlplane sh -c '
  if command -v minihost >/dev/null; then exec minihost backup "$@"; fi
  exec python -m app.cli backup "$@"' sh "$@"
