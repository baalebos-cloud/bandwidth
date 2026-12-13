'use strict';
/** Input validation for POST /v1/payouts, applied BEFORE any funds are reserved. */

const NETWORKS = new Set(['MTN', 'AIRTEL', 'GLO', '9MOBILE']);
// Nigerian mobile numbers: 0XXXXXXXXXX or +234XXXXXXXXXX, operator prefixes 7/8/9 + 0/1.
const NG_PHONE = /^(?:\+234|0)[789][01]\d{8}$/;
const IDEMPOTENCY_KEY = /^[A-Za-z0-9_\-:.]{8,64}$/;

const MIN_PAYOUT_MINOR = Number(process.env.MIN_PAYOUT_MINOR || 50);
const MAX_PAYOUT_MINOR = Number(process.env.MAX_PAYOUT_MINOR || 5_000_000); // NGN 50,000

/**
 * Returns { value } with normalised fields, or { error } describing the
 * first problem. `rails` is the set of configured rail names.
 */
function validatePayoutRequest(body, idempotencyKey, rails) {
  if (!idempotencyKey || !IDEMPOTENCY_KEY.test(idempotencyKey)) {
    return { error: 'Idempotency-Key header required: 8-64 characters of [A-Za-z0-9_-:.], unique per payout attempt' };
  }
  const { amount, rail } = body || {};
  if (!Number.isSafeInteger(amount)) return { error: 'amount must be an integer number of minor units (kobo)' };
  if (amount < MIN_PAYOUT_MINOR || amount > MAX_PAYOUT_MINOR) {
    return { error: `amount must be between ${MIN_PAYOUT_MINOR} and ${MAX_PAYOUT_MINOR} minor units` };
  }
  if (typeof rail !== 'string' || !rails.includes(rail)) return { error: `rail must be one of: ${rails.join(', ')}` };

  const value = { amount, rail, idempotencyKey, phone: '', network: '' };
  if (rail === 'vtu') {
    const phone = String(body.phone || '').replace(/[\s-]/g, '');
    const network = String(body.network || '').toUpperCase();
    if (!NG_PHONE.test(phone)) return { error: 'phone must be a valid Nigerian mobile number' };
    if (!NETWORKS.has(network)) return { error: `network must be one of: ${[...NETWORKS].join(', ')}` };
    value.phone = phone;
    value.network = network;
  }
  return { value };
}

module.exports = { validatePayoutRequest, MIN_PAYOUT_MINOR, MAX_PAYOUT_MINOR };
