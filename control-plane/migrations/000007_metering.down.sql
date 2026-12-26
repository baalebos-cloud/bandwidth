-- Usage records are the evidence for what customers were charged, and
-- unbooked ones are still owed. They, and the column that ties sessions to
-- them, are dropped only if nothing was ever metered.
DROP TABLE IF EXISTS credit_leases;
DROP INDEX IF EXISTS idx_sessions_unscored;
DROP INDEX IF EXISTS idx_sessions_active;
DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM usage_hourly) THEN
        DROP TABLE usage_hourly;
        ALTER TABLE bandwidth_sessions DROP COLUMN last_report_at;
    END IF;
END $$;
