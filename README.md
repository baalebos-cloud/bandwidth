# Bandwidth Monetization Platform — Reference Implementation

A working reference implementation of the platform blueprint (see
`docs/`): **gateway-authoritative metering, KYB-gated enterprise access,
an append-only ledger backed by real Postgres, an idempotent payout
orchestrator with a real VTU adapter, ML-based fraud scoring, a proven
real WireGuard tunnel, and an Android client.** This is closer to a full
system than a single MVP-loop proof now, but read the "Honest status per
component" section below before treating any one piece as production-
ready — some are fully tested end-to-end, some are proven in isolation,
and one (mobile) is uncompiled.

Every backend component was compiled and run in the build sandbox, most
against a real Postgres database, not in-memory state. The bugs listed
below were found by actually running the system, not by re-reading the
design.

## What's in here

```
bandwidth-platform/
  control-plane/            Go — node registry, KYB gate, session issuance, Postgres-backed ledger
  gateway/                   Go — customer HTTPS proxy, node tunnels, authoritative byte counter
  client/rust-relay/         Rust — reference node (tunnel to the gateway, own egress safety rules)
  payout-engine/             Node.js — idempotent payout orchestrator + real VTpass adapter
  fraud-service/             Python/Flask — trained scikit-learn fraud-scoring model + API
  wireguard/                 A real, proven userspace WireGuard tunnel (built + tested here)
  mobile/                    Android/Kotlin client — real source, uncompiled (see mobile/README.md)
  ios/                        iOS/Swift client — real source, unvalidated, NetworkExtension-based (see ios/BandwidthPlatform/README.md)
  frontend/admin-console/     Internal ops UI — KYB queue, node trust, sessions, fraud scores, payouts
  frontend/wallet-dashboard/  Consumer-facing earnings + redemption UI
  frontend/enterprise-portal/ B2B developer console — signup, KYB status, API key, quickstart
  db/schema.sql               The Postgres schema actually running behind control-plane
  docs/                       The architecture blueprint and phased roadmap
  scripts/gen-cert.sh         Generates a throwaway local TLS cert for the demo
  .env.example                Config for Postgres, the fraud service, and real VTpass credentials
```

## Latest full test run (this session)

A complete pass across everything, run fresh in the build sandbox rather
than assumed from prior sessions:

| Suite | Result |
|---|---|
| Backend (`scripts/backend-test.sh`) — 78 assertions (incl. the live relay checks) | **78/78 passed** |
| Frontend real-browser tests (`frontend/tests/ui-test.js`) — 26 assertions (incl. a stored-XSS probe) | **26/26 passed**, zero console/page errors |
| WireGuard standalone tunnel | Fresh keys, fresh interfaces, real encrypted ICMP traffic, 0% packet loss |
| VTpass adapter | Fails cleanly (not silently) with no credentials configured; rejects an unsupported network before attempting any network call |
| Fraud model | Retrains reproducibly (fixed seed) to the same 0.9991 ROC-AUC |
| Android Kotlin | Re-verified clean with a real compiler — zero genuine syntax errors |

One real process lesson from this run, not a code bug: fraud-service
intermittently failed to bind when several services were backgrounded in
rapid succession in the same shell command — confirmed by running it
alone immediately after, where it started cleanly every time. The fix
was a pre-flight reachability check (real HTTP calls, not "I started it a
moment ago") before trusting any service is actually up — see
`scripts/backend-test-README.md` for the full note. Genuinely
intermittent sandbox behavior, not a bug in the service itself.

## Honest status per component

| Component | Status |
|---|---|
| control-plane, gateway, rust-relay | Compiled, run, and verified end-to-end repeatedly, now against real Postgres |
| Persistent DB (Postgres) | **Real.** Schema loaded, control-plane rewritten against `database/sql` + `lib/pq`. Proven durable: data survived across separate tool-call/process boundaries when the app processes didn't |
| ML fraud scoring | **Real.** A `RandomForestClassifier` trained on synthetic-but-structured data (0.999 ROC-AUC on a held-out split), served via Flask, called for every finished session, verified to correctly separate honest sessions (score 0.001) from fraud-shaped ones (score 0.994) it wasn't explicitly trained on |
| VTU wiring (VTpass adapter) | **Code-complete against the real, documented API contract** (real endpoint paths, real `request_id` format rules, real header shape). **Not tested against the live API** — no credentials available in this sandbox. Verified to fail cleanly without credentials rather than silently no-op |
| WireGuard | **Proven working** as a standalone tunnel — real keys, real handshake, real encrypted ICMP and TCP/HTTP traffic, all actually run in this sandbox. **Not yet wired into the gateway/client transport** — see `wireguard/README.md` for exactly what remains |
| Mobile — Android (Kotlin) | Real source, syntax-checked with an actual Kotlin compiler (zero genuine errors found — see `mobile/README.md`). **Never compiled into an APK or run** — no Android SDK in this sandbox |
| Mobile — iOS (Swift) | Real source against documented Apple APIs, using the architecturally-correct `NetworkExtension`/`NEPacketTunnelProvider` mechanism (a normal background app cannot do what this needs on iOS — see `ios/BandwidthPlatform/README.md`). **Not even syntax-checked** — no Swift/Apple-framework toolchain available in this Linux sandbox at all, a strictly lower confidence level than Android |
| Frontends | **Genuinely tested now, not just built.** All three real login flows were driven end-to-end in an actual headless Chromium browser (Playwright) against the live backend — not simulated via curl. This caught and led to fixing two real frontend bugs a curl-based check structurally could not have found — see `frontend/tests/README.md` |
| Authentication | **Real.** OTP-based user login, enterprise API-key auth, admin-key auth, and internal service-to-service auth — all implemented, wired into every relevant endpoint, and verified end-to-end including the negative cases (wrong key, cross-user access, pre-approval session attempts) — see "Authentication" below |

## The core guarantee this demonstrates

**No enterprise client gets a session, and no node gets paid, without
passing through explicit gates — and the number that gets charged and paid
is always the gateway's own count, never the client's claim.**

Concretely, in `control-plane/store.go` (now Postgres-backed):
- `CreateSession()` refuses to issue a session token unless the enterprise
  client's `kyb_status == 'approved'` and the node isn't flagged as a
  datacenter ASN or banned — enforced by a real SQL query against
  persisted state, not an in-memory map that resets on restart.
- `BookUsage()` (`usage.go`) is the *only* place bytes become money. It
  works from the gateway's own measured byte count, and charges the customer
  and pays the node owner in one ledger group. `FinalizeSession()` only
  closes a session.
- Finished sessions are scored by the fraud service in the background and
  logged to `fraud_score_log`. A scoring outage never blocks money; the
  session just stays "unscored" in the admin console.

## The relay (Phase 3a)

```
customer --HTTPS proxy (CONNECT)--> gateway :8443
                                       | picks a node, opens a stream
node --one outbound TLS 1.3 tunnel--> gateway :9443   (yamux)
node --TCP--> target site
```

Customers use any HTTP client with an HTTPS proxy. Options go in the proxy
username after the API key: `sk_...-country-ng-session-abc123` asks for a
Nigerian node and keeps using the same one for that session name. The
customer's own TLS runs end to end; the gateway never sees plaintext.

| Property | How | Verified by |
|---|---|---|
| Pushing bytes earns nothing | Bytes count only on streams the gateway opened for a customer, once handed on. A node that opens a stream of its own is disconnected, and the old byte-sink protocol is gone. | Go tests + backend suite (10 MB pushed, 0 credited) |
| Nodes prove who they are | Ed25519 device key registered at login. The node signs a fresh challenge plus the gateway certificate it sees, so a captured proof is useless elsewhere. The first valid proof moves a node from `pending_verification` to `active`. | Go + DB integration tests |
| Bans reach live tunnels | Every 30 s the gateway checks its connected nodes with the control plane. | Go + DB integration tests |
| KYB gate unchanged | Each session is issued by `CreateSession()`. Unknown key: `407` (the proxy form of `401`); not approved: `403`. An approved key is remembered for 30 s. | Go tests + backend suite |
| No access to the owner's network | The gateway and the node each refuse non-public addresses and ports other than 80/443. The node checks the resolved address and dials exactly that one, which defeats DNS rebinding. | Go + Rust tests, backend suite |
| Domain denylist | `GET`/`POST /v1/admin/egress-denylist`, `POST .../remove`. Covers subdomains, pushed to connected nodes, enforced on both sides. Starts with `gov.ng`, `mil.ng`, `gov`, `mil`. Nothing is relayed until a list has loaded. | Go + Rust tests, backend suite |
| Audit trail | One JSON line per customer connection on the gateway's stdout: customer, node, session, target, bytes, result. Never the API key. | Inspected during live runs |

One session covers a customer's traffic on one node, not one connection,
and ends after 60 s without connections. `SIGTERM` reports open sessions
before the gateway exits; a crash loses at most the last 10 s of traffic.

Known limits of this milestone:

- **Country targeting matches nothing yet**, because no node has a known
  country until GeoLite2 is wired in. Such requests get `503`.
- The denylist is by name, so a customer connecting to a raw public IP
  address is not covered by it.
- The use case a customer declares at KYB does not restrict targets yet.
- The fraud model has only seen synthetic data and treats many sessions
  per hour as suspicious, which a busy honest node may also show.
- The Android and iOS sources still speak the old protocol and cannot
  connect to this gateway. They move to the new one in Phase 5.

## Load limits (Phase 3a.1)

Measured on one 4-core machine with simulated nodes and customers, so
treat these as relative figures, not capacity promises.

| | Before | After |
|---|---|---|
| 200 sessions finalized at once | control plane hung until restarted | all booked, about 2 s |
| Gateway restart | 0 of 30 sessions booked | 200 of 200 booked, exits in 2 s |
| One download at 100 ms round trip | 11 Mbit/s | 42 Mbit/s (`GATEWAY_STREAM_WINDOW`) |
| Connected nodes per gateway | 1,000 | 5,000 tested, limit 10,000 (`GATEWAY_MAX_NODES`) |
| Choosing among 10,000 nodes | 2.3 ms | under 1 µs |

- **Never use `s.db` while holding a transaction** in the control plane.
  It needs a second pooled connection, and enough callers doing that at
  once wait for each other for ever.
- **Fraud scoring is the slow part of a finalize** (about 65 ms each). In a
  large burst some scores pass their 2 s limit: those sessions are paid but
  left unscored (100 of 200 in the restart test). Since Phase 3b-2 scoring
  runs in the background and retries for a day.
- **Only one gateway can run usefully**: its node list is in memory.

## Customer credit (Phase 3b-1)

Customers pay by bank transfer. An admin records each transfer in the admin
console (or `POST /v1/admin/enterprise/{id}/topup` with `AmountMinorUnits`,
`BankReference` and an optional internal `Note`), and the customer sees the
credit and its top-ups in the portal.

- **A bank reference is credited once, ever**, for any customer. Spaces and
  letter case are ignored. A repeat gets `409` with the original top-up, so
  after a timeout it is safe to send the same request again.
- **Only approved customers can be credited**, and never more than NGN 100
  million at a time. A booking can't be edited or deleted, and there is no
  correction endpoint yet, so check the amount before confirming.
- **The money is in the ledger**: debit `platform_cash`, credit
  `ent:<customer id>`, in the same transaction as the top-up record.
- **Balances are read from checkpoints.** After 500 new entries the next
  balance read saves a balance in `account_checkpoints`, and later reads add
  up only what came after it. Reading an account with 1 million entries took
  about 6 ms instead of 122 ms. The table is a cache: deleting any row is safe.
- **Every wallet and customer booking must go through `bookGroup()`** (or `bookPair()`), which
  takes the account's lock. An insert that skips it can commit behind a
  checkpoint and vanish from the balance. Reconciliation compares every
  checkpoint with the full history to catch that.

## Charging for traffic (Phase 3b-2)

> **The prices are placeholders** (NGN 1,000 per GiB for customers, NGN 400
> of it for the node owner). Set `CUSTOMER_PRICE_MINOR_PER_GIB` and
> `EARNING_RATE_MINOR_PER_GIB` before charging anyone. A GiB is 2^30 bytes,
> and both directions count.

1. **Reserve.** The gateway asks the control plane for a lease: up to 1 GiB
   of one customer's credit, valid for 5 minutes. It renews at half used.
2. **Relay.** Every write takes its bytes from the lease first, so a customer
   stops at zero credit instead of going below it.
3. **Report.** Every 10 s the gateway sends each session's *total so far*
   (`POST /v1/internal/relay/usage`). Repeated reports change nothing and a
   lost one is covered by the next.
4. **Book.** After each hour a worker in the control plane turns each
   customer and node pair's usage into one ledger group: debit
   `ent:<customer id>`, credit the node owner, credit `platform_revenue`.

| Situation | What happens |
|---|---|
| Credit runs out | Open connections are cut and new ones get `402`. After a top-up, traffic flows again within 5 s |
| Daily limit reached | `429` until midnight in Lagos |
| Customer rejected | `403`, and open connections stop within minutes, when the lease is renewed |
| Gateway crashes | At most the last 10 s of traffic goes uncharged. Its credit frees itself after 5 minutes and its sessions close after 10 |
| Control plane is down | Traffic continues on the lease already held, for at most 5 minutes, and is reported afterwards |
| Booking runs twice, or in two control planes | Each usage row is booked once: it is locked and marked, and its ledger reference is unique |
| Bytes arrive for an hour already booked | They start a new row; a booked row never changes |
| Less than NGN 1 of traffic in an hour | It waits and is added to the pair's next hour, so rounding never gives small requests away. It counts against credit meanwhile |
| Price changes | Traffic is charged at the price its lease was granted at |

- **Using your own node always loses money.** The control plane refuses to
  start unless the customer price is above the node's share.
- **Owners see unbooked earnings as "On the way"** in the wallet. They can't
  be withdrawn until they are booked.
- **`make reconcile` checks** that every reported byte is in usage exactly
  once, that every booking matches its usage row, and that booking isn't
  running late.

**Upgrading.** Stop the old gateway, upgrade the control plane (migration
000007), then start the new gateway. The two versions refuse to relay with
each other: an old gateway can't open sessions, because it holds no lease,
and a new one gets no lease from an old control plane. If an old gateway is
still running after the upgrade, the sessions it already had open are still
charged, and can take a customer below zero. Customers
without credit get `402` from then on, so record their top-ups first.
Rolling the migration back keeps the usage records.

## Money-movement guarantees (Phase 1)

All of these are covered by database integration tests in
`control-plane/*_integration_test.go` (run in CI against a real
Postgres) and by section 11 of `scripts/backend-test.sh`:

- **Every byte is booked at most once.** Only the increase of a session's
  total counts, taken under a lock on the session row, and each usage row is
  booked once. A unique index on `(reference_type, reference_id, account_id, direction)` backs
  this up for every ledger booking.
- **One gateway connection per session token.** Validation atomically
  claims the session (`open → active`); a second connection is refused.
- **Earnings use integer arithmetic** (`EARNING_RATE_MINOR_PER_GIB`,
  default 40000 = NGN 400/GiB, rounding down). A 0-byte session earns
  nothing.
- **No overdrafts.** Every balance check and debit runs in one transaction
  under a per-account advisory lock.
- **Payouts are persisted and idempotent.** `payout_requests` lives in
  Postgres (it used to be in payout-engine memory). Clients send an
  `Idempotency-Key` header; a replay returns the original payout. Each
  state change (`reserved → submitted → success | failed | needs_review`)
  is booked in the same transaction as its ledger entries: success moves
  the funds from `payout_clearing` to `payout_settled`; failure returns
  them to the user exactly once.
- **Ambiguous provider outcomes never pay twice.** A timeout, network error,
  "pending" or failed requery puts the payout in `needs_review`, with no
  failover to the secondary provider and no refund. A recovery sweep
  re-queries those payouts and resolves them only on a definitive answer.
- **Reconciliation.** `make reconcile` (or `GET /v1/admin/reconciliation`)
  checks that entry groups balance, every payout has its reservation,
  failed payouts are reversed, successful ones settled, no payout is both,
  no usage is booked twice or wrongly, no wallet or customer is negative,
  every top-up is credited exactly once and every checkpoint matches the
  history.

## Authentication

Every endpoint that needs to know "who is asking" now actually checks,
rather than trusting a caller-supplied field. Five separate auth
mechanisms, each matched to what's actually asking:

| Who | Mechanism | Enforced on |
|---|---|---|
| End users (people sharing bandwidth) | Phone-based OTP login → signed token (`control-plane/auth.go`) | Node registration, wallet balance, ledger history, payout requests |
| Enterprise clients (bandwidth buyers) | Their own API key, issued once at registration | Session creation — the enterprise id is *resolved from the key*, never trusted from a request body |
| Platform operators | `ADMIN_API_KEY` | KYB approve/reject, node/session listing, unfiltered payout listing |
| Backend services (gateway, payout-engine) | Shared `INTERNAL_SERVICE_KEY` | Node login, relay sessions, usage reports, egress policy, ledger reserve/reverse |
| Nodes | Ed25519 device key, registered by the owner | Opening a tunnel to the gateway |

The user token is a hand-rolled but standard-shaped HS256 JWT
(`header.payload.signature`, HMAC-SHA256, base64url) — verified
independently by both the control plane (Go) and the payout engine
(Node.js) against a shared `AUTH_SECRET`, so the payout engine doesn't
need a network round trip just to know who's asking. This cross-language
interoperability was actually tested, not assumed: a token issued by the
Go service was verified successfully by the Node service in the same
test run.

**What was verified, end-to-end, against the live stack** (not just unit
logic in isolation):
- An admin endpoint rejects requests with no key (401) and accepts them
  with the right one.
- A session-creation request is rejected before it ever reaches the KYB
  check if the API key itself doesn't resolve to a real enterprise client
  (401), and separately rejected *after* key resolution if that
  enterprise isn't yet approved (403) — two different failure reasons,
  correctly distinguished.
- An OTP code is single-use: replaying the same correct code a second
  time is rejected.
- A wrong OTP code is rejected, and doesn't leak whether the phone number
  itself is registered.
- A user can view their own wallet (200) but is blocked (403) from
  viewing another user's wallet by number-guessing the URL.
- A payout request derives *whose* balance to debit from the verified
  token, not from a `userId` field in the request body — so a caller can
  no longer trigger a payout against someone else's balance just by
  naming their id.
- The Rust reference node performs its own real login (OTP → token → node
  registration with its device key) on first start, then authenticates
  its tunnel with that key alone.
- All three frontends' actual API call sequences were simulated against
  the live, auth-enforced backend (signup → whoami → approve → whoami →
  sessions/mine for the enterprise portal; OTP login → wallet → node
  registration for the wallet dashboard; admin-key verification →
  listings for the admin console) — not just the backend in isolation.

**Reference-build-only bypass, disclosed rather than hidden**: no SMS
provider is wired up yet (Twilio is planned for Phase 3), so in
`APP_ENV=dev` only, `POST /v1/auth/request-otp` returns the code directly
in its response (`code_for_demo_only` field) and logs it. Every frontend
surfaces this as an on-screen note rather than silently depending on it.
**In any other `APP_ENV` the field is never returned and the code is never
logged**, which means nobody can log in outside dev until SMS delivery
exists. That is deliberate.

## Security hardening (Phase 2)

| Area | What changed | Verified by |
|---|---|---|
| Stored XSS in the admin console | All three frontends escape every server value (`esc()`), scripts moved to `app.js` files with no inline handlers, and a strict CSP (`script-src 'self'`) plus nosniff / `X-Frame-Options: DENY` / `Referrer-Policy` from nginx. Admin and enterprise keys live in `sessionStorage`, not `localStorage`. | UI suite: a company name of `<img src=x onerror=...>` renders as text and never executes |
| Enterprise API keys | Stored only as SHA-256 hashes plus a display prefix (migration 000003 hashes existing keys in place, so issued keys keep working). The key is returned once, at sign-up; whoami and the admin list show only `APIKeyPrefix`. | Backend suite + DB integration test |
| OTP abuse | Codes are HMAC-keyed with `AUTH_SECRET` (a leaked table can't be reversed offline). Per phone: 60 s cooldown, 5 codes/hour, 10 failed attempts/hour across all codes. Per IP: 30 codes/hour. All answer 429 with `Retry-After`. Phones are normalised to E.164 (`0803…` and `+234803…` are one login). Code consumption is atomic. | Backend suite (6th request → 429) + DB integration tests |
| User tokens | Claims now include `iss`, `aud`, `sub`, `jti`, `orig_iat`; TTL 12 h (`USER_TOKEN_TTL`). `POST /v1/auth/refresh` rotates a token (old one revoked) up to `USER_MAX_SESSION_AGE` (30 days) after login. `POST /v1/auth/logout` and `/v1/auth/logout-all` revoke server-side. The payout engine checks `iss`/`aud` locally and asks the control plane (`/v1/internal/auth/introspect`) before any payout action, failing closed. | Backend suite (refresh, logout honoured by both services) + Node tests |
| Enterprise sign-up | Name/use-case validated (400), 10 sign-ups per IP per hour. | Backend suite + DB integration test |
| HTTP surface | Method-specific routes (405 on the wrong method), 64 KiB body limit, server read/write/idle timeouts, panic recovery, `Cache-Control: no-store`, and a CORS allowlist (`CORS_ALLOWED_ORIGINS`, default: the three local frontends) instead of `*`. | Go unit tests + backend suite |
| Fraud service | `/score` requires the internal service key (constant-time compare), validates input (400), caps body size, and refuses to start outside dev without a strong key. Scoring stays fail-open. | pytest + backend suite |
| Gateway | 10 s handshake deadline, 60 s idle timeout, per-session byte cap (`GATEWAY_MAX_SESSION_BYTES`, 10 GiB, no bytes pass the cap), frame size limits, and caps on customer connections (`GATEWAY_MAX_CONNS`) and nodes (`GATEWAY_MAX_NODES`). | Go unit tests |

Still open and planned for milestone 3c: user ids are still phone numbers
(opaque `usr_…` ids are planned).

**Demo secrets, disclosed rather than hidden**: `ADMIN_API_KEY`,
`INTERNAL_SERVICE_KEY`, and `AUTH_SECRET` all fall back to hardcoded
`DEMO-ONLY-INSECURE-...` values with a loud startup warning if not set —
convenient for local testing, and impossible to mistake for a secure
default. Real values need to be generated and set via environment
variables (see `.env.example`) before this runs anywhere but localhost.


## Running it

### Quick start with Docker (recommended)

Requires Docker with the Compose plugin, plus Rust (for the reference
client) and Node 20+ (for the browser suite).

```bash
make env certs   # generate .env (random secrets, APP_ENV=dev) and the demo TLS cert
make up          # build all images, run migrations, start everything, wait for healthchecks
make test-unit   # Go/Node/Python unit tests (no stack needed)
make test-e2e    # backend suite (83 assertions, needs internet access) + browser suite (28 assertions)
make schema-check
make down        # or `make clean` to also drop the database volume
```

Every service exposes a health endpoint (`/healthz` on control-plane
:8080, payout-engine :8081 and gateway :9090; `/health` on fraud-service
:8082), and the test targets run a real HTTP pre-flight
(`scripts/preflight.sh`) before any suite. CI (`.github/workflows/ci.yml`)
runs the same targets on every pull request.

**Configuration guard.** Every backend service reads `APP_ENV`. With
`APP_ENV=dev` the demo fallbacks behave as described below. With any
other value (the default is `production`) the service refuses to start if
a required secret is unset, still a `DEMO-ONLY-INSECURE` value, or shorter
than 32 characters.

**Schema changes** go in a new numbered file in
`control-plane/migrations/` (applied by `control-plane migrate up`, which
compose runs automatically), and `db/schema.sql` must be updated to match.
`make schema-check` fails if they drift.

### Manual setup (no Docker)

Requires Go 1.22+ (plus Go 1.23+ only if rebuilding `wireguard-go`), Rust/
Cargo, Node.js, Python 3 with `flask`/`scikit-learn`/`joblib` installed,
and PostgreSQL. **Everything must run in one continuous shell session** —
background processes here don't persist once a session ends (Postgres
itself is the one exception — it runs as a real system service and
survives). Build steps and service starts need to happen together.

```bash
# 1. Postgres
service postgresql start
sudo -u postgres psql -c "ALTER USER postgres PASSWORD 'demo_pw_local_only';"
sudo -u postgres createdb bandwidth_platform
sudo -u postgres psql -d bandwidth_platform -c "CREATE EXTENSION IF NOT EXISTS pgcrypto;"
# (schema is applied in step 3 with `control-plane migrate up`)

# 2. Generate a local demo cert
./scripts/gen-cert.sh

# 3. Build the backend services and client
(cd control-plane && go build -o control-plane .)
(cd gateway && go build -o gateway .)
(cd client/rust-relay && cargo build --release)
./control-plane/control-plane migrate up   # applies control-plane/migrations/

# 4. Set the auth secrets (all fall back to loud, obviously-fake demo
#    defaults if unset — fine for local testing, never for anything else)
export ADMIN_API_KEY="pick-a-real-random-value"
export INTERNAL_SERVICE_KEY="pick-a-different-real-random-value"
export AUTH_SECRET="pick-a-third-real-random-value"
export APP_ENV=dev   # local demo; omit for production-mode secret checks

# 5. Start every backend service (control-plane reads DATABASE_URL, or
#    falls back to the same credentials used above — see .env.example).
#    The gateway and payout-engine need INTERNAL_SERVICE_KEY to
#    authenticate to the control plane; payout-engine also needs
#    AUTH_SECRET (to verify user tokens) and ADMIN_API_KEY (to gate its
#    own unfiltered payout listing).
(cd fraud-service && [ -d venv ] || (python3 -m venv venv && venv/bin/pip install --quiet flask scikit-learn joblib numpy pandas))
(cd fraud-service && ./venv/bin/python3 app.py > /tmp/fraud.log 2>&1 &)
(cd control-plane && ADMIN_API_KEY="$ADMIN_API_KEY" INTERNAL_SERVICE_KEY="$INTERNAL_SERVICE_KEY" AUTH_SECRET="$AUTH_SECRET" ./control-plane > /tmp/cp.log 2>&1 &)
(cd gateway && INTERNAL_SERVICE_KEY="$INTERNAL_SERVICE_KEY" ./gateway > /tmp/gw.log 2>&1 &)
(cd payout-engine && INTERNAL_SERVICE_KEY="$INTERNAL_SERVICE_KEY" AUTH_SECRET="$AUTH_SECRET" ADMIN_API_KEY="$ADMIN_API_KEY" node server.js > /tmp/pe.log 2>&1 &)
sleep 2

# 6. Start the three frontends (each on its own port)
(cd frontend/admin-console && python3 -m http.server 8090 &)
(cd frontend/wallet-dashboard && python3 -m http.server 8091 &)
(cd frontend/enterprise-portal && python3 -m http.server 8092 &)

# 7. Open them:
#    Admin console      → http://localhost:8090  (sign in with ADMIN_API_KEY)
#    Wallet dashboard    → http://localhost:8091  (sign in with a phone number)
#    Enterprise portal   → http://localhost:8092  (sign up, or sign in with an API key)
```

Generate real data through the actual auth flow rather than pre-trusted
IDs:

```bash
# Register as an enterprise (self-serve, no auth needed to register itself)
ENT_RESP=$(curl -s -X POST localhost:8080/v1/enterprise/register \
  -d '{"CompanyName":"Acme Scrapers Ltd","UseCase":"Ad verification"}')
ENT_ID=$(echo "$ENT_RESP" | sed -n 's/.*"ID":"\([^"]*\)".*/\1/p')
ENT_API_KEY=$(echo "$ENT_RESP" | sed -n 's/.*"APIKey":"\([^"]*\)".*/\1/p')

# This should be REJECTED (403) — the KYB gate before approval, now
# enforced against a real resolved API key, not a body field:
curl -i -X POST localhost:8080/v1/sessions \
  -H "Authorization: Bearer $ENT_API_KEY" -d '{"NodeID":"whatever"}'

# Approve it (needs the real ADMIN_API_KEY you set above)
curl -X POST localhost:8080/v1/enterprise/approve \
  -H "Authorization: Bearer $ADMIN_API_KEY" -d "{\"ID\":\"$ENT_ID\"}"

# Log in as a user via OTP (no SMS provider wired up in this reference
# build, so the code comes back in the response — see the Authentication
# section above)
PHONE="+2348000000001"
OTP_RESP=$(curl -s -X POST localhost:8080/v1/auth/request-otp -d "{\"PhoneNumber\":\"$PHONE\"}")
CODE=$(echo "$OTP_RESP" | sed -n 's/.*"code_for_demo_only":"\([^"]*\)".*/\1/p')
VERIFY_RESP=$(curl -s -X POST localhost:8080/v1/auth/verify-otp -d "{\"PhoneNumber\":\"$PHONE\",\"Code\":\"$CODE\"}")
USER_TOKEN=$(echo "$VERIFY_RESP" | sed -n 's/.*"token":"\([^"]*\)".*/\1/p')

# Register a node — ownership comes from the token, not a request field
NODE_RESP=$(curl -s -X POST localhost:8080/v1/nodes/register \
  -H "Authorization: Bearer $USER_TOKEN" -d '{"DeviceFingerprint":"fp-abc-123"}')
NODE_ID=$(echo "$NODE_RESP" | sed -n 's/.*"ID":"\([^"]*\)".*/\1/p')

# Start a node. It logs in as the owner, registers its own device key and
# keeps a tunnel open to the gateway (the state file makes later starts
# skip the login):
cd client/rust-relay
NODE_PHONE_NUMBER="$PHONE" ./target/release/rust-relay &
cd ../..

# Give the customer credit: NGN 5,000, in kobo
curl -X POST localhost:8080/v1/admin/enterprise/$ENT_ID/topup \
  -H "Authorization: Bearer $ADMIN_API_KEY" \
  -d '{"AmountMinorUnits":500000,"BankReference":"DEMO-0001"}'

# Browse through it as the customer. The API key is the proxy username:
curl -x https://localhost:8443 --proxy-cacert gateway/gateway-cert.pem \
  --proxy-user "$ENT_API_KEY:" https://example.com
```

Within 10 seconds the wallet dashboard (sign in with the same phone number)
shows the earnings as "On the way", and they reach the balance after the hour
ends (`USAGE_BOOKING_PERIOD`; 5 s in the `.env` that `make env` writes).
Download a few MB: less than NGN 1 of traffic waits for more. The Admin
console's Sessions tab also shows the ML fraud score. Use the
wallet's "Redeem" buttons to trigger a real payout-engine call (mock VTU
provider unless you've set `VTPASS_API_KEY`/`VTPASS_SECRET_KEY`; see
`.env.example`).

### Fraud model training (standalone)

```bash
cd fraud-service
python3 -m venv venv          # first time only — see note below on PEP 668
venv/bin/pip install flask scikit-learn joblib numpy pandas
venv/bin/python3 train.py     # regenerates fraud_model.joblib + prints a real eval report
venv/bin/python3 app.py       # serves it on :8082
```

Recent Debian/Ubuntu (including WSL) blocks system-wide `pip install`
with an "externally managed environment" error by design (PEP 668) — the
venv above is the actual fix, not a workaround. `scripts/setup.sh` does
this automatically as part of the full setup.

### Payout orchestrator demo (standalone, no other servers needed)

```bash
cd payout-engine
node demo.js    # every outcome path, against an in-memory control plane
npm test        # orchestrator, validation and HTTP tests
```

The demo shows the four outcome paths: clean success; a timeout where the
provider actually paid (recovered by requery, not retried, not refunded);
an ambiguous "pending" outcome (parked in `needs_review`, no failover, no
refund); and a definitive rejection by both providers (refunded once).

### WireGuard (standalone proof)

```bash
cd wireguard
./gateway-setup.sh <client-pubkey>     # on the gateway host
./client-setup.sh <gateway-pubkey> <gateway-ip>   # on the client host
```

See `wireguard/README.md` for the full proof (real ICMP + TCP/HTTP
traffic through a genuine encrypted tunnel) and exactly what remains to
wire this into the platform's actual transport.

## Frontends

Three separate apps for three different audiences, styled accordingly:

- **Admin console** (`frontend/admin-console`) — internal ops tool. Dense
  tables, muted compliance-toned palette, monospace for every ID and byte
  count. KYB queue, node trust scores, session ledger with the ML fraud
  score column, customer top-ups and balances, payout reconciliation.
- **Wallet dashboard** (`frontend/wallet-dashboard`) — consumer-facing,
  mobile-first, warm palette. The balance is the dominant visual element;
  redemption uses plain language, not platform jargon.
- **Enterprise portal** (`frontend/enterprise-portal`) — B2B developer
  console. Signup → KYB status banner → API key (inactive until approved)
  → curl quickstart → session history.

## Bugs found by actually running this (kept here as a record)

1. **Session token/hash mismatch** — the control plane hashed one string
   at creation but returned a different one as the token, rejecting every
   session. Fixed with a proper independent random token.
2. **Self-signed cert generated as a CA cert** — `rustls` correctly
   refused it as a leaf certificate. Fixed with explicit `CA:FALSE`,
   `keyUsage`, and `extendedKeyUsage` extensions.
3. **Background processes don't survive across separate tool
   invocations** in this build environment (Postgres, started as a real
   system service, is the one exception).
4. **Payout-engine crashed the entire process on a downstream connection
   error** — an unhandled promise rejection from a failed control-plane
   call killed the whole service, not just the one failing request. Fixed
   by wrapping the handler so downstream failures return a clean `503`.
5. **`users.id` and `ledger_entries.account_id` were declared `UUID` in
   the original schema design, but the application actually uses
   caller-supplied string keys** (`"user_demo_1"`) **and literal account
   names** (`"platform_revenue"`, `"payout_clearing"`) — neither is a
   UUID. Caught and fixed before it ever hit runtime, by tracing through
   how the columns would actually be used rather than only checking that
   the schema was internally consistent.
6. **VTpass's requery endpoint needs its own `request_id`, not the
   orchestrator's internal idempotency key** — the generic
   `callProviderWithRequery` logic assumed a single reference string
   worked for every provider. Fixed to use a provider-supplied reference
   when available, falling back to the internal key for providers (like
   the mocks) that key their own dedupe off what we sent them.
7. **Kernel WireGuard isn't available in this sandbox** (`ip link add
   type wireguard` fails with "Unknown device type" despite `/dev/net/tun`
   and `cap_net_admin` both being present — consistent with a userspace-
   networking sandbox). Worked around by building `wireguard-go`
   (userspace WireGuard) from source, which required redirecting
   `golang.org/x/*` dependencies to their GitHub mirrors and dropping the
   Windows-only `wintun` dependency, both blocked by this network's
   allowlist and neither related to whether WireGuard itself works — see
   `wireguard/build.sh`.
8. **A real Swift concurrency bug**, caught while writing (not compiling)
   `RelayCoordinator.swift`: the first draft called an actor-isolated
   method (`report(_:)`) directly from a non-actor callback closure
   (`RelaySession`'s `onBytesSent`, which fires on its own dispatch
   queue). Real Swift wouldn't compile that without an `await` the
   surrounding closure isn't marked to provide. Fixed by wrapping the
   call in `Task { await self?.report(...) }` to properly hop back onto
   the actor. Caught by reasoning through Swift's actor-isolation rules
   during review, not by a compiler — which is exactly the kind of bug
   the missing Swift toolchain (see `ios/BandwidthPlatform/README.md`)
   means a real build could still surface more of.
9. **`schema.sql` was updated with a new `otp_requests` table, but the
   already-running Postgres database was never reloaded with it** —
   the very first auth integration test surfaced a real "relation
   `otp_requests` does not exist" error. A reminder that a schema file
   in the repo and the actual state of a running database are two
   different things, and only one of them is what the code executes
   against.
10. **A double-escaped apostrophe silently broke the entire admin
    console.** `isn\\'t` (double backslash) instead of `isn't` closed a
    JavaScript string one character early, which was a parse error on
    the whole `<script>` block — every event listener on the page
    silently failed to attach. The page loaded and looked completely
    normal; clicking anything did nothing. This was invisible to every
    verification method used up to that point (curl-simulated API
    sequences, `node -c` on backend `.js` files) because none of them
    actually executed the frontend's JavaScript. Found only once a real
    headless-browser test (Playwright) was run against the live stack —
    see `frontend/tests/README.md`.
11. **Leftover unconditional `loadAll()` calls in the wallet dashboard**,
    dating from before the OTP login rewrite, fired on every page load
    regardless of auth state — hitting `/v1/wallet/` and
    `/v1/ledger/history/` with an empty user id before login completed.
    The backend correctly rejected these with 401 (auth was never the
    problem), but it was real dead code left behind by a rewrite that
    nothing had exercised end-to-end until the same browser test caught
    it via unexpected console errors on page load.

## What real browser testing changed

Every frontend claim earlier in this document up through the auth
rewrite was verified by replaying the *API calls* a browser would make
with `curl`, and separately by running `node -c` against each backend
`.js` file. Neither approach can catch a bug in whether the frontend's
own JavaScript parses and runs at all — and #10 above is exactly that
class of bug, sitting in production-shipped code while every other check
passed. `frontend/tests/README.md` documents the real Playwright-driven
test suite now in the repo (`frontend/tests/ui-test.js`) and exactly what
it does and doesn't cover. All three frontends now pass a real,
browser-driven, 20-assertion end-to-end run with zero console or page
errors — a materially stronger claim than "the JS syntax-checks cleanly"
or "the right API calls return the right JSON."

## What is still NOT done

- **WireGuard is not wired into the actual gateway/client transport** —
  proven standalone, integration is a scoped, separate task (see
  `wireguard/README.md`).
- **Neither mobile client has been compiled or run.** Android was at
  least syntax-checked with a real Kotlin compiler; iOS wasn't checked at
  all (no Swift/Apple-framework toolchain available here) — see
  `mobile/README.md` and `ios/BandwidthPlatform/README.md`. Neither
  client has been updated for the new auth flow yet, either — both still
  register nodes with a caller-stated user id rather than going through
  OTP login the way the Rust client and web frontends now do.
- **iOS specifically still needs a real device/simulator pass** to
  validate the `NetworkExtension` entitlement setup and
  `NEPacketTunnelProvider` lifecycle — this is the part of the iOS build
  most likely to need real debugging, since it depends on Apple-side
  provisioning (a paid Apple Developer account is required for the
  Network Extension entitlement, even in development) that no amount of
  careful offline code review substitutes for.
- **VTpass adapter is untested against the live/sandbox API** — no
  credentials available here.
- **No SMS delivery** — outside `APP_ENV=dev` login is impossible until
  Twilio is wired in (Phase 3).
- **Real prices are not set**, and a wrong top-up can't be corrected yet.
  See also the limits listed under "The relay (Phase 3a)".
- No OS-level sandboxing of the node and no threat-intel feed for the
  domain denylist — specified in `docs/bandwidth-monetization-blueprint.md` §2,
  not implemented in this pass.
- The fraud model is trained on **synthetic** data — realistic in
  structure, not real production traffic. Retraining on real labeled
  `bandwidth_sessions` once the platform has volume is a data change to
  `train.py`, not a code change.

## Suggested next steps, in order

1. Update the Android and iOS clients for the new auth flow (OTP login,
   enterprise-keyed sessions) — they're the one piece of client code not
   yet consistent with how the Rust client and web frontends now work.
2. The rest of Phase 3, per its design doc: opaque user ids and Twilio SMS (3c),
   the deployment pipeline (3d).
3. Get real VTpass sandbox credentials and verify `payout-engine/providers/vtpass.js`
   against the actual API before considering VTU wiring done, not just code-complete.
4. Decide whether to invest in wiring WireGuard into the real transport now
   (the hard part — proving it works at all in this environment — is
   done) or defer until real device-level bandwidth sharing is closer.
4. Get both mobile clients an actual build-and-run pass — Android in
   Android Studio, iOS in Xcode on a Mac (the latter also needs a paid
   Apple Developer account for the Network Extension entitlement, which
   is worth confirming access to early rather than after the code is
   otherwise ready).
