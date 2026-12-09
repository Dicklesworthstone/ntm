-- Whether the mail sweep could not read all of an inbox's unread mail, so
-- unread_count is a lower bound (adapters AgentMailStats.UnreadLowerBound).
-- Rows written before this column existed keep reading as exact, as they did.
ALTER TABLE runtime_coordination
    ADD COLUMN unread_lower_bound INTEGER NOT NULL DEFAULT 0;
