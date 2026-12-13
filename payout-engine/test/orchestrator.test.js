'use strict';
const test = require('node:test');
const assert = require('node:assert');
const { processPayout, resolveByRequery } = require('../lib/orchestrator');
const { makeMockProvider } = require('../lib/mockProvider');
const { makeMemoryStore } = require('../lib/memoryStore');

function spy(provider) {
  const calls = { send: 0, query: 0 };
  return {
    calls,
    p: { ...provider, async send(x) { calls.send++; return provider.send(x); }, async queryStatus(id) { calls.query++; return provider.queryStatus(id); } },
  };
}
const fixed = (v) => () => v;
function scripted({ name = 'scripted', sendErr = null, query = 'not_found', notFoundIsDefinitive = false }) {
  return {
    name, notFoundIsDefinitive, newRequestId: (p) => `${name}-${p.id}`,
    async send() { if (sendErr) throw Object.assign(new Error(sendErr), { code: sendErr }); return { providerReference: 'ref' }; },
    async queryStatus() { if (query === 'throw') throw new Error('requery down'); return query; },
  };
}

async function setup(rails, amount = 1000) {
  const store = makeMemoryStore();
  store.credit('u1', 10000);
  const { body } = await store.createPayout({ UserID: 'u1', IdempotencyKey: 'key-0001', Amount: amount, Rail: 'vtu', Phone: '08030000000', Network: 'MTN' });
  const final = await processPayout(store, rails, body);
  return { store, final };
}

test('clean success settles the reservation', async () => {
  const { store, final } = await setup({ vtu: { primary: makeMockProvider('a') } });
  assert.strictEqual(final.status, 'success');
  assert.strictEqual(store.balance('u1'), 9000);
  assert.strictEqual(store.balance('payout_clearing'), 0);
});

test('timeout where the provider actually paid is recovered by requery, secondary never called', async () => {
  const sec = spy(makeMockProvider('b'));
  const { final } = await setup({ vtu: { primary: makeMockProvider('a', { ambiguousRate: 1, random: fixed(0) }), secondary: sec.p } });
  assert.strictEqual(final.status, 'success');
  assert.strictEqual(sec.calls.send, 0);
});

for (const query of ['pending', 'unknown', 'throw', 'not_found']) {
  test(`ambiguous outcome (timeout, requery=${query}) parks in needs_review: no failover, no refund`, async () => {
    const sec = spy(makeMockProvider('b'));
    const { store, final } = await setup({ vtu: { primary: scripted({ sendErr: 'TIMEOUT', query }), secondary: sec.p } });
    assert.strictEqual(final.status, 'needs_review');
    assert.strictEqual(sec.calls.send, 0, 'must not fail over on an ambiguous outcome');
    assert.strictEqual(store.balance('u1'), 9000, 'must not refund on an ambiguous outcome');
    assert.strictEqual(store.balance('payout_clearing'), 1000);
  });
}

test('a provider error code other than a definitive one is treated as ambiguous', async () => {
  const sec = spy(makeMockProvider('b'));
  const { final } = await setup({ vtu: { primary: scripted({ sendErr: 'AMBIGUOUS', query: 'pending' }), secondary: sec.p } });
  assert.strictEqual(final.status, 'needs_review');
  assert.strictEqual(sec.calls.send, 0);
});

test('definitive rejection by primary fails over to secondary', async () => {
  const { final } = await setup({ vtu: { primary: makeMockProvider('a', { failureRate: 1 }), secondary: makeMockProvider('b') } });
  assert.strictEqual(final.status, 'success');
  assert.strictEqual(final.provider, 'b');
});

test('requery "failed" after a timeout counts as definitive and allows failover', async () => {
  const { final } = await setup({ vtu: { primary: scripted({ sendErr: 'TIMEOUT', query: 'failed' }), secondary: makeMockProvider('b') } });
  assert.strictEqual(final.status, 'success');
  assert.strictEqual(final.provider, 'b');
});

test('both providers rejecting refunds exactly once', async () => {
  const { store, final } = await setup({ vtu: { primary: makeMockProvider('a', { failureRate: 1 }), secondary: makeMockProvider('b', { failureRate: 1 }) } });
  assert.strictEqual(final.status, 'failed');
  assert.strictEqual(store.balance('u1'), 10000);
  assert.strictEqual(store.balance('payout_clearing'), 0);
  await assert.rejects(store.transition({ ID: final.id, From: 'submitted', To: 'failed' }), { code: 'CONFLICT' });
  assert.strictEqual(store.balance('u1'), 10000);
});

test('recovery sweep resolves needs_review once the provider answers definitively', async () => {
  let answer = 'pending';
  const primary = { ...scripted({ sendErr: 'TIMEOUT' }), async queryStatus() { return answer; } };
  const rails = { vtu: { primary } };
  const { store, final } = await setup(rails);
  assert.strictEqual(final.status, 'needs_review');
  assert.strictEqual((await resolveByRequery(store, rails, final)).status, 'needs_review');
  answer = 'success';
  const resolved = await resolveByRequery(store, rails, (await store.listPayouts())[0]);
  assert.strictEqual(resolved.status, 'success');
  assert.strictEqual(store.balance('u1'), 9000);
  assert.strictEqual(store.balance('payout_clearing'), 0);
});
