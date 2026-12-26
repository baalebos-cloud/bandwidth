'use strict';
/**
 * Payout engine HTTP server.
 *
 * Payout records and all money movement live in the control plane: one
 * ledger, and each payout state change is booked in the same database
 * transaction as its ledger entries (see control-plane/payouts.go). This
 * service validates requests, orchestrates providers (lib/orchestrator.js)
 * and runs a recovery sweep, holding no state of its own, so a restart
 * can never strand reserved funds.
 */
const http = require('http');
const { validateConfig } = require('./lib/config');
const auth = require('./lib/auth');
const { validatePayoutRequest } = require('./lib/validation');
const { processPayout, resolveByRequery } = require('./lib/orchestrator');
const { makeMockProvider } = require('./lib/mockProvider');
const { makeControlPlaneClient } = require('./lib/controlPlane');
const { vtpassProvider } = require('./providers/vtpass');

const CONTROL_PLANE_URL = process.env.CONTROL_PLANE_URL || 'http://127.0.0.1:8080';
const PORT = Number(process.env.PORT || 8081);
const INTERNAL_SERVICE_KEY = process.env.INTERNAL_SERVICE_KEY || 'DEMO-ONLY-INSECURE-INTERNAL-KEY-CHANGE-ME';
const AUTH_SECRET = process.env.AUTH_SECRET || 'DEMO-ONLY-INSECURE-SECRET-CHANGE-ME';
const ADMIN_API_KEY = process.env.ADMIN_API_KEY || '';
const MAX_BODY_BYTES = 16 * 1024;
const SWEEP_INTERVAL_MS = Number(process.env.PAYOUT_SWEEP_INTERVAL_MS || 30000);
const STALE_AFTER_MS = Number(process.env.PAYOUT_STALE_AFTER_MS || 60000);

function log(...args) { console.log(new Date().toISOString(), ...args); }

function buildRails() {
  const useRealVTpass = !!(process.env.VTPASS_API_KEY && process.env.VTPASS_SECRET_KEY);
  log(useRealVTpass
    ? `VTPASS_API_KEY set: 'vtu' rail uses the REAL VTpass API (${process.env.VTPASS_ENV === 'live' ? 'LIVE' : 'sandbox'})`
    : "No VTPASS_API_KEY set: 'vtu' rail uses the mock provider.");
  return {
    vtu: {
      primary: useRealVTpass ? vtpassProvider : makeMockProvider('vtu_reseller_existing', { ambiguousRate: 0.35 }),
      secondary: makeMockProvider('vtu_aggregator_backup', { failureRate: 0.1 }),
    },
  };
}

function sendJSON(res, status, body) {
  res.writeHead(status, { 'Content-Type': 'application/json' });
  res.end(JSON.stringify(body));
}

function readBody(req) {
  return new Promise((resolve, reject) => {
    let size = 0;
    const chunks = [];
    req.on('data', (c) => {
      size += c.length;
      if (size > MAX_BODY_BYTES * 64) { req.destroy(); return; } // abusive: drop the connection
      if (size <= MAX_BODY_BYTES) chunks.push(c); // past the limit: drain, then answer 413
    });
    req.on('end', () => {
      if (size > MAX_BODY_BYTES) {
        reject(Object.assign(new Error('request body too large'), { status: 413 }));
        return;
      }
      try { resolve(JSON.parse(Buffer.concat(chunks).toString('utf8') || '{}')); }
      catch (e) { reject(Object.assign(new Error('invalid JSON body'), { status: 400 })); }
    });
    req.on('error', reject);
  });
}

/** Public shape of a payout: what the wallet and admin console render. */
function present(p) {
  return {
    id: p.id, userId: p.userId, amount: p.amount, rail: p.rail, phone: p.phone, network: p.network,
    status: p.status, provider: p.provider, providerReference: p.providerReference,
    failureReason: p.failureReason, createdAt: p.createdAt, updatedAt: p.updatedAt,
  };
}

function createApp({ cp, rails, staleAfterMs = STALE_AFTER_MS }) {
  const railNames = Object.keys(rails);
  const inFlight = new Set(); // payout ids being processed by THIS process

  async function drive(payout) {
    if (inFlight.has(payout.id)) return payout;
    inFlight.add(payout.id);
    try {
      return await processPayout(cp, rails, payout, log);
    } catch (err) {
      if (err.code === 'CONFLICT') return err.payout || payout; // another worker moved it on
      log(`payout ${payout.id} processing error (left for the recovery sweep): ${err.message}`);
      return payout;
    } finally {
      inFlight.delete(payout.id);
    }
  }

  /**
   * Verifies a user token locally, then asks the control plane whether it
   * was revoked. Fails closed: if revocation can't be checked, no payout
   * data is served. Returns { userId } or { status, error }.
   */
  async function authenticateUser(req) {
    const token = auth.bearerToken(req);
    const userId = auth.verifyUserToken(token, AUTH_SECRET);
    if (!userId) return { status: 401, error: 'missing or invalid bearer token' };
    let r;
    try { r = await cp.introspect(token); } catch (err) {
      return { status: 503, error: 'could not verify token status' };
    }
    if (!r || r.active !== true) return { status: 401, error: 'token revoked or expired' };
    return { userId };
  }

  async function handleCreate(req, res) {
    const who = await authenticateUser(req);
    if (!who.userId) return sendJSON(res, who.status, { error: who.error });
    const userId = who.userId;

    const body = await readBody(req);
    const { value, error } = validatePayoutRequest(body, req.headers['idempotency-key'], railNames);
    if (error) return sendJSON(res, 400, { error });

    let created;
    try {
      // userId comes from the verified token, never from the request body.
      created = await cp.createPayout({
        UserID: userId, IdempotencyKey: value.idempotencyKey, Amount: value.amount,
        Rail: value.rail, Phone: value.phone, Network: value.network,
      });
    } catch (err) {
      return sendJSON(res, 503, { error: 'control plane unreachable' }); // nothing was reserved
    }
    if (created.status === 402) return sendJSON(res, 402, { error: created.body.error || 'insufficient balance' });
    if (created.status === 409) return sendJSON(res, 409, { error: created.body.error });
    if (created.status !== 201 && created.status !== 200) {
      return sendJSON(res, 502, { error: created.body.error || 'could not create payout' });
    }

    const payout = created.body;
    if (created.status === 200) {
      // Idempotent replay: report the existing payout, don't pay again.
      return sendJSON(res, 200, present(payout));
    }
    const final = await drive(payout);
    return sendJSON(res, 201, present(final));
  }

  async function handleList(req, res, url) {
    const filterUserId = url.searchParams.get('userId');
    const token = auth.bearerToken(req);
    if (filterUserId) {
      const who = await authenticateUser(req);
      if (who.status === 503) return sendJSON(res, 503, { error: who.error });
      if (!who.userId || who.userId !== filterUserId) {
        return sendJSON(res, 403, { error: "cannot view another user's payouts" });
      }
    } else if (!ADMIN_API_KEY || !auth.timingSafeEqualStr(token, ADMIN_API_KEY)) {
      return sendJSON(res, 401, { error: 'admin key required for the unfiltered payout list' });
    }
    try {
      const list = await cp.listPayouts({ userId: filterUserId || '' });
      return sendJSON(res, 200, list.map(present));
    } catch (err) {
      return sendJSON(res, 503, { error: 'control plane unreachable' });
    }
  }

  async function handleRequest(req, res) {
    const url = new URL(req.url, 'http://localhost');
    if (req.method === 'GET' && url.pathname === '/healthz') return sendJSON(res, 200, { status: 'ok' });
    if (req.method === 'POST' && url.pathname === '/v1/payouts') return handleCreate(req, res);
    if (req.method === 'GET' && url.pathname === '/v1/payouts') return handleList(req, res, url);
    return sendJSON(res, 404, { error: 'not found' });
  }

  /**
   * Recovery sweep: payouts left 'reserved' (crash before submit) are
   * driven again; 'submitted' (crash mid-call) and 'needs_review'
   * (ambiguous provider answer) are re-queried and resolved only on a
   * definitive answer.
   */
  async function sweepPayout(p) {
    const age = Date.now() - new Date(p.updatedAt || p.createdAt).getTime();
    if (inFlight.has(p.id) || age < staleAfterMs) return;
    try {
      if (p.status === 'reserved') await drive(p);
      else await resolveByRequery(cp, rails, p, log);
    } catch (err) {
      if (err.code !== 'CONFLICT') log(`recovery sweep: payout ${p.id}: ${err.message}`);
    }
  }

  let sweeping = false;
  let stopping = false;
  /** Goes through the whole backlog, oldest first, one page at a time. */
  async function sweep() {
    if (sweeping) return; // a long backlog can outlast the interval
    sweeping = true;
    try {
      let after = '';
      while (!stopping) {
        const page = await cp.listPayouts({
          statuses: ['reserved', 'submitted', 'needs_review'], oldestFirst: true, after,
        });
        if (!page.length) return;
        for (const p of page) {
          if (stopping) return;
          await sweepPayout(p);
        }
        after = page[page.length - 1].id;
      }
    } catch (err) {
      log(`recovery sweep stopped early: ${err.message}`);
    } finally {
      sweeping = false;
    }
  }

  /** Stops taking requests and lets the ones in progress finish. */
  function stop() {
    stopping = true;
    return new Promise((resolve) => server.close(resolve));
  }

  const server = http.createServer((req, res) => {
    res.setHeader('Access-Control-Allow-Origin', '*');
    res.setHeader('Access-Control-Allow-Methods', 'GET, POST, OPTIONS');
    res.setHeader('Access-Control-Allow-Headers', 'Content-Type, Authorization, Idempotency-Key');
    if (req.method === 'OPTIONS') { res.writeHead(204); res.end(); return; }
    handleRequest(req, res).catch((err) => {
      // One failed request must never take the process down.
      const status = err.status || 500;
      if (status >= 500) log('unhandled error in request handler:', err.message);
      if (!res.headersSent) sendJSON(res, status, { error: status >= 500 ? 'internal error' : err.message });
    });
  });

  return { server, sweep, stop };
}

if (require.main === module) {
  const configProblems = validateConfig(process.env);
  if (configProblems.length) {
    console.error(`FATAL: refusing to start with APP_ENV=${JSON.stringify(process.env.APP_ENV || 'production')}:`);
    for (const p of configProblems) console.error(`  - ${p}`);
    console.error('Set real random values (e.g. `openssl rand -hex 32`), or set APP_ENV=dev for local demo use only.');
    process.exit(1);
  }
  if (!process.env.INTERNAL_SERVICE_KEY || !process.env.AUTH_SECRET) {
    log('WARNING: INTERNAL_SERVICE_KEY and/or AUTH_SECRET not set: using hardcoded DEMO-ONLY-INSECURE defaults (APP_ENV=dev only).');
  }
  const cp = makeControlPlaneClient(CONTROL_PLANE_URL, INTERNAL_SERVICE_KEY);
  const { server, sweep, stop } = createApp({ cp, rails: buildRails() });
  server.listen(PORT, () => log(`payout-engine listening on :${PORT}, control-plane at ${CONTROL_PLANE_URL}`));
  setInterval(sweep, SWEEP_INTERVAL_MS).unref();
  // Anything cut off by the deadline is picked up by the next sweep.
  const shutdown = () => {
    log('shutting down: finishing requests in progress');
    setTimeout(() => process.exit(0), 25000).unref();
    stop().then(() => process.exit(0));
  };
  process.once('SIGTERM', shutdown);
  process.once('SIGINT', shutdown);
}

module.exports = { createApp };
