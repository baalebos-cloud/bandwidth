'use strict';
/**
 * Runs payouts through the real orchestrator (lib/orchestrator.js) against
 * an in-memory control plane, showing every outcome path:
 *   - clean success
 *   - timeout where the provider actually paid: recovered by requery,
 *     NOT retried and NOT refunded
 *   - ambiguous outcome: parked in needs_review, NO failover, NO refund
 *   - definitive rejection by both providers: funds returned once
 *
 * Run: node demo.js
 */
const { processPayout } = require('./lib/orchestrator');
const { makeMockProvider } = require('./lib/mockProvider');
const { makeMemoryStore } = require('./lib/memoryStore');

const sequence = (values) => { let i = 0; return () => values[i++ % values.length]; };
// A provider that times out and, on requery, still says "pending".
function pendingProvider(name) {
  return {
    name, notFoundIsDefinitive: false, newRequestId: (p) => `${name}-${p.id}`,
    async send() { throw Object.assign(new Error('ETIMEDOUT'), { code: 'TIMEOUT' }); },
    async queryStatus() { return 'pending'; },
  };
}

async function run(label, rails, amount) {
  const store = makeMemoryStore();
  store.credit('user_demo_1', 500000);
  const { body } = await store.createPayout({ UserID: 'user_demo_1', IdempotencyKey: `demo-${label}`, Amount: amount, Rail: 'vtu', Phone: '08030000000', Network: 'MTN' });
  const final = await processPayout(store, rails, body, (m) => console.log('   ', m));
  console.log(`  => status=${final.status} provider=${final.provider || '-'} balance=${store.balance('user_demo_1')} clearing=${store.balance('payout_clearing')}\n`);
}

(async () => {
  console.log('Starting balance 500000 (minor units)\n');
  console.log('1. Clean success');
  await run('ok', { vtu: { primary: makeMockProvider('primary') } }, 5000);
  console.log('2. Timeout, but the provider actually paid: requery recovers it');
  await run('timeout', { vtu: { primary: makeMockProvider('primary', { random: sequence([0]), ambiguousRate: 1 }), secondary: makeMockProvider('secondary') } }, 3000);
  console.log('3. Ambiguous (provider says pending): needs_review, secondary NOT called, nothing refunded');
  await run('pending', { vtu: { primary: pendingProvider('primary'), secondary: makeMockProvider('secondary') } }, 2000);
  console.log('4. Both providers definitively reject: failed, funds returned exactly once');
  await run('reject', { vtu: { primary: makeMockProvider('primary', { failureRate: 1 }), secondary: makeMockProvider('secondary', { failureRate: 1 }) } }, 1000);
})();
