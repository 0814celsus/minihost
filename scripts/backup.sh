#!/usr/bin/env bash
# Snapshot the database plus data/ and sites/ into /var/lib/platform/backups.
# Copy the resulting tarball off the machine (e.g. from a nightly cron entry).
set -euo pipefail
cd "$(dirname "$0")/.."
docker compose exec -T controlplane python -m app.cli backup "$@"
