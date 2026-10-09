#!/usr/bin/env bash
# One-time setup on a fresh host (Docker must be installed). Safe to re-run.
set -euo pipefail
cd "$(dirname "$0")/.."

sudo mkdir -p /var/lib/platform
if [ ! -f .env ]; then
  cp .env.example .env
  secret=$(python3 -c 'import secrets; print(secrets.token_hex(32))')
  sed -i "s/^PLATFORM_SECRET_KEY=.*/PLATFORM_SECRET_KEY=${secret}/" .env
  chmod 600 .env
  echo "Created .env with a random secret key."
fi

if [ ! -f certs/server.crt ]; then
  scripts/make-cert.sh "$(hostname -f)" "$(hostname -s)" localhost
  echo "Import certs/minihost-ca.crt into browsers/OS trust stores of the machines that use miniHost."
fi

./base-images/build.sh
docker compose up -d --build

cat <<'MSG'

Platform is running. Create the first admin account with:

  docker compose exec controlplane python -m app.cli create-user <name> --admin
MSG
