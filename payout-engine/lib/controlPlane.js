'use strict';
const http = require('http');
const https = require('https');

/**
 * Minimal JSON client for the control plane's internal API, authenticated
 * with INTERNAL_SERVICE_KEY. Every call has a timeout; network errors
 * reject, HTTP errors resolve with { status, body }.
 */
function makeControlPlaneClient(baseUrl, internalKey, { timeoutMs = 10000 } = {}) {
  function request(method, path, body) {
    return new Promise((resolve, reject) => {
      const url = new URL(baseUrl + path);
      const data = body === undefined ? null : JSON.stringify(body);
      const mod = url.protocol === 'https:' ? https : http;
      const req = mod.request({
        hostname: url.hostname, port: url.port, path: url.pathname + url.search, method,
        timeout: timeoutMs,
        headers: {
          Authorization: `Bearer ${internalKey}`,
          ...(data ? { 'Content-Type': 'application/json', 'Content-Length': Buffer.byteLength(data) } : {}),
        },
      }, (res) => {
        let chunks = '';
        res.on('data', (c) => (chunks += c));
        res.on('end', () => {
          let parsed = {};
          try { parsed = JSON.parse(chunks || '{}'); } catch (e) { /* non-JSON body */ }
          resolve({ status: res.statusCode, body: parsed });
        });
      });
      req.on('timeout', () => req.destroy(Object.assign(new Error('control plane timeout'), { code: 'TIMEOUT' })));
      req.on('error', reject);
      if (data) req.write(data);
      req.end();
    });
  }

  class TransitionConflict extends Error {
    constructor(payout) { super('payout is not in the expected state'); this.code = 'CONFLICT'; this.payout = payout; }
  }

  return {
    TransitionConflict,
    async createPayout(input) {
      return request('POST', '/v1/internal/payouts/create', input);
    },
    /** Guarded state change; throws TransitionConflict if the payout moved on. */
    async transition(input) {
      const r = await request('POST', '/v1/internal/payouts/transition', input);
      if (r.status === 200) return r.body;
      if (r.status === 409) throw new TransitionConflict(r.body.payout);
      throw new Error(`transition ${input.From}->${input.To} failed: ${r.status} ${r.body.error || ''}`);
    },
    /** Asks the control plane whether a user token is still active (not logged out). */
    async introspect(token) {
      const r = await request('POST', '/v1/internal/auth/introspect', { Token: token });
      if (r.status !== 200) throw new Error(`introspect failed: ${r.status}`);
      return r.body;
    },
    /** Newest 200, or with oldestFirst a page of 200 starting after the payout id `after`. */
    async listPayouts({ userId = '', statuses = [], oldestFirst = false, after = '' } = {}) {
      const q = new URLSearchParams();
      if (userId) q.set('user_id', userId);
      if (statuses.length) q.set('status', statuses.join(','));
      if (oldestFirst) q.set('order', 'oldest');
      if (after) q.set('after', after);
      const r = await request('GET', `/v1/internal/payouts?${q}`);
      if (r.status !== 200) throw new Error(`list payouts failed: ${r.status}`);
      return r.body;
    },
  };
}

module.exports = { makeControlPlaneClient };
