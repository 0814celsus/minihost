#!/usr/bin/env bash
# Build the platform base images. Re-run after changing a base Dockerfile, then
# redeploy projects to pick up the new base.
set -euo pipefail
cd "$(dirname "$0")"
docker build -t platform/r-base:latest r-base
docker build -t platform/py-base:latest py-base
