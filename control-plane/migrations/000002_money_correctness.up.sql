-- Phase 1: money-movement correctness.

-- 1. Ledger idempotency. One (reference, account, direction) can be booked
--    once, so a replayed finalize, reserve, reversal or settlement fails
--    instead of moving money twice. If this index fails to build on an
--    existing database, it has already been double-booked: investigate the
--    duplicate rows before forcing anything.
CREATE UNIQUE INDEX IF NOT EXISTS uq_ledger_reference
    ON ledger_entries (reference_type, reference_id, account_id, direction);
CREATE INDEX IF NOT EXISTS idx_ledger_group ON ledger_entries (entry_group_id);

-- 2. Sessions: 'active' marks the single gateway connection that claimed
--    the session (open -> active -> finalized), so a token can't be used
--    for two concurrent relays.
ALTER TABLE bandwidth_sessions ADD COLUMN IF NOT EXISTS claimed_at TIMESTAMPTZ;
ALTER TABLE bandwidth_sessions ADD COLUMN IF NOT EXISTS credited_minor_units BIGINT;

-- 3. Payout requests are now persisted (they lived in payout-engine memory).
--    Idempotency keys are client-supplied and scoped per user.
ALTER TABLE payout_requests DROP CONSTRAINT IF EXISTS payout_requests_idempotency_key_key;
ALTER TABLE payout_requests ADD COLUMN IF NOT EXISTS phone VARCHAR(20);
ALTER TABLE payout_requests ADD COLUMN IF NOT EXISTS network VARCHAR(20);
ALTER TABLE payout_requests ADD COLUMN IF NOT EXISTS provider_request_id VARCHAR(100);
CREATE UNIQUE INDEX IF NOT EXISTS uq_payout_idempotency ON payout_requests (user_id, idempotency_key);
CREATE INDEX IF NOT EXISTS idx_payout_status ON payout_requests (status, updated_at);
ALTER TABLE payout_requests DROP CONSTRAINT IF EXISTS payout_requests_status_check;
ALTER TABLE payout_requests ADD CONSTRAINT payout_requests_status_check
    CHECK (status IN ('reserved', 'submitted', 'success', 'failed', 'needs_review'));
ALTER TABLE payout_requests DROP CONSTRAINT IF EXISTS payout_requests_amount_check;
ALTER TABLE payout_requests ADD CONSTRAINT payout_requests_amount_check CHECK (amount_minor_units > 0);
