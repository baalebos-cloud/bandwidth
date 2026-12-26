-- Phase 3b-2: charging customers for traffic.
-- The IF NOT EXISTS clauses matter: rolling back keeps usage records.

-- When the gateway last reported this session's bytes. Null for sessions
-- from before metering, whose bytes were paid when they were finalized.
ALTER TABLE bandwidth_sessions ADD COLUMN IF NOT EXISTS last_report_at TIMESTAMPTZ;
CREATE INDEX idx_sessions_active ON bandwidth_sessions (session_id) WHERE status = 'active';
CREATE INDEX idx_sessions_unscored ON bandwidth_sessions (ended_at) WHERE status = 'finalized' AND ml_fraud_score IS NULL;

-- Bytes per customer, node and booking period, with the prices that applied
-- when they were relayed. A row is booked once and never changes after
-- that: bytes that arrive later for the same period start a new row.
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
CREATE TABLE credit_leases (
    enterprise_client_id UUID NOT NULL REFERENCES enterprise_clients(id),
    gateway_id VARCHAR(64) NOT NULL,
    unused_bytes BIGINT NOT NULL CHECK (unused_bytes >= 0),
    customer_price BIGINT NOT NULL,
    node_price BIGINT NOT NULL,
    expires_at TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (enterprise_client_id, gateway_id)
);
