ALTER TABLE launch_requests ADD COLUMN target_number INTEGER;
ALTER TABLE launch_requests ADD COLUMN last_error TEXT;
ALTER TABLE launch_requests ADD COLUMN retry_at TEXT;
ALTER TABLE runs ADD COLUMN stop_requested INTEGER NOT NULL DEFAULT 0 CHECK (stop_requested IN (0, 1));

CREATE TABLE workflow_locks (
    repository_id TEXT NOT NULL REFERENCES repositories(id),
    target_node_id TEXT NOT NULL,
    owner TEXT NOT NULL UNIQUE REFERENCES runs(id),
    PRIMARY KEY (repository_id, target_node_id)
) STRICT;

CREATE TABLE poll_wakeups (
    repository_id TEXT PRIMARY KEY NOT NULL REFERENCES repositories(id)
) STRICT;
