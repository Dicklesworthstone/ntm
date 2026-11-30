-- A durable baseline and its attention events advance in one transaction.
-- Keeping these separate from expiring display projections preserves deltas
-- across CLI invocations and resident-monitor restarts.
CREATE TABLE attention_observations (
    scope TEXT PRIMARY KEY NOT NULL CHECK (length(scope) > 0),
    project_dir TEXT NOT NULL,
    source_path TEXT NOT NULL,
    revision TEXT NOT NULL CHECK (length(revision) > 0),
    observed_at_ns INTEGER NOT NULL,
    payload BLOB NOT NULL CHECK (length(payload) BETWEEN 1 AND 33554432)
);
