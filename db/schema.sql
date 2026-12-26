-- Bandwidth Monetization Platform — Core Schema (v5)
-- Append-only ledger. No mutable balance columns anywhere.
--
-- This file is a readable SNAPSHOT of the full current schema. Changes are
-- made as versioned migrations in control-plane/migrations/ (applied with
-- `control-plane migrate up`), and this file is updated to match.
-- `make schema-check` fails if the two drift apart.

CREATE TABLE IF NOT EXISTS users (
    id TEXT PRIMARY KEY, -- caller-supplied identifier (e.g. "user_demo_1"), not a generated UUID —
                          -- the wallet/session APIs treat this as an opaque external user key
    phone_number VARCHAR(20) UNIQUE,
    email VARCHAR(255),
    country_code CHAR(3) NOT NULL,
    kyc_status VARCHAR(20) NOT NULL DEFAULT 'unverified',
    preferred_payout_rail VARCHAR(20) NOT NULL DEFAULT 'vtu', -- vtu, mpesa, pix, stripe, bank
    status VARCHAR(20) NOT NULL DEFAULT 'active',
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    tokens_valid_after TIMESTAMPTZ -- "sign out everywhere": tokens issued before this are revoked
);

CREATE TABLE IF NOT EXISTS nodes (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id TEXT NOT NULL REFERENCES users(id),
    device_fingerprint VARCHAR(128) NOT NULL,
    os_type VARCHAR(20) NOT NULL,
    public_key TEXT NOT NULL, -- base64 Ed25519 device key, or 'unspecified' (such a node cannot open a tunnel)
    isp_asn INTEGER,
    is_datacenter_asn BOOLEAN NOT NULL DEFAULT false,
    country_code CHAR(3),
    trust_score NUMERIC(5,2) NOT NULL DEFAULT 50.0,
    status VARCHAR(20) NOT NULL DEFAULT 'pending_verification',
    last_heartbeat_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE(user_id, device_fingerprint)
);

CREATE TABLE IF NOT EXISTS enterprise_clients (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    company_name VARCHAR(255) NOT NULL,
    kyb_status VARCHAR(20) NOT NULL DEFAULT 'pending', -- pending, approved, rejected, suspended
    declared_use_case TEXT NOT NULL,
    tier VARCHAR(20) NOT NULL DEFAULT 'trial',
    rate_limit_gb_daily INTEGER NOT NULL DEFAULT 5,
    rejection_reason TEXT,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    api_key_hash VARCHAR(64),   -- SHA-256 hex of the API key; the key itself is never stored
    api_key_prefix VARCHAR(16), -- first characters of the key, for display only
    registered_ip VARCHAR(64)   -- sign-up rate limiting
);
CREATE UNIQUE INDEX IF NOT EXISTS uq_enterprise_api_key_hash ON enterprise_clients (api_key_hash);
CREATE INDEX IF NOT EXISTS idx_enterprise_registered_ip ON enterprise_clients (registered_ip, created_at);

-- Append-only double-entry ledger. Spendable balance is always derived
-- (SUM(credit) - SUM(debit) per account_id) — never write a balance directly.
-- account_id is TEXT, not UUID: it holds either a user id (a caller-supplied
-- key, e.g. "user_demo_1"), a customer's credit account ("ent:<client id>")
-- or one of the fixed platform account names ("platform_revenue",
-- "payout_clearing", "payout_settled", "platform_cash") — never a generated UUID itself.
CREATE TABLE IF NOT EXISTS ledger_entries (
    id BIGSERIAL PRIMARY KEY,
    entry_group_id TEXT NOT NULL,
    account_id TEXT NOT NULL,
    account_type VARCHAR(30) NOT NULL, -- user_wallet, customer_credit, platform_revenue, payout_clearing, payout_settled, platform_cash
    direction VARCHAR(6) NOT NULL CHECK (direction IN ('debit','credit')),
    amount_minor_units BIGINT NOT NULL CHECK (amount_minor_units > 0),
    currency CHAR(3) NOT NULL DEFAULT 'NGN',
    reference_type VARCHAR(30) NOT NULL, -- bandwidth_earning, payout, payout_reversal, payout_settlement, customer_topup, usage (bandwidth_earning: before 3b-2)
    reference_id TEXT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_ledger_account ON ledger_entries(account_id, created_at);
-- One (reference, account, direction) can be booked once: a replayed
-- finalize, reservation, reversal or settlement fails instead of moving
-- money twice.
CREATE UNIQUE INDEX IF NOT EXISTS uq_ledger_reference
    ON ledger_entries (reference_type, reference_id, account_id, direction);
CREATE INDEX IF NOT EXISTS idx_ledger_group ON ledger_entries (entry_group_id);
CREATE INDEX IF NOT EXISTS idx_ledger_account_entry ON ledger_entries (account_id, id) INCLUDE (direction, amount_minor_units);

-- Saved balance of one account up to and including one ledger entry. A
-- cache only: the ledger is the source of truth, and any row can be deleted.
CREATE TABLE IF NOT EXISTS account_checkpoints (
    account_id TEXT PRIMARY KEY,
    through_entry_id BIGINT NOT NULL,
    balance_minor_units BIGINT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- One row per bank transfer received from a customer. The unique reference
-- (stored without spaces, upper case) stops a transfer being credited twice.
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

CREATE TABLE IF NOT EXISTS bandwidth_sessions (
    session_id UUID PRIMARY KEY,
    node_id UUID NOT NULL REFERENCES nodes(id),
    enterprise_client_id UUID NOT NULL REFERENCES enterprise_clients(id),
    session_token_hash VARCHAR(128) NOT NULL,
    started_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    ended_at TIMESTAMPTZ,
    gateway_confirmed_bytes BIGINT NOT NULL DEFAULT 0, -- source of truth for payment
    client_reported_bytes BIGINT,                       -- diagnostic / fraud signal only
    dest_category VARCHAR(30),
    status VARCHAR(20) NOT NULL DEFAULT 'open', -- open -> active (claimed by the gateway) -> finalized
    ml_fraud_score NUMERIC(6,5),   -- 0.0 (looks fine) to 1.0 (high risk), from the fraud-scoring service
    ml_fraud_flag BOOLEAN NOT NULL DEFAULT false,
    claimed_at TIMESTAMPTZ,
    credited_minor_units BIGINT,  -- only sessions from before 3b-2; now see usage_hourly
    last_report_at TIMESTAMPTZ    -- last usage report from the gateway
);
CREATE INDEX IF NOT EXISTS idx_sessions_started ON bandwidth_sessions (started_at);
CREATE INDEX IF NOT EXISTS idx_sessions_enterprise ON bandwidth_sessions (enterprise_client_id, started_at);
CREATE INDEX IF NOT EXISTS idx_sessions_node ON bandwidth_sessions (node_id, started_at);
CREATE INDEX IF NOT EXISTS idx_sessions_active ON bandwidth_sessions (session_id) WHERE status = 'active';
CREATE INDEX IF NOT EXISTS idx_sessions_unscored ON bandwidth_sessions (ended_at) WHERE status = 'finalized' AND ml_fraud_score IS NULL;

-- Bytes per customer, node and booking period (an hour by default), with the
-- prices that applied. Each row is booked once and never changes after that.
CREATE TABLE IF NOT EXISTS usage_hourly (
    id BIGSERIAL PRIMARY KEY,
    enterprise_client_id UUID NOT NULL REFERENCES enterprise_clients(id),
    node_id UUID NOT NULL REFERENCES nodes(id),
    hour TIMESTAMPTZ NOT NULL,
    customer_price BIGINT NOT NULL,
    node_price BIGINT NOT NULL,
    bytes BIGINT NOT NULL CHECK (bytes >= 0),
    booked_at TIMESTAMPTZ,
    charged_minor_units BIGINT,
    earned_minor_units BIGINT,
    CHECK (customer_price > node_price AND node_price > 0)
);
CREATE UNIQUE INDEX IF NOT EXISTS uq_usage_open ON usage_hourly
    (enterprise_client_id, node_id, hour, customer_price, node_price) WHERE booked_at IS NULL;
CREATE INDEX IF NOT EXISTS idx_usage_enterprise ON usage_hourly (enterprise_client_id, hour);
CREATE INDEX IF NOT EXISTS idx_usage_node_open ON usage_hourly (node_id) WHERE booked_at IS NULL;

-- Credit set aside for one customer on one gateway process.
CREATE TABLE IF NOT EXISTS credit_leases (
    enterprise_client_id UUID NOT NULL REFERENCES enterprise_clients(id),
    gateway_id VARCHAR(64) NOT NULL,
    unused_bytes BIGINT NOT NULL CHECK (unused_bytes >= 0),
    customer_price BIGINT NOT NULL,
    node_price BIGINT NOT NULL,
    expires_at TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (enterprise_client_id, gateway_id)
);

-- Every call to the fraud-scoring service is logged here, independent of
-- bandwidth_sessions, so the model's behavior is auditable even if a
-- session's own score field is later overwritten by a rescore.
CREATE TABLE IF NOT EXISTS fraud_score_log (
    id BIGSERIAL PRIMARY KEY,
    session_id UUID NOT NULL,
    node_id UUID NOT NULL,
    model_version VARCHAR(20) NOT NULL,
    score NUMERIC(6,5) NOT NULL,
    flagged BOOLEAN NOT NULL,
    features_json JSONB NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS payout_requests (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id TEXT NOT NULL REFERENCES users(id),
    amount_minor_units BIGINT NOT NULL,
    rail VARCHAR(20) NOT NULL,
    provider VARCHAR(30),
    provider_reference VARCHAR(100),
    idempotency_key VARCHAR(64) NOT NULL, -- client-supplied, unique per user (uq_payout_idempotency)
    status VARCHAR(20) NOT NULL DEFAULT 'pending', -- reserved, submitted, success, failed, needs_review
    failure_reason TEXT,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    phone VARCHAR(20),
    network VARCHAR(20),
    provider_request_id VARCHAR(100),
    CONSTRAINT payout_requests_status_check
        CHECK (status IN ('reserved', 'submitted', 'success', 'failed', 'needs_review')),
    CONSTRAINT payout_requests_amount_check CHECK (amount_minor_units > 0)
);
CREATE UNIQUE INDEX IF NOT EXISTS uq_payout_idempotency ON payout_requests (user_id, idempotency_key);
CREATE INDEX IF NOT EXISTS idx_payout_status ON payout_requests (status, updated_at);
CREATE INDEX IF NOT EXISTS idx_payout_created ON payout_requests (created_at, id);

CREATE TABLE IF NOT EXISTS node_heartbeats (
    node_id UUID NOT NULL REFERENCES nodes(id),
    time TIMESTAMPTZ NOT NULL DEFAULT now(),
    battery_pct SMALLINT,
    is_charging BOOLEAN,
    network_type VARCHAR(10), -- wifi, cellular, ethernet
    app_version VARCHAR(20)
);

-- One-time codes for phone-based login. Never store the plain code at
-- rest longer than necessary to verify it — hashed, short-lived, single
-- use (consumed_at set on successful verification).
CREATE TABLE IF NOT EXISTS otp_requests (
    id BIGSERIAL PRIMARY KEY,
    phone_number VARCHAR(20) NOT NULL,
    code_hash VARCHAR(64) NOT NULL,
    expires_at TIMESTAMPTZ NOT NULL,
    consumed_at TIMESTAMPTZ,
    attempt_count INTEGER NOT NULL DEFAULT 0,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    request_ip VARCHAR(64) -- per-IP rate limiting
);
CREATE INDEX IF NOT EXISTS idx_otp_phone ON otp_requests(phone_number, created_at);
CREATE INDEX IF NOT EXISTS idx_otp_ip ON otp_requests (request_ip, created_at);

-- Logged-out user tokens (by jti), kept until the token would have expired.
CREATE TABLE IF NOT EXISTS revoked_tokens (
    jti VARCHAR(64) PRIMARY KEY,
    user_id TEXT NOT NULL,
    expires_at TIMESTAMPTZ NOT NULL,
    revoked_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_revoked_tokens_expiry ON revoked_tokens (expires_at);

-- Domains (and all their subdomains) no node may connect to on behalf of a
-- customer. Enforced by the gateway and again by every node.
CREATE TABLE IF NOT EXISTS egress_denied_domains (
    domain VARCHAR(253) PRIMARY KEY, -- lower case, no trailing dot
    reason TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
