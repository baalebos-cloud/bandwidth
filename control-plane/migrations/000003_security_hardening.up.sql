-- Phase 2: security hardening.

-- 1. Enterprise API keys are stored only as a SHA-256 hash plus a short
--    display prefix. Existing plaintext keys are hashed in place, so
--    already-issued keys keep working, then the plaintext column is dropped.
ALTER TABLE enterprise_clients ADD COLUMN IF NOT EXISTS api_key_hash VARCHAR(64);
ALTER TABLE enterprise_clients ADD COLUMN IF NOT EXISTS api_key_prefix VARCHAR(16);
ALTER TABLE enterprise_clients ADD COLUMN IF NOT EXISTS registered_ip VARCHAR(64);
UPDATE enterprise_clients
   SET api_key_hash = encode(digest(api_key, 'sha256'), 'hex'),
       api_key_prefix = left(api_key, 12)
 WHERE api_key IS NOT NULL AND api_key_hash IS NULL;
ALTER TABLE enterprise_clients DROP COLUMN IF EXISTS api_key;
CREATE UNIQUE INDEX IF NOT EXISTS uq_enterprise_api_key_hash ON enterprise_clients (api_key_hash);
CREATE INDEX IF NOT EXISTS idx_enterprise_registered_ip ON enterprise_clients (registered_ip, created_at);

-- 2. OTP abuse limits are enforced per phone and per client IP.
ALTER TABLE otp_requests ADD COLUMN IF NOT EXISTS request_ip VARCHAR(64);
CREATE INDEX IF NOT EXISTS idx_otp_ip ON otp_requests (request_ip, created_at);

-- 3. User token revocation: single tokens (logout) by jti, and every token
--    issued before users.tokens_valid_after ("sign out everywhere").
CREATE TABLE IF NOT EXISTS revoked_tokens (
    jti VARCHAR(64) PRIMARY KEY,
    user_id TEXT NOT NULL,
    expires_at TIMESTAMPTZ NOT NULL,
    revoked_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_revoked_tokens_expiry ON revoked_tokens (expires_at);
ALTER TABLE users ADD COLUMN IF NOT EXISTS tokens_valid_after TIMESTAMPTZ;
