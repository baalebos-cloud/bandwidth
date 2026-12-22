#!/usr/bin/env bash
# Throwaway self-signed cert for local demo use only.
set -euo pipefail
cd "$(dirname "$0")/../gateway"
openssl req -x509 -newkey rsa:2048 -nodes \
  -keyout gateway-key.pem -out gateway-cert.pem \
  -days 7 -subj "/CN=localhost" \
  -addext "basicConstraints=critical,CA:FALSE" \
  -addext "keyUsage=critical,digitalSignature,keyEncipherment" \
  -addext "extendedKeyUsage=serverAuth" \
  -addext "subjectAltName=DNS:localhost" 2>/dev/null
# The key is a throwaway, 7-day, localhost-only demo key. It is made
# world-readable so the non-root gateway container can read the bind
# mount. Real deployments mount a real key from a secret store instead.
chmod 0644 gateway-key.pem
cp gateway-cert.pem ../client/rust-relay/ # the node pins it
echo "Generated gateway-cert.pem / gateway-key.pem and copied cert into client/rust-relay/"
