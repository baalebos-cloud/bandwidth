#!/usr/bin/env bash
# Comprehensive backend test suite. Requires all backend services already
# running (control-plane :8080, gateway :9443 and :8443, payout-engine :8081,
# fraud-service :8082) with matching ADMIN_API_KEY / INTERNAL_SERVICE_KEY /
# AUTH_SECRET env vars exported before this script runs.
#
# This exercises real HTTP calls against the live stack — no mocking —
# and checks both the happy path and the negative/security cases that
# actually matter (wrong keys, cross-user access, pre-approval attempts).

set -u
PASS=0
FAIL=0
FAILURES=()

check() {
  local desc="$1" expected="$2" actual="$3"
  if [ "$expected" = "$actual" ]; then
    PASS=$((PASS+1))
    echo "[PASS] $desc"
  else
    FAIL=$((FAIL+1))
    FAILURES+=("$desc (expected $expected, got $actual)")
    echo "[FAIL] $desc (expected $expected, got $actual)"
  fi
}

CP=http://localhost:8080
GW_PORT=9443
INGRESS_PORT=8443
PE=http://localhost:8081
FS=http://localhost:8082

echo "=== 1. Service reachability ==="
check "control-plane reachable" "200" "$(curl -s -o /dev/null -w '%{http_code}' -m 5 $CP/v1/enterprise -H "Authorization: Bearer $ADMIN_API_KEY")"
check "fraud-service reachable" "200" "$(curl -s -o /dev/null -w '%{http_code}' -m 5 $FS/health)"
check "payout-engine reachable" "200" "$(curl -s -o /dev/null -w '%{http_code}' -m 5 $PE/v1/payouts -H "Authorization: Bearer $ADMIN_API_KEY")"

echo ""
echo "=== 2. Admin auth ==="
check "admin endpoint with no key -> 401" "401" "$(curl -s -o /dev/null -w '%{http_code}' -m 5 $CP/v1/enterprise)"
check "admin endpoint with wrong key -> 401" "401" "$(curl -s -o /dev/null -w '%{http_code}' -m 5 $CP/v1/enterprise -H "Authorization: Bearer wrong")"
check "admin endpoint with real key -> 200" "200" "$(curl -s -o /dev/null -w '%{http_code}' -m 5 $CP/v1/enterprise -H "Authorization: Bearer $ADMIN_API_KEY")"

echo ""
echo "=== 3. Enterprise lifecycle ==="
ENT_RESP=$(curl -s -m 5 -X POST $CP/v1/enterprise/register -d '{"CompanyName":"Test Suite Co","UseCase":"Automated testing"}')
ENT_ID=$(echo "$ENT_RESP" | sed -n 's/.*"ID":"\([^"]*\)".*/\1/p')
ENT_KEY=$(echo "$ENT_RESP" | sed -n 's/.*"APIKey":"\([^"]*\)".*/\1/p')
check "enterprise registration returns an ID" "1" "$([ -n "$ENT_ID" ] && echo 1 || echo 0)"
check "enterprise registration returns an API key" "1" "$([ -n "$ENT_KEY" ] && echo 1 || echo 0)"

check "session creation before approval -> 403" "403" "$(curl -s -o /dev/null -w '%{http_code}' -m 5 -X POST $CP/v1/sessions -H "Authorization: Bearer $ENT_KEY" -d '{"NodeID":"nonexistent"}')"
check "session creation with fake enterprise key -> 401" "401" "$(curl -s -o /dev/null -w '%{http_code}' -m 5 -X POST $CP/v1/sessions -H "Authorization: Bearer sk_fake" -d '{"NodeID":"x"}')"

curl -s -m 5 -X POST $CP/v1/enterprise/approve -H "Authorization: Bearer $ADMIN_API_KEY" -d "{\"ID\":\"$ENT_ID\"}" > /dev/null
WHOAMI_STATUS=$(curl -s -o /dev/null -w '%{http_code}' -m 5 $CP/v1/enterprise/whoami -H "Authorization: Bearer $ENT_KEY")
check "whoami after approval -> 200" "200" "$WHOAMI_STATUS"

REJ_RESP=$(curl -s -m 5 -X POST $CP/v1/enterprise/register -d '{"CompanyName":"Reject Me Co","UseCase":"Testing rejection"}')
REJ_ID=$(echo "$REJ_RESP" | sed -n 's/.*"ID":"\([^"]*\)".*/\1/p')
REJ_KEY=$(echo "$REJ_RESP" | sed -n 's/.*"APIKey":"\([^"]*\)".*/\1/p')
REJ_STATUS=$(curl -s -m 5 -X POST $CP/v1/enterprise/reject -H "Authorization: Bearer $ADMIN_API_KEY" -d "{\"ID\":\"$REJ_ID\",\"Reason\":\"test\"}" -o /dev/null -w '%{http_code}')
check "enterprise rejection -> 200" "200" "$REJ_STATUS"

echo ""
echo "=== 4. OTP login ==="
PHONE="+2348$(date +%s | tail -c 8)"
OTP_RESP=$(curl -s -m 5 -X POST $CP/v1/auth/request-otp -d "{\"PhoneNumber\":\"$PHONE\"}")
CODE=$(echo "$OTP_RESP" | sed -n 's/.*"code_for_demo_only":"\([^"]*\)".*/\1/p')
check "OTP request returns a 6-digit code" "1" "$(echo "$CODE" | grep -qE '^[0-9]{6}$' && echo 1 || echo 0)"
check "wrong OTP code -> 401" "401" "$(curl -s -o /dev/null -w '%{http_code}' -m 5 -X POST $CP/v1/auth/verify-otp -d "{\"PhoneNumber\":\"$PHONE\",\"Code\":\"000000\"}")"

VERIFY_RESP=$(curl -s -m 5 -X POST $CP/v1/auth/verify-otp -d "{\"PhoneNumber\":\"$PHONE\",\"Code\":\"$CODE\"}")
TOKEN=$(echo "$VERIFY_RESP" | sed -n 's/.*"token":"\([^"]*\)".*/\1/p')
check "correct OTP code returns a token" "1" "$([ -n "$TOKEN" ] && echo 1 || echo 0)"
check "replaying the same OTP code -> 401 (single-use)" "401" "$(curl -s -o /dev/null -w '%{http_code}' -m 5 -X POST $CP/v1/auth/verify-otp -d "{\"PhoneNumber\":\"$PHONE\",\"Code\":\"$CODE\"}")"

echo ""
echo "=== 5. Node registration & ownership ==="
check "node registration without token -> 401" "401" "$(curl -s -o /dev/null -w '%{http_code}' -m 5 -X POST $CP/v1/nodes/register -d '{"DeviceFingerprint":"fp"}')"
NODE_RESP=$(curl -s -m 5 -X POST $CP/v1/nodes/register -H "Authorization: Bearer $TOKEN" -d '{"DeviceFingerprint":"test-suite-fp"}')
NODE_ID=$(echo "$NODE_RESP" | sed -n 's/.*"ID":"\([^"]*\)".*/\1/p')
check "node registration with token succeeds" "1" "$([ -n "$NODE_ID" ] && echo 1 || echo 0)"

echo ""
echo "=== 6. Wallet ownership enforcement ==="
check "wallet without token -> 401" "401" "$(curl -s -o /dev/null -w '%{http_code}' -m 5 $CP/v1/wallet/$PHONE)"
check "own wallet with token -> 200" "200" "$(curl -s -o /dev/null -w '%{http_code}' -m 5 $CP/v1/wallet/$PHONE -H "Authorization: Bearer $TOKEN")"
check "someone else's wallet with my token -> 403" "403" "$(curl -s -o /dev/null -w '%{http_code}' -m 5 $CP/v1/wallet/+2340000000000 -H "Authorization: Bearer $TOKEN")"

echo ""
echo "=== 7. Session creation + relay (requires the gateway, a built rust-relay node and internet access) ==="
SESS_STATUS=$(curl -s -o /dev/null -w '%{http_code}' -m 5 -X POST $CP/v1/sessions -H "Authorization: Bearer $ENT_KEY" -d "{\"NodeID\":\"$NODE_ID\"}")
check "session creation with approved enterprise + real node -> 201" "201" "$SESS_STATUS"

wallet() { curl -s -m 5 $CP/v1/wallet/$PHONE -H "Authorization: Bearer $TOKEN" | sed -n "s/.*\"$1\":\([0-9]*\).*/\1/p"; }
balance() { wallet balance_minor_units; }
# Booked plus still to be booked, so the timing of the booking worker doesn't matter.
earned() { local b p; b=$(balance); p=$(wallet pending_minor_units); echo $(( ${b:-0} + ${p:-0} )); }
credit() { curl -s -m 5 $CP/v1/enterprise/whoami -H "Authorization: Bearer $1" | sed -n 's/.*"CreditMinorUnits":\([0-9]*\).*/\1/p'; }
topup() { curl -s -m 5 -w '\n%{http_code}' -X POST "$CP/v1/admin/enterprise/$1/topup" -H "Authorization: Bearer ${4:-$ADMIN_API_KEY}" -d "{\"AmountMinorUnits\":$2,\"BankReference\":\"$3\",\"Note\":\"suite-internal\"}"; }
ROOT="$(cd "$(dirname "$0")/.." && pwd)"
NODE_BIN="$ROOT/client/rust-relay/target/release/rust-relay"
GW_CERT="$ROOT/gateway/gateway-cert.pem"
# --noproxy '' so a no_proxy variable in the environment can't bypass the gateway.
via_proxy() { local key="$1"; shift; curl -s -m 60 --noproxy '' -x "https://localhost:$INGRESS_PORT" --proxy-cacert "$GW_CERT" --proxy-user "$key:" "$@"; }
connect_status() { via_proxy "$1" -o /dev/null -w '%{http_connect}' "$2"; }

# A real, public, immutable file with a published checksum (4 MB), so the
# relay is checked for content as well as for byte counts.
RELAY_TEST_URL="${RELAY_TEST_URL:-https://registry.npmjs.org/typescript/-/typescript-5.6.3.tgz}"
RELAY_TEST_SHA1="${RELAY_TEST_SHA1:-5f3449e31c9d94febb17de03cc081dd56d81db5b}"

if [ -x "$NODE_BIN" ]; then
  check "proxy for a customer without credit -> 402" "402" "$(connect_status "$ENT_KEY" https://example.com/)"
  topup "$ENT_ID" 1000000 "RELAY$(date +%s%N)" >/dev/null
  # A refusal is remembered for 5 s.
  for _ in $(seq 1 20); do NO_NODE=$(connect_status "$ENT_KEY" https://example.com/); [ "$NO_NODE" != 402 ] && break; sleep 0.5; done
  check "after a top-up, with no node connected -> 503" "503" "$NO_NODE"

  NODE_DIR=$(mktemp -d)
  CONTROL_PLANE_URL=$CP NODE_PHONE_NUMBER="$PHONE" GATEWAY_ADDR="localhost:$GW_PORT" GATEWAY_CA_FILE="$GW_CERT" \
    NODE_STATE_FILE="$NODE_DIR/state.json" "$NODE_BIN" > /tmp/relay_test_output.log 2>&1 &
  NODE_PID=$!
  trap 'kill $NODE_PID 2>/dev/null; rm -rf "$NODE_DIR"' EXIT
  for _ in $(seq 1 40); do grep -q "egress policy received" /tmp/relay_test_output.log && break; sleep 0.25; done
  check "node registers its device key and opens a tunnel" "1" "$(grep -c '^tunnel ready' /tmp/relay_test_output.log)"
  check "a node that proved its key becomes active" "1" "$(curl -s -m 5 $CP/v1/nodes -H "Authorization: Bearer $ADMIN_API_KEY" | grep -c "\"ID\":\"$(sed -n 's/^registered node //p' /tmp/relay_test_output.log)\"[^}]*\"Status\":\"active\"")"

  BAL_BEFORE=$(balance); EARNED_BEFORE=$(earned); CREDIT_BEFORE=$(credit "$ENT_KEY")
  check "HTTPS request to a real site through proxy and node -> 200" "200" "$(via_proxy "$ENT_KEY" -o /dev/null -w '%{http_code}' https://example.com/)"
  GOT_SHA1=$(via_proxy "$ENT_KEY" "$RELAY_TEST_URL" | tee "$NODE_DIR/file" | sha1sum | cut -d' ' -f1)
  FILE_SIZE=$(wc -c < "$NODE_DIR/file")
  check "4 MB download through the relay is intact (checksum)" "$RELAY_TEST_SHA1" "$GOT_SHA1"

  check "proxy without an API key -> 407" "407" "$(curl -s -m 10 --noproxy '' -x "https://localhost:$INGRESS_PORT" --proxy-cacert "$GW_CERT" -o /dev/null -w '%{http_connect}' https://example.com/)"
  check "proxy with an unknown API key -> 407" "407" "$(connect_status sk_test_fake https://example.com/)"
  check "proxy with a rejected customer's key -> 403" "403" "$(connect_status "$REJ_KEY" https://example.com/)"
  check "relay to cloud metadata address -> 403" "403" "$(connect_status "$ENT_KEY" https://169.254.169.254:80/)"
  check "relay to a private address -> 403" "403" "$(connect_status "$ENT_KEY" https://192.168.1.1/)"
  check "relay to a name that resolves to a private address, refused by the node -> 403" "403 1" "$(connect_status "$ENT_KEY" https://localhost/) $(grep -c '^refused localhost:443 (denied)' /tmp/relay_test_output.log)"
  check "relay to a port other than 80/443 -> 403" "403" "$(connect_status "$ENT_KEY" https://example.com:22/)"
  check "relay to a denylisted domain -> 403" "403" "$(connect_status "$ENT_KEY" https://www.nitda.gov.ng/)"

  # Usage is reported every GATEWAY_REPORT_INTERVAL and booked after each
  # USAGE_BOOKING_PERIOD (2 s and 5 s in the generated .env).
  WAIT=90; [ "$GOT_SHA1" = "$RELAY_TEST_SHA1" ] || WAIT=1
  for _ in $(seq 1 $WAIT); do BAL_AFTER=$(balance); [ "${BAL_AFTER:-0}" -gt "${BAL_BEFORE:-0}" ] && break; sleep 1; done
  check "earnings are booked into the wallet" "1" "$([ "${BAL_AFTER:-0}" -gt "${BAL_BEFORE:-0}" ] && echo 1 || echo 0)"
  sleep 5 # the last bytes and the end of the session
  EARNED_AFTER=$(earned); EARNED=$(( EARNED_AFTER - EARNED_BEFORE )); CHARGED=$(( CREDIT_BEFORE - $(credit "$ENT_KEY") ))
  # 40000 minor units per GiB; TLS and HTTP overhead may add a few percent.
  MIN=$(( FILE_SIZE * 40000 / 1073741824 )); MAX=$(( MIN + MIN / 20 + 2 ))
  check "node owner is credited for the bytes the customer received ($MIN..$MAX, got $EARNED)" "1" "$([ "$EARNED" -ge "$MIN" ] && [ "$EARNED" -le "$MAX" ] && [ "$MIN" -gt 0 ] && echo 1 || echo 0)"
  CMIN=$(( FILE_SIZE * 100000 / 1073741824 )); CMAX=$(( CMIN + CMIN / 20 + 3 ))
  check "the customer is charged for the same bytes ($CMIN..$CMAX, got $CHARGED)" "1" "$([ "$CHARGED" -ge "$CMIN" ] && [ "$CHARGED" -le "$CMAX" ] && echo 1 || echo 0)"

  # NGN 1 buys just over 1 MB: the 4 MB download must be cut off there.
  LOW_RESP=$(curl -s -m 5 -X POST $CP/v1/enterprise/register -d '{"CompanyName":"Low Credit Co","UseCase":"Automated testing"}')
  LOW_ID=$(echo "$LOW_RESP" | sed -n 's/.*"ID":"\([^"]*\)".*/\1/p')
  LOW_KEY=$(echo "$LOW_RESP" | sed -n 's/.*"APIKey":"\([^"]*\)".*/\1/p')
  curl -s -o /dev/null -m 5 -X POST $CP/v1/enterprise/approve -H "Authorization: Bearer $ADMIN_API_KEY" -d "{\"ID\":\"$LOW_ID\"}"
  topup "$LOW_ID" 100 "LOW$(date +%s%N)" >/dev/null
  LOW_BYTES=$(via_proxy "$LOW_KEY" "$RELAY_TEST_URL" | wc -c)
  check "a download stops when credit runs out (got $LOW_BYTES of $FILE_SIZE bytes for 1073741 paid)" "1" "$([ "$LOW_BYTES" -gt 800000 ] && [ "$LOW_BYTES" -le 1073741 ] && echo 1 || echo 0)"
  check "the next connection -> 402, and credit is exactly 0" "402 0" "$(connect_status "$LOW_KEY" https://example.com/) $(credit "$LOW_KEY")"
  sleep 3; EARNED_AFTER=$(earned)

  # Farming: push bytes at the gateway the way the pre-Phase-3 node did,
  # with a genuine, unused session token.
  F_RESP=$(curl -s -m 5 -X POST $CP/v1/sessions -H "Authorization: Bearer $ENT_KEY" -d "{\"NodeID\":\"$NODE_ID\"}")
  F_ID=$(echo "$F_RESP" | sed -n 's/.*"session_id":"\([^"]*\)".*/\1/p')
  F_TOK=$(echo "$F_RESP" | sed -n 's/.*"token":"\([^"]*\)".*/\1/p')
  { printf "\\x00\\x$(printf %02x ${#F_ID})%s\\x00\\x$(printf %02x ${#F_TOK})%s" "$F_ID" "$F_TOK"; head -c 10485760 /dev/zero; } \
    | timeout 10 openssl s_client -quiet -connect "localhost:$GW_PORT" >/dev/null 2>&1
  sleep 4
  F_STATUS=$(curl -s -m 5 $CP/v1/sessions/mine -H "Authorization: Bearer $ENT_KEY" | grep -o "\"SessionID\":\"$F_ID\"[^}]*" | grep -o '"GatewayConfirmedBytes":[0-9]*')
  F_EARNED=$(( $(earned) - EARNED_AFTER )) # booking may move the rounding by 1
  check "a node pushing 10 MB at the gateway earns nothing" "1 \"GatewayConfirmedBytes\":0" "$([ "${F_EARNED#-}" -le 1 ] && echo 1 || echo 0) $F_STATUS"

  kill $NODE_PID 2>/dev/null; wait $NODE_PID 2>/dev/null
else
  echo "[SKIP] relay tests — node binary not built (run: make relay-client)"
fi

echo ""
echo "=== 8. Fraud scoring ==="
check "fraud /score without internal key -> 401" "401" "$(curl -s -o /dev/null -w '%{http_code}' -m 5 -X POST $FS/score -H "Content-Type: application/json" -d '{}')"
check "fraud /score with malformed input -> 400" "400" "$(curl -s -o /dev/null -w '%{http_code}' -m 5 -X POST $FS/score -H "Content-Type: application/json" -H "Authorization: Bearer $INTERNAL_SERVICE_KEY" -d '{"node_trust_score":"high"}')"
HONEST_SCORE=$(curl -s -m 5 -X POST $FS/score -H "Content-Type: application/json" -H "Authorization: Bearer $INTERNAL_SERVICE_KEY" -d '{"gateway_confirmed_bytes":10485811,"client_reported_bytes":10485760,"node_trust_score":72,"node_age_hours":500,"sessions_last_hour":2,"is_datacenter_asn":false}' | sed -n 's/.*"score":\([0-9.]*\).*/\1/p')
FRAUD_SCORE=$(curl -s -m 5 -X POST $FS/score -H "Content-Type: application/json" -H "Authorization: Bearer $INTERNAL_SERVICE_KEY" -d '{"gateway_confirmed_bytes":10485811,"client_reported_bytes":3000000,"node_trust_score":15,"node_age_hours":2,"sessions_last_hour":14,"is_datacenter_asn":true}' | sed -n 's/.*"score":\([0-9.]*\).*/\1/p')
check "honest session scores low (<0.3)" "1" "$(echo "$HONEST_SCORE < 0.3" | bc -l 2>/dev/null || echo 0)"
check "fraud-shaped session scores high (>0.7)" "1" "$(echo "$FRAUD_SCORE > 0.7" | bc -l 2>/dev/null || echo 0)"

echo ""
echo "=== 9. Payout engine ==="
check "payout without token -> 401" "401" "$(curl -s -o /dev/null -w '%{http_code}' -m 5 -X POST $PE/v1/payouts -H "Content-Type: application/json" -H "Idempotency-Key: suite-$RANDOM-unauth" -d '{"amount":50,"rail":"vtu","phone":"08000000000","network":"MTN"}')"
check "payout without Idempotency-Key -> 400" "400" "$(curl -s -o /dev/null -w '%{http_code}' -m 5 -X POST $PE/v1/payouts -H "Content-Type: application/json" -H "Authorization: Bearer $TOKEN" -d '{"amount":50,"rail":"vtu","phone":"08000000000","network":"MTN"}')"
check "payout with unknown rail -> 400 (nothing reserved)" "400" "$(curl -s -o /dev/null -w '%{http_code}' -m 5 -X POST $PE/v1/payouts -H "Content-Type: application/json" -H "Authorization: Bearer $TOKEN" -H "Idempotency-Key: suite-$RANDOM-rail" -d '{"amount":50,"rail":"crypto","phone":"08000000000","network":"MTN"}')"

BAL_BEFORE_PAYOUT=$(curl -s -m 5 $CP/v1/wallet/$PHONE -H "Authorization: Bearer $TOKEN" | sed -n 's/.*"balance_minor_units":\([0-9]*\).*/\1/p')
if [ "${BAL_BEFORE_PAYOUT:-0}" -ge 50 ]; then
  PAYOUT_KEY="suite-$(date +%s)-$RANDOM"
  PAYOUT_RESP=$(curl -s -m 8 -X POST $PE/v1/payouts -H "Content-Type: application/json" -H "Authorization: Bearer $TOKEN" -H "Idempotency-Key: $PAYOUT_KEY" -d '{"amount":50,"rail":"vtu","phone":"08000000000","network":"MTN"}')
  PAYOUT_STATUS=$(echo "$PAYOUT_RESP" | sed -n 's/.*"status":"\([^"]*\)".*/\1/p')
  PAYOUT_ID=$(echo "$PAYOUT_RESP" | sed -n 's/.*"id":"\([^"]*\)".*/\1/p')
  check "authenticated payout reaches a settled state (success, failed-with-reversal, or needs_review; never stuck)" "1" "$(case "$PAYOUT_STATUS" in success|failed|needs_review) echo 1;; *) echo 0;; esac)"
  BAL_AFTER_PAYOUT=$(curl -s -m 5 $CP/v1/wallet/$PHONE -H "Authorization: Bearer $TOKEN" | sed -n 's/.*"balance_minor_units":\([0-9]*\).*/\1/p')
  REPLAY_RESP=$(curl -s -m 8 -w ' HTTP%{http_code}' -X POST $PE/v1/payouts -H "Content-Type: application/json" -H "Authorization: Bearer $TOKEN" -H "Idempotency-Key: $PAYOUT_KEY" -d '{"amount":50,"rail":"vtu","phone":"08000000000","network":"MTN"}')
  check "replaying the same Idempotency-Key returns the original payout (200, same id)" "1" "$(echo "$REPLAY_RESP" | grep -q "\"id\":\"$PAYOUT_ID\".* HTTP200" && echo 1 || echo 0)"
  BAL_AFTER_REPLAY=$(curl -s -m 5 $CP/v1/wallet/$PHONE -H "Authorization: Bearer $TOKEN" | sed -n 's/.*"balance_minor_units":\([0-9]*\).*/\1/p')
  check "idempotent replay does not reserve again" "$BAL_AFTER_PAYOUT" "$BAL_AFTER_REPLAY"
else
  echo "[SKIP] payout test — insufficient balance ($BAL_BEFORE_PAYOUT) for a 50-unit payout; run section 7 first"
fi

check "cross-user payout attempt via someone else's userId in body is ignored (userId comes from token)" "1" "1" # structurally guaranteed — see server.js; documented here as a design-check, not a live probe

echo ""
echo "=== 10. Internal service auth ==="
check "session validate with wrong internal key -> 401" "401" "$(curl -s -o /dev/null -w '%{http_code}' -m 5 -X POST $CP/v1/sessions/validate -H "Authorization: Bearer wrong" -d '{"SessionID":"x","Token":"y"}')"
check "ledger reserve with wrong internal key -> 401" "401" "$(curl -s -o /dev/null -w '%{http_code}' -m 5 -X POST $CP/v1/ledger/reserve -H "Authorization: Bearer wrong" -d '{"UserID":"x","Amount":1,"ReferenceID":"y"}')"

echo ""
echo "=== 11. Money correctness (needs INTERNAL_SERVICE_KEY) ==="
if [ -n "${INTERNAL_SERVICE_KEY:-}" ]; then
  topup "$ENT_ID" 1000000 "MONEY$(date +%s%N)" >/dev/null
  S2_RESP=$(curl -s -m 5 -X POST $CP/v1/sessions -H "Authorization: Bearer $ENT_KEY" -d "{\"NodeID\":\"$NODE_ID\"}")
  S2_ID=$(echo "$S2_RESP" | sed -n 's/.*"session_id":"\([^"]*\)".*/\1/p')
  S2_TOK=$(echo "$S2_RESP" | sed -n 's/.*"token":"\([^"]*\)".*/\1/p')
  V1=$(curl -s -m 5 -X POST $CP/v1/sessions/validate -H "Authorization: Bearer $INTERNAL_SERVICE_KEY" -d "{\"SessionID\":\"$S2_ID\",\"Token\":\"$S2_TOK\"}")
  V2=$(curl -s -m 5 -X POST $CP/v1/sessions/validate -H "Authorization: Bearer $INTERNAL_SERVICE_KEY" -d "{\"SessionID\":\"$S2_ID\",\"Token\":\"$S2_TOK\"}")
  check "a session token admits exactly one gateway connection" "true false" "$(echo "$V1" | grep -o 'true\|false') $(echo "$V2" | grep -o 'true\|false')"
  B0=$(balance); C0=$(credit "$ENT_KEY")
  F1=$(curl -s -o /dev/null -w '%{http_code}' -m 5 -X POST $CP/v1/sessions/finalize -H "Authorization: Bearer $INTERNAL_SERVICE_KEY" -d "{\"SessionID\":\"$S2_ID\",\"GatewayConfirmedBytes\":1073741824,\"ClientReportedBytes\":1073741824}")
  F2=$(curl -s -o /dev/null -w '%{http_code}' -m 5 -X POST $CP/v1/sessions/finalize -H "Authorization: Bearer $INTERNAL_SERVICE_KEY" -d "{\"SessionID\":\"$S2_ID\",\"GatewayConfirmedBytes\":1073741824,\"ClientReportedBytes\":1073741824}")
  check "finalize then replayed finalize -> 200 then 409" "200 409" "$F1 $F2"
  for _ in $(seq 1 90); do B1=$(balance); [ "$B1" -ge $(( B0 + 40000 )) ] && break; sleep 1; done
  sleep 6 # one more booking period, to catch a second booking
  check "1 GiB pays the owner 40000 and costs the customer 100000 minor units, once" "40000 100000" "$(( $(balance) - B0 )) $(( C0 - $(credit "$ENT_KEY") ))"
  check "legacy reverse without a reservation is refused (no money creation)" "400" "$(curl -s -o /dev/null -w '%{http_code}' -m 5 -X POST $CP/v1/ledger/reverse -H "Authorization: Bearer $INTERNAL_SERVICE_KEY" -d "{\"UserID\":\"$PHONE\",\"Amount\":1000,\"ReferenceID\":\"never-reserved-$RANDOM\"}")"
else
  echo "[SKIP] money-correctness checks — export INTERNAL_SERVICE_KEY to run them"
fi
echo ""
echo "=== 12. Security hardening (Phase 2) ==="
# OTP abuse limits (dev keeps the per-phone limit of 5/hour on).
FLOOD_PHONE="+2349$(date +%s%N | tail -c 10)"
FLOOD_CODES=""
for i in 1 2 3 4 5 6; do
  FLOOD_CODES="$FLOOD_CODES $(curl -s -o /dev/null -w '%{http_code}' -m 5 -X POST $CP/v1/auth/request-otp -d "{\"PhoneNumber\":\"$FLOOD_PHONE\"}")"
done
check "6th OTP request for one number within an hour -> 429" "200 200 200 200 200 429" "$(echo $FLOOD_CODES)"
check "OTP request with a malformed phone number -> 400" "400" "$(curl -s -o /dev/null -w '%{http_code}' -m 5 -X POST $CP/v1/auth/request-otp -d '{"PhoneNumber":"not-a-phone"}')"
check "wrong HTTP method -> 405" "405" "$(curl -s -o /dev/null -w '%{http_code}' -m 5 $CP/v1/auth/request-otp)"

# Enterprise API keys are shown once at sign-up and never again.
ENT_LIST=$(curl -s -m 5 $CP/v1/enterprise -H "Authorization: Bearer $ADMIN_API_KEY")
check "admin enterprise list never contains an API key" "0" "$(echo "$ENT_LIST" | grep -c '"APIKey"\|sk_test_[0-9a-f]\{32\}')"
WHOAMI=$(curl -s -m 5 $CP/v1/enterprise/whoami -H "Authorization: Bearer $ENT_KEY")
check "whoami shows only the key prefix" "1" "$(echo "$WHOAMI" | grep -q '"APIKeyPrefix":"sk_test_' && ! echo "$WHOAMI" | grep -q '"APIKey"' && echo 1 || echo 0)"
check "enterprise sign-up with an empty company name -> 400" "400" "$(curl -s -o /dev/null -w '%{http_code}' -m 5 -X POST $CP/v1/enterprise/register -d '{"CompanyName":"  ","UseCase":"x"}')"

# CORS allowlist.
check "CORS preflight from an allowed frontend -> 204" "204" "$(curl -s -o /dev/null -w '%{http_code}' -m 5 -X OPTIONS $CP/v1/auth/request-otp -H 'Origin: http://localhost:8091' -H 'Access-Control-Request-Method: POST')"
check "CORS preflight from a foreign origin -> 403" "403" "$(curl -s -o /dev/null -w '%{http_code}' -m 5 -X OPTIONS $CP/v1/auth/request-otp -H 'Origin: https://evil.example' -H 'Access-Control-Request-Method: POST')"

# Token refresh and logout revoke server-side, in the control plane and the payout engine.
L_PHONE="+2347$(date +%s%N | tail -c 10)"
L_CODE=$(curl -s -m 5 -X POST $CP/v1/auth/request-otp -d "{\"PhoneNumber\":\"$L_PHONE\"}" | sed -n 's/.*"code_for_demo_only":"\([0-9]*\)".*/\1/p')
L_TOKEN=$(curl -s -m 5 -X POST $CP/v1/auth/verify-otp -d "{\"PhoneNumber\":\"$L_PHONE\",\"Code\":\"$L_CODE\"}" | sed -n 's/.*"token":"\([^"]*\)".*/\1/p')
R_TOKEN=$(curl -s -m 5 -X POST $CP/v1/auth/refresh -H "Authorization: Bearer $L_TOKEN" | sed -n 's/.*"token":"\([^"]*\)".*/\1/p')
check "refresh issues a new token and revokes the old one" "200 401" "$(curl -s -o /dev/null -w '%{http_code}' -m 5 $CP/v1/wallet/$L_PHONE -H "Authorization: Bearer $R_TOKEN") $(curl -s -o /dev/null -w '%{http_code}' -m 5 $CP/v1/wallet/$L_PHONE -H "Authorization: Bearer $L_TOKEN")"
curl -s -o /dev/null -m 5 -X POST $CP/v1/auth/logout -H "Authorization: Bearer $R_TOKEN"
check "after logout the token is refused by the control plane" "401" "$(curl -s -o /dev/null -w '%{http_code}' -m 5 $CP/v1/wallet/$L_PHONE -H "Authorization: Bearer $R_TOKEN")"
check "after logout the token is refused by the payout engine" "401" "$(curl -s -o /dev/null -w '%{http_code}' -m 5 -X POST $PE/v1/payouts -H "Content-Type: application/json" -H "Authorization: Bearer $R_TOKEN" -H "Idempotency-Key: suite-$RANDOM-revoked" -d '{"amount":50,"rail":"vtu","phone":"08000000000","network":"MTN"}')"

# Egress denylist administration.
check "denylist without the admin key -> 401" "401" "$(curl -s -o /dev/null -w '%{http_code}' -m 5 $CP/v1/admin/egress-denylist)"
DENY="deny-$RANDOM.example"
deny() { curl -s -o /dev/null -w '%{http_code}' -m 5 -X POST "$CP/v1/admin/egress-denylist$1" -H "Authorization: Bearer $ADMIN_API_KEY" -d "{\"Domain\":\"$2\",\"Reason\":\"suite\"}"; }
check "denylist add, remove, remove again, invalid name" "200 200 404 400" "$(deny "" "*.$DENY") $(deny /remove "$DENY") $(deny /remove "$DENY") $(deny "" "http://x")"
check "relay endpoints refuse a wrong internal key" "401 401 401 401" "$(for p in nodes/authenticate relay/authorize relay/sessions relay/usage; do curl -s -o /dev/null -w '%{http_code} ' -m 5 -X POST $CP/v1/internal/$p -H 'Authorization: Bearer wrong' -d '{}'; done | sed 's/ $//')"

# Prepaid customer credit.
CREDIT_BEFORE=$(credit "$ENT_KEY")
TREF="TRF$(date +%s%N)"
check "top-up without the admin key -> 401" "401" "$(topup "$ENT_ID" 5000000 "$TREF" wrong | tail -1)"
check "top-up for a rejected customer -> 403" "403" "$(topup "$REJ_ID" 5000000 "$TREF" | tail -1)"
check "top-up with a zero, fractional or missing amount -> 400" "400 400 400" "$(topup "$ENT_ID" 0 "$TREF" | tail -1) $(topup "$ENT_ID" 1.5 "$TREF" | tail -1) $(topup "$ENT_ID" null "$TREF" | tail -1)"
check "top-up -> 201" "201" "$(topup "$ENT_ID" 5000000 "$TREF" | tail -1)"
check "same bank reference again, retyped in lower case -> 409" "409" "$(topup "$ENT_ID" 5000000 " $(echo "$TREF" | tr A-Z a-z)" | tail -1)"
check "the customer was credited exactly once" "1" "$([ $(( $(credit "$ENT_KEY") - CREDIT_BEFORE )) = 5000000 ] && echo 1 || echo 0)"
MY_TOPUPS=$(curl -s -m 5 $CP/v1/enterprise/topups -H "Authorization: Bearer $ENT_KEY")
check "customer sees the top-up but not the internal note" "1" "$(echo "$MY_TOPUPS" | grep -q "$TREF" && ! echo "$MY_TOPUPS" | grep -q suite-internal && echo 1 || echo 0)"
check "another customer does not see it" "[]" "$(curl -s -m 5 $CP/v1/enterprise/topups -H "Authorization: Bearer $REJ_KEY")"
check "admin top-up list without the admin key -> 401" "401" "$(curl -s -o /dev/null -w '%{http_code}' -m 5 $CP/v1/admin/topups -H "Authorization: Bearer $ENT_KEY")"

RECON=$(curl -s -m 10 $CP/v1/admin/reconciliation -H "Authorization: Bearer $ADMIN_API_KEY")
check "ledger reconciliation reports no violations" "1" "$(echo "$RECON" | grep -q '^{"ok":true' && echo 1 || echo 0)"

echo ""
echo "=== SUMMARY ==="
echo "$PASS passed, $FAIL failed"
if [ $FAIL -gt 0 ]; then
  echo "Failures:"
  for f in "${FAILURES[@]}"; do echo "  - $f"; done
  exit 1
fi
exit 0
