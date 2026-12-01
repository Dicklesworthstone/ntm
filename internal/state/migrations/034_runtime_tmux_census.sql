-- Keep the latest successful census even when it removed the last pane.
-- Per-row timestamps alone cannot reject a late insert after an empty fleet.
CREATE TABLE runtime_tmux_census (
    id INTEGER PRIMARY KEY CHECK (id = 1),
    observed_at_ns INTEGER NOT NULL
);
