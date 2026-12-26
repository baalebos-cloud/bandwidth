-- Credit already booked stays in the append-only ledger under ent:<id>, so
-- its top-up records must stay too: they are its only evidence, and their
-- unique bank references are what stops a transfer being credited again
-- after this migration is reapplied. The table is dropped only when empty.
DROP INDEX IF EXISTS idx_ledger_account_entry;
DROP TABLE IF EXISTS account_checkpoints;
DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM enterprise_topups) THEN
        DROP TABLE enterprise_topups;
    END IF;
END $$;
