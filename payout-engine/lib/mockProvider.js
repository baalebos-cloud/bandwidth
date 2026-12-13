'use strict';
const crypto = require('crypto');

/**
 * Mock payout provider simulating the three real failure modes: clean
 * success, definitive rejection, and an ambiguous timeout after the
 * provider actually processed the request. It dedupes on the request id
 * we send, like a real provider, and since it keeps every request it has
 * seen, "not found" on requery is a definitive "never processed".
 */
function makeMockProvider(name, { failureRate = 0, ambiguousRate = 0, random = Math.random } = {}) {
  const completed = new Map();
  return {
    name,
    notFoundIsDefinitive: true,
    newRequestId: (payout) => `${name}-${payout.id}`,
    async send(payout) {
      const key = payout.providerRequestId;
      if (completed.has(key)) return completed.get(key);
      const roll = random();
      if (roll < ambiguousRate) {
        completed.set(key, { status: 'success', providerReference: `${name}-${crypto.randomUUID()}` });
        throw Object.assign(new Error('ETIMEDOUT'), { code: 'TIMEOUT' });
      }
      if (roll < ambiguousRate + failureRate) {
        throw Object.assign(new Error(`${name} rejected the request (invalid destination)`), { code: 'REJECTED' });
      }
      const outcome = { status: 'success', providerReference: `${name}-${crypto.randomUUID()}` };
      completed.set(key, outcome);
      return outcome;
    },
    async queryStatus(requestId) {
      const outcome = completed.get(requestId);
      return outcome ? outcome.status : 'not_found';
    },
    _completed: completed,
  };
}

module.exports = { makeMockProvider };
