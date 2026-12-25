-- Session lists read the newest rows, for everyone or for one customer, and
-- every finalize counts the node's recent sessions. Without these each of
-- those reads the whole table.
CREATE INDEX idx_sessions_started ON bandwidth_sessions (started_at);
CREATE INDEX idx_sessions_enterprise ON bandwidth_sessions (enterprise_client_id, started_at);
CREATE INDEX idx_sessions_node ON bandwidth_sessions (node_id, started_at);
-- The payout recovery sweep pages in this order.
CREATE INDEX idx_payout_created ON payout_requests (created_at, id);
