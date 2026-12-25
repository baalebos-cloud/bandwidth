'use strict';
/**
 * In-memory stand-in for the control plane's payout API, with the same
 * semantics (per-user idempotency keys, guarded transitions, ledger
 * bookings per transition). Used by the unit tests and by demo.js so both
 * can run with nothing but `node`. Production always uses the control
 * plane (lib/controlPlane.js).
 */
const crypto = require('crypto');

const EDGES = {
  reserved: ['submitted', 'failed'],
  submitted: ['submitted', 'success', 'failed', 'needs_review'],
  needs_review: ['success', 'failed'],
};

function makeMemoryStore() {
  const ledger = []; // { account, direction, amount, ref }
  const payouts = new Map();

  class TransitionConflict extends Error {
    constructor(payout) { super('payout is not in the expected state'); this.code = 'CONFLICT'; this.payout = payout; }
  }
  const balance = (account) => ledger.filter((e) => e.account === account)
    .reduce((s, e) => s + (e.direction === 'credit' ? e.amount : -e.amount), 0);
  const book = (from, to, amount, ref) => {
    ledger.push({ account: from, direction: 'debit', amount, ref }, { account: to, direction: 'credit', amount, ref });
  };

  return {
    TransitionConflict,
    ledger,
    balance,
    credit(userId, amount) { book('platform_revenue', userId, amount, 'seed'); },
    revoked: new Set(), // tokens "logged out" in tests
    async introspect(token) { return { active: !this.revoked.has(token) }; },
    async createPayout({ UserID, IdempotencyKey, Amount, Rail, Phone, Network }) {
      for (const p of payouts.values()) {
        if (p.userId === UserID && p.idempotencyKey === IdempotencyKey) {
          const same = p.amount === Amount && p.rail === Rail && p.phone === Phone && p.network === Network;
          return same ? { status: 200, body: { ...p } } : { status: 409, body: { error: 'idempotency key reused' } };
        }
      }
      if (balance(UserID) < Amount) return { status: 402, body: { error: 'insufficient balance' } };
      const now = new Date().toISOString();
      const p = { id: crypto.randomUUID(), userId: UserID, idempotencyKey: IdempotencyKey, amount: Amount, rail: Rail,
        phone: Phone, network: Network, status: 'reserved', createdAt: now, updatedAt: now };
      payouts.set(p.id, p);
      book(UserID, 'payout_clearing', Amount, `payout:${p.id}`);
      return { status: 201, body: { ...p } };
    },
    async transition({ ID, From, To, Provider, ProviderReference, ProviderRequestID, Note }) {
      const p = payouts.get(ID);
      if (!p) throw new Error('payout not found');
      if (!(EDGES[From] || []).includes(To)) throw new Error(`transition ${From} -> ${To} is not allowed`);
      if (p.status !== From) throw new TransitionConflict({ ...p });
      p.status = To;
      if (Provider) p.provider = Provider;
      if (ProviderReference) p.providerReference = ProviderReference;
      if (ProviderRequestID) p.providerRequestId = ProviderRequestID;
      if (Note && (To === 'failed' || To === 'needs_review')) p.failureReason = Note;
      p.updatedAt = new Date().toISOString();
      if (From !== To && To === 'success') book('payout_clearing', 'payout_settled', p.amount, `settle:${p.id}`);
      if (From !== To && To === 'failed') book('payout_clearing', p.userId, p.amount, `reversal:${p.id}`);
      return { ...p };
    },
    pageSize: 200,
    async listPayouts({ userId = '', statuses = [], oldestFirst = false, after = '' } = {}) {
      let all = [...payouts.values()]; // insertion order: oldest first
      if (after) all = all.slice(all.findIndex((p) => p.id === after) + 1);
      if (!oldestFirst) all.reverse();
      return all
        .filter((p) => (!userId || p.userId === userId) && (!statuses.length || statuses.includes(p.status)))
        .slice(0, this.pageSize)
        .map((p) => ({ ...p }));
    },
  };
}

module.exports = { makeMemoryStore };
