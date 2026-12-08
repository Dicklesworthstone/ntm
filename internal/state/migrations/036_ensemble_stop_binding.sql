-- The physical tmux session (session ID plus tmux server identity) that an
-- ensemble's first stop observed under its session name, recorded before that
-- stop acted. Later stops refuse a session the name now resolves to if it is a
-- different one, so work that replaced the ensemble's session under the same
-- name is never stopped as the ensemble. NULL or '' means no stop has bound
-- the ensemble yet.
ALTER TABLE ensemble_sessions ADD COLUMN stop_binding_json TEXT;
