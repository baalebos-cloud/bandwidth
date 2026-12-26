-- Phase 3b-1: prepaid customer credit.

-- One row per bank transfer received from a customer. The unique bank
-- reference is what stops the same transfer being credited twice; it is
-- stored without spaces and in upper case so that retyping it differently
-- does not get past the index. IF NOT EXISTS because rolling back keeps a
-- table that has records in it.
CREATE TABLE IF NOT EXISTS enterprise_topups (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    enterprise_client_id UUID NOT NULL REFERENCES enterprise_clients(id),
    amount_minor_units BIGINT NOT NULL CHECK (amount_minor_units > 0),
    bank_reference VARCHAR(100) NOT NULL,
    note TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX IF NOT EXISTS uq_topup_bank_reference ON enterprise_topups (bank_reference);
CREATE INDEX IF NOT EXISTS idx_topups_enterprise ON enterprise_topups (enterprise_client_id, created_at);
CREATE INDEX IF NOT EXISTS idx_topups_created ON enterprise_topups (created_at);

-- Saved balance of one account up to and including one ledger entry, so
-- reading a balance only adds up what came later. This is a cache: the
-- ledger stays the source of truth and any row here can be deleted.
CREATE TABLE account_checkpoints (
    account_id TEXT PRIMARY KEY,
    through_entry_id BIGINT NOT NULL,
    balance_minor_units BIGINT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
-- Covering, so that the planner prefers it: without INCLUDE it scans every
-- newer entry of every account through the primary key instead.
CREATE INDEX idx_ledger_account_entry ON ledger_entries (account_id, id) INCLUDE (direction, amount_minor_units);
