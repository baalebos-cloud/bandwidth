-- Note: plaintext API keys cannot be restored (only hashes were kept);
-- the column comes back empty and existing keys must be reissued.
ALTER TABLE users DROP COLUMN IF EXISTS tokens_valid_after;
DROP TABLE IF EXISTS revoked_tokens;
DROP INDEX IF EXISTS idx_otp_ip;
ALTER TABLE otp_requests DROP COLUMN IF EXISTS request_ip;
DROP INDEX IF EXISTS idx_enterprise_registered_ip;
DROP INDEX IF EXISTS uq_enterprise_api_key_hash;
ALTER TABLE enterprise_clients ADD COLUMN IF NOT EXISTS api_key VARCHAR(64);
ALTER TABLE enterprise_clients DROP COLUMN IF EXISTS registered_ip;
ALTER TABLE enterprise_clients DROP COLUMN IF EXISTS api_key_prefix;
ALTER TABLE enterprise_clients DROP COLUMN IF EXISTS api_key_hash;
