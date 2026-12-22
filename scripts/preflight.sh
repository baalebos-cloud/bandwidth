#!/usr/bin/env bash
# Real HTTP pre-flight before running any live test suite: a backgrounded
# or "started" service is not assumed to be up until it answers. Polls
# each endpoint for up to PREFLIGHT_TIMEOUT seconds (default 60).
set -u
TIMEOUT="${PREFLIGHT_TIMEOUT:-60}"
declare -A ENDPOINTS=(
  [control-plane]="http://127.0.0.1:8080/healthz"
  [payout-engine]="http://127.0.0.1:8081/healthz"
  [fraud-service]="http://127.0.0.1:8082/health"
  [gateway]="http://127.0.0.1:${GATEWAY_HEALTH_PORT:-9090}/healthz"
  [admin-console]="http://127.0.0.1:8090/"
  [wallet-dashboard]="http://127.0.0.1:8091/"
  [enterprise-portal]="http://127.0.0.1:8092/"
)

failed=0
for name in "${!ENDPOINTS[@]}"; do
  url="${ENDPOINTS[$name]}"
  ok=0
  for _ in $(seq 1 "$TIMEOUT"); do
    if [ "$(curl -s -o /dev/null -w '%{http_code}' -m 2 "$url")" = "200" ]; then ok=1; break; fi
    sleep 1
  done
  if [ $ok = 1 ]; then echo "preflight: $name OK"; else echo "preflight: $name NOT reachable at $url"; failed=1; fi
done
# The gateway's node tunnel and customer proxy ports: check that each
# completes a TLS handshake.
for port in 9443 8443; do
  if timeout 5 openssl s_client -connect 127.0.0.1:$port </dev/null >/dev/null 2>&1; then
    echo "preflight: gateway TLS :$port OK"
  else
    echo "preflight: gateway TLS :$port NOT reachable"; failed=1
  fi
done
exit $failed
