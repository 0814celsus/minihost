#!/usr/bin/env bash
# Create a small local CA (once) and a server certificate signed by it, for HTTPS.
#
#   scripts/make-cert.sh db-02.strigo.lab [more names or IPs...]
#
# Browsers and other machines trust miniHost after importing certs/minihost-ca.crt once
# (it stays valid for 10 years); re-running this script renews only the server
# certificate. To use a certificate from a real CA instead, put it into
# certs/server.crt (full chain) and certs/server.key and restart traefik.
set -euo pipefail
cd "$(dirname "$0")/.."
[ $# -ge 1 ] || { echo "usage: $0 <hostname> [alt names / IPs...]" >&2; exit 2; }
mkdir -p certs && chmod 700 certs

if [ ! -f certs/minihost-ca.key ]; then
  openssl req -x509 -new -nodes -newkey rsa:4096 -sha256 -days 3650 \
    -keyout certs/minihost-ca.key -out certs/minihost-ca.crt \
    -subj "/O=miniHost/CN=miniHost local CA" \
    -addext "basicConstraints=critical,CA:TRUE,pathlen:0" \
    -addext "keyUsage=critical,keyCertSign,cRLSign" 2>/dev/null
  echo "created CA certs/minihost-ca.crt"
fi

san=""
for n in "$@"; do
  if [[ "$n" =~ ^[0-9.]+$ || "$n" == *:* ]]; then san+="IP:$n,"; else san+="DNS:$n,"; fi
done
san="${san%,}"
cat > certs/server.ext <<EXT
basicConstraints=CA:FALSE
keyUsage=critical,digitalSignature,keyEncipherment
extendedKeyUsage=serverAuth
subjectAltName=$san
EXT
openssl req -new -nodes -newkey rsa:2048 -keyout certs/server.key -out certs/server.csr \
  -subj "/O=miniHost/CN=$1" 2>/dev/null
openssl x509 -req -in certs/server.csr -CA certs/minihost-ca.crt -CAkey certs/minihost-ca.key \
  -CAcreateserial -out certs/server.crt -days 825 -sha256 -extfile certs/server.ext 2>/dev/null
cat certs/minihost-ca.crt >> certs/server.crt   # serve the chain
rm -f certs/server.csr certs/server.ext
chmod 600 certs/*.key
echo "issued certs/server.crt for $san (valid 825 days)"
