-- Agent Mail recipient names are unique within a project. Legacy rows lack a
-- trustworthy project identity. Preserve them in an unreadable legacy scope
-- until the normal freshness GC removes them.
CREATE TABLE runtime_coordination_scoped (
    project_dir TEXT NOT NULL,
    agent_name TEXT NOT NULL,
    session_name TEXT,
    pane TEXT,
    unread_count INTEGER NOT NULL DEFAULT 0,
    pending_ack_count INTEGER NOT NULL DEFAULT 0,
    urgent_count INTEGER NOT NULL DEFAULT 0,
    last_message_at TIMESTAMP,
    last_sent_at TIMESTAMP,
    last_received_at TIMESTAMP,
    collected_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    stale_after TIMESTAMP NOT NULL,
    last_message_subject TEXT,
    last_message_subject_disclosure TEXT,
    last_message_preview TEXT,
    last_message_preview_disclosure TEXT,
    PRIMARY KEY (project_dir, agent_name)
);

INSERT INTO runtime_coordination_scoped (
    project_dir, agent_name, session_name, pane, unread_count, pending_ack_count,
    urgent_count, last_message_at, last_sent_at, last_received_at, collected_at,
    stale_after, last_message_subject, last_message_subject_disclosure,
    last_message_preview, last_message_preview_disclosure
)
SELECT '', agent_name, session_name, pane, unread_count, pending_ack_count,
    urgent_count, last_message_at, last_sent_at, last_received_at, collected_at,
    stale_after, last_message_subject, last_message_subject_disclosure,
    last_message_preview, last_message_preview_disclosure
FROM runtime_coordination;

DROP TABLE runtime_coordination;
ALTER TABLE runtime_coordination_scoped RENAME TO runtime_coordination;

CREATE INDEX idx_runtime_coord_session ON runtime_coordination(project_dir, session_name);
CREATE INDEX idx_runtime_coord_stale ON runtime_coordination(stale_after);
