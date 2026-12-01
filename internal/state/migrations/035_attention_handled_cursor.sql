-- Existing item state has no reliable occurrence cursor. Preserve its legacy
-- fingerprint behavior until the operator handles an identified occurrence.
ALTER TABLE attention_item_states
    ADD COLUMN handled_through_cursor INTEGER NOT NULL DEFAULT 0;
