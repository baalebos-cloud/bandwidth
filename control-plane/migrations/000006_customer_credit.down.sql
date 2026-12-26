-- Credit already booked stays in the append-only ledger under ent:<id>.
DROP INDEX IF EXISTS idx_ledger_account_entry;
DROP TABLE IF EXISTS account_checkpoints;
DROP TABLE IF EXISTS enterprise_topups;
