'use strict';
/**
 * Payout orchestration. The payout record and every money movement live in
 * the control plane (one ledger, one transaction per state change); this
 * module only decides which provider to call and which state edge to take:
 *
 *   reserved ──► submitted ──► success       provider confirmed delivery
 *                    │    └──► failed        every provider definitively failed
 *                    └──────► needs_review   outcome unknown: funds stay reserved
 *
 * The rule that prevents double payouts: an AMBIGUOUS outcome (timeout,
 * network error, provider says "pending", requery itself failed) never
 * fails over to another provider and never refunds. It goes to
 * needs_review, and the recovery sweep re-queries it until the provider
 * gives a definitive answer. Failover only happens after the first
 * provider DEFINITIVELY did not pay.
 */

const OUTCOME = Object.freeze({ SUCCESS: 'success', FAILED: 'definitive_failure', AMBIGUOUS: 'ambiguous' });

// Error codes a provider adapter throws when it is certain no money moved.
const DEFINITIVE_ERROR_CODES = new Set(['REJECTED', 'NOT_CONFIGURED', 'UNSUPPORTED']);

/** Calls one provider and classifies the result. Never throws. */
async function attemptProvider(provider, payout, requestId) {
  try {
    const result = await provider.send({ ...payout, providerRequestId: requestId });
    return { outcome: OUTCOME.SUCCESS, providerReference: result.providerReference || requestId };
  } catch (err) {
    if (DEFINITIVE_ERROR_CODES.has(err.code)) {
      return { outcome: OUTCOME.FAILED, reason: err.message };
    }
    // Ambiguous: the request may or may not have been processed. Ask.
    return requery(provider, requestId, err.message);
  }
}

/** Asks the provider what happened to requestId. Never throws. */
async function requery(provider, requestId, context = '') {
  let status;
  try {
    status = await provider.queryStatus(requestId);
  } catch (e) {
    status = 'unknown';
  }
  if (status === 'success') return { outcome: OUTCOME.SUCCESS, providerReference: requestId };
  if (status === 'failed') return { outcome: OUTCOME.FAILED, reason: `${context} (requery: failed)`.trim() };
  if (status === 'not_found' && provider.notFoundIsDefinitive) {
    return { outcome: OUTCOME.FAILED, reason: `${context} (requery: not found)`.trim() };
  }
  return { outcome: OUTCOME.AMBIGUOUS, reason: `${context} (requery: ${status})`.trim() };
}

/**
 * Drives one 'reserved' payout to a terminal or needs_review state.
 * `store.transition(...)` is the control plane's guarded state change; if
 * another worker already moved the payout, it throws a conflict and this
 * call stops without touching providers.
 */
async function processPayout(store, rails, payout, log = () => {}) {
  const rail = rails[payout.rail];
  if (!rail) {
    // Defensive: input validation rejects unknown rails before reserving.
    return store.transition({ ID: payout.id, From: 'reserved', To: 'failed', Note: `unknown rail ${payout.rail}` });
  }
  const providers = [rail.primary, rail.secondary].filter(Boolean);

  let current = payout;
  let from = 'reserved';
  const reasons = [];
  for (const provider of providers) {
    const requestId = provider.newRequestId ? provider.newRequestId(payout) : `${payout.id}:${provider.name}`;
    // Persist which provider and request id we are about to use BEFORE
    // calling it, so a crash mid-call can still be requeried later.
    current = await store.transition({ ID: payout.id, From: from, To: 'submitted', Provider: provider.name, ProviderRequestID: requestId });
    from = 'submitted';

    const r = await attemptProvider(provider, payout, requestId);
    log(`${payout.id} via ${provider.name}: ${r.outcome}${r.reason ? ' — ' + r.reason : ''}`);
    if (r.outcome === OUTCOME.SUCCESS) {
      return store.transition({ ID: payout.id, From: 'submitted', To: 'success', ProviderReference: r.providerReference });
    }
    if (r.outcome === OUTCOME.AMBIGUOUS) {
      return store.transition({ ID: payout.id, From: 'submitted', To: 'needs_review', Note: `${provider.name}: ${r.reason}` });
    }
    reasons.push(`${provider.name}: ${r.reason}`);
  }
  return store.transition({ ID: payout.id, From: from, To: 'failed', Note: reasons.join('; ') || 'no provider available' });
}

/**
 * Re-queries a submitted or needs_review payout (e.g. after a crash, or a
 * provider that answered "pending") and resolves it only on a definitive
 * answer. Ambiguous answers leave it where it is.
 */
async function resolveByRequery(store, rails, payout, log = () => {}) {
  const rail = rails[payout.rail];
  const provider = rail && [rail.primary, rail.secondary].find((p) => p && p.name === payout.provider);
  if (!provider || !payout.providerRequestId) return payout;
  const r = await requery(provider, payout.providerRequestId, 'recovery sweep');
  log(`${payout.id} recovery requery via ${provider.name}: ${r.outcome}`);
  if (r.outcome === OUTCOME.SUCCESS) {
    return store.transition({ ID: payout.id, From: payout.status, To: 'success', ProviderReference: r.providerReference });
  }
  if (r.outcome === OUTCOME.FAILED) {
    return store.transition({ ID: payout.id, From: payout.status, To: 'failed', Note: r.reason });
  }
  if (payout.status === 'submitted') {
    return store.transition({ ID: payout.id, From: 'submitted', To: 'needs_review', Note: r.reason });
  }
  return payout;
}

module.exports = { processPayout, resolveByRequery, attemptProvider, OUTCOME };
