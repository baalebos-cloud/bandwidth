'use strict';
const test = require('node:test');
const assert = require('node:assert');
const crypto = require('crypto');

process.env.AUTH_SECRET = 's'.repeat(40);
process.env.ADMIN_API_KEY = 'a'.repeat(40);
const { createApp } = require('../server');
const { makeMemoryStore } = require('../lib/memoryStore');
const { makeMockProvider } = require('../lib/mockProvider');

function token(userId) {
  const h = Buffer.from('{"alg":"HS256","typ":"JWT"}').toString('base64url');
  const now = Math.floor(Date.now() / 1000);
  const p = Buffer.from(JSON.stringify({
    iss: 'bandwidth-control-plane', aud: 'bandwidth-user', sub: userId, user_id: userId,
    iat: now, exp: now + 3600, jti: crypto.randomBytes(8).toString('hex'), orig_iat: now,
  })).toString('base64url');
  return `${h}.${p}.${crypto.createHmac('sha256', process.env.AUTH_SECRET).update(`${h}.${p}`).digest('base64url')}`;
}

async function withServer(fn) {
  const store = makeMemoryStore();
  store.credit('u1', 100000);
  const { server } = createApp({ cp: store, rails: { vtu: { primary: makeMockProvider('mock') } } });
  await new Promise((r) => server.listen(0, r));
  const base = `http://127.0.0.1:${server.address().port}`;
  try { await fn(base, store); } finally { server.close(); }
}

const post = (base, body, headers = {}) => fetch(`${base}/v1/payouts`, {
  method: 'POST', body: JSON.stringify(body),
  headers: { 'Content-Type': 'application/json', Authorization: `Bearer ${token('u1')}`, ...headers },
});
const body = { amount: 5000, rail: 'vtu', phone: '08030000000', network: 'MTN' };

test('requires an Idempotency-Key and validates before reserving', async () => {
  await withServer(async (base, store) => {
    assert.strictEqual((await post(base, body)).status, 400);
    assert.strictEqual((await post(base, { ...body, rail: 'nope' }, { 'Idempotency-Key': 'key-00001' })).status, 400);
    assert.strictEqual(store.balance('u1'), 100000, 'nothing reserved for rejected requests');
  });
});

test('replaying the same Idempotency-Key returns the original payout and pays once', async () => {
  await withServer(async (base, store) => {
    const r1 = await post(base, body, { 'Idempotency-Key': 'same-key-1' });
    const r2 = await post(base, body, { 'Idempotency-Key': 'same-key-1' });
    assert.strictEqual(r1.status, 201);
    assert.strictEqual(r2.status, 200);
    assert.strictEqual((await r1.json()).id, (await r2.json()).id);
    assert.strictEqual(store.balance('u1'), 95000);
  });
});

test('unauthenticated create is 401; oversized body is 413 not a crash', async () => {
  await withServer(async (base) => {
    const r = await fetch(`${base}/v1/payouts`, { method: 'POST', body: '{}' });
    assert.strictEqual(r.status, 401);
    const big = await post(base, { ...body, pad: 'x'.repeat(20000) }, { 'Idempotency-Key': 'big-key-01' });
    assert.strictEqual(big.status, 413);
    assert.strictEqual((await fetch(`${base}/healthz`)).status, 200, 'process still alive');
  });
});

test('listing: own payouts only for users, unfiltered only with the admin key', async () => {
  await withServer(async (base) => {
    await post(base, body, { 'Idempotency-Key': 'list-key-1' });
    const own = await fetch(`${base}/v1/payouts?userId=u1`, { headers: { Authorization: `Bearer ${token('u1')}` } });
    assert.strictEqual(own.status, 200);
    assert.strictEqual((await own.json()).length, 1);
    assert.strictEqual((await fetch(`${base}/v1/payouts?userId=u1`, { headers: { Authorization: `Bearer ${token('u2')}` } })).status, 403);
    assert.strictEqual((await fetch(`${base}/v1/payouts`, { headers: { Authorization: 'Bearer wrong' } })).status, 401);
    assert.strictEqual((await fetch(`${base}/v1/payouts`, { headers: { Authorization: `Bearer ${process.env.ADMIN_API_KEY}` } })).status, 200);
  });
});

test('a logged-out (revoked) token cannot create or list payouts', async () => {
  await withServer(async (base, store) => {
    const tok = token('u1');
    store.revoked.add(tok);
    const r = await post(base, body, { Authorization: `Bearer ${tok}`, 'Idempotency-Key': 'key-revoked-1' });
    assert.strictEqual(r.status, 401);
    const l = await fetch(`${base}/v1/payouts?userId=u1`, { headers: { Authorization: `Bearer ${tok}` } });
    assert.strictEqual(l.status, 403);
    assert.strictEqual(store.balance('u1'), 100000, 'nothing reserved');
  });
});

test('fails closed when revocation cannot be checked', async () => {
  await withServer(async (base, store) => {
    store.introspect = async () => { throw new Error('down'); };
    const r = await post(base, body, { 'Idempotency-Key': 'key-cpdown-1' });
    assert.strictEqual(r.status, 503);
  });
});

test('the recovery sweep reaches the oldest payout behind a backlog longer than a page', async () => {
  const store = makeMemoryStore();
  store.pageSize = 2;
  store.credit('u1', 100000);
  const asked = [];
  const provider = {
    name: 'p',
    send: async () => { throw new Error('unused'); },
    queryStatus: async (id) => { asked.push(id); return id === 'req-0' ? 'success' : 'pending'; },
  };
  const ids = [];
  for (let i = 0; i < 5; i++) {
    const { body: p } = await store.createPayout({ UserID: 'u1', IdempotencyKey: `k${i}`, Amount: 100, Rail: 'vtu' });
    await store.transition({ ID: p.id, From: 'reserved', To: 'submitted', Provider: 'p', ProviderRequestID: `req-${i}` });
    await store.transition({ ID: p.id, From: 'submitted', To: 'needs_review' });
    ids.push(p.id);
  }
  const { sweep } = createApp({ cp: store, rails: { vtu: { primary: provider } }, staleAfterMs: 0 });
  await Promise.all([sweep(), sweep()]); // the second finds one running and leaves it to it
  assert.deepStrictEqual(asked, ['req-0', 'req-1', 'req-2', 'req-3', 'req-4']);
  const open = await store.listPayouts({ statuses: ['success'] });
  assert.deepStrictEqual(open.map((p) => p.id), [ids[0]]);
});
