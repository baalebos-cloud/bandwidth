'use strict';
/**
 * Real adapter for the VTpass API (https://vtpass.com/documentation) — a
 * live, widely-used Nigerian VTU aggregator. This implements the actual
 * documented contract, not an approximation:
 *
 *  - request_id must be 12+ chars, numeric, first 12 chars = today's date
 *    in YYYYMMDDHHII (Africa/Lagos time) — VTpass rejects malformed ones.
 *  - Purchase:  POST {base}/api/pay      { request_id, serviceID, amount, phone }
 *  - Requery:   POST {base}/api/requery  { request_id }
 *  - Auth headers: api-key, secret-key (server-to-server), or public-key
 *    for GET-only lookups.
 *  - Success is code "000" AND response_description "TRANSACTION SUCCESSFUL"
 *    — VTpass can return HTTP 200 with a non-success code, so the HTTP
 *    status alone is not enough to tell success from failure.
 *
 * This talks to the REAL VTpass API when VTPASS_API_KEY/VTPASS_SECRET_KEY
 * are set — sandbox by default (VTPASS_ENV=live to go live). No live
 * credentials were available to test this from the sandbox, so treat the
 * request/response shape as correct-per-documentation and verify against
 * the real sandbox before routing production payouts through it.
 */
const https = require('https');

const BASE_URL = (process.env.VTPASS_ENV === 'live')
  ? 'https://vtpass.com'
  : 'https://sandbox.vtpass.com';

const SERVICE_ID_BY_NETWORK = { MTN: 'mtn', AIRTEL: 'airtel', GLO: 'glo', '9MOBILE': 'etisalat' };

// VTpass's mandated request_id shape: first 12 chars numeric, date-prefixed,
// in Africa/Lagos time (UTC+1, no DST). The suffix is derived from our own
// payout id, so a request id is unique per payout and the orchestrator
// can persist it BEFORE sending (and requery it after a crash).
function lagosPrefix(now = Date.now()) {
  const lagos = new Date(now + 60 * 60 * 1000); // UTC+1, fixed offset
  const pad = (n) => String(n).padStart(2, '0');
  return `${lagos.getUTCFullYear()}${pad(lagos.getUTCMonth() + 1)}${pad(lagos.getUTCDate())}${pad(lagos.getUTCHours())}${pad(lagos.getUTCMinutes())}`;
}

function buildRequestID(payoutId = '', now = Date.now()) {
  const suffix = String(payoutId).replace(/[^A-Za-z0-9]/g, '').slice(0, 20) || Math.random().toString(36).slice(2, 10);
  return lagosPrefix(now) + suffix;
}

function vtpassRequest(path, body) {
  return new Promise((resolve, reject) => {
    const apiKey = process.env.VTPASS_API_KEY;
    const secretKey = process.env.VTPASS_SECRET_KEY;
    if (!apiKey || !secretKey) {
      const err = new Error('VTPASS_API_KEY / VTPASS_SECRET_KEY not configured — cannot call the real VTpass API');
      err.code = 'NOT_CONFIGURED';
      return reject(err);
    }

    const data = JSON.stringify(body);
    const url = new URL(BASE_URL + path);
    const req = https.request(
      {
        hostname: url.hostname, path: url.pathname, method: 'POST',
        headers: {
          'Content-Type': 'application/json',
          'Content-Length': Buffer.byteLength(data),
          'api-key': apiKey,
          'secret-key': secretKey,
        },
        timeout: 15000,
      },
      (res) => {
        let chunks = '';
        res.on('data', (c) => (chunks += c));
        res.on('end', () => {
          try { resolve({ httpStatus: res.statusCode, body: JSON.parse(chunks) }); }
          catch (e) { reject(new Error('VTpass returned non-JSON response: ' + chunks.slice(0, 200))); }
        });
      }
    );
    req.on('timeout', () => { req.destroy(); const e = new Error('ETIMEDOUT'); e.code = 'TIMEOUT'; reject(e); });
    req.on('error', (e) => { e.code = e.code || 'NETWORK_ERROR'; reject(e); });
    req.write(data);
    req.end();
  });
}

// Response codes that mean VTpass did NOT process the purchase, so it is
// safe to fail over or refund. Everything else (including 000 with a
// non-"delivered" status, 099 "processing", 014 "request id exists" and
// 019 "possible duplicate") is treated as AMBIGUOUS and goes to
// needs_review. This list is from VTpass's public documentation and MUST be
// re-verified against the sandbox before VTPASS_ENV=live.
const DEFINITIVE_FAILURE_CODES = new Set(['011', '012', '013', '016', '017', '018', '021', '022', '023', '024', '027', '028', '031', '034', '035']);

const vtpassProvider = {
  name: 'vtpass',
  // VTpass may not index a transaction immediately; "not found" on requery
  // is not proof that nothing was sent.
  notFoundIsDefinitive: false,

  newRequestId(payout) {
    return buildRequestID(payout.id);
  },

  async send(payout) {
    const serviceID = SERVICE_ID_BY_NETWORK[(payout.network || '').toUpperCase()];
    if (!serviceID) throw Object.assign(new Error(`unsupported network: ${payout.network}`), { code: 'UNSUPPORTED' });

    const requestId = payout.providerRequestId || buildRequestID(payout.id);
    const result = await vtpassRequest('/api/pay', {
      request_id: requestId,
      serviceID,
      amount: (payout.amount / 100).toFixed(2), // payout.amount is minor units (kobo); VTpass wants naira
      phone: payout.phone,
    }); // TIMEOUT / NETWORK_ERROR propagate: the orchestrator requeries them

    const { code, response_description } = result.body || {};
    const txStatus = result.body?.content?.transactions?.status;
    if (code === '000' && (txStatus === 'delivered' || response_description === 'TRANSACTION SUCCESSFUL')) {
      return { status: 'success', providerReference: requestId };
    }
    const err = new Error(`VTpass: code=${code} status=${txStatus || '-'} desc=${response_description}`);
    err.code = DEFINITIVE_FAILURE_CODES.has(code) ? 'REJECTED' : 'AMBIGUOUS';
    throw err;
  },

  // Requery by OUR request_id (the one sent to /api/pay), never by the
  // orchestrator's idempotency key.
  async queryStatus(requestId) {
    let result;
    try {
      result = await vtpassRequest('/api/requery', { request_id: requestId });
    } catch (err) {
      return 'unknown'; // could not ask: NOT evidence of failure
    }
    const status = result.body?.content?.transactions?.status;
    if (status === 'delivered') return 'success';
    if (status === 'failed' || status === 'reversed') return 'failed';
    if (status === 'pending' || status === 'initiated') return 'pending';
    return 'not_found';
  },
};

module.exports = { vtpassProvider, buildRequestID, SERVICE_ID_BY_NETWORK, DEFINITIVE_FAILURE_CODES };
