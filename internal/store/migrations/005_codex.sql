ALTER TABLE launch_requests ADD COLUMN resume_root TEXT REFERENCES runs(id);
ALTER TABLE launch_requests ADD COLUMN resume_attempt INTEGER;
ALTER TABLE launch_requests ADD COLUMN origin_run_id TEXT REFERENCES runs(id);
ALTER TABLE launch_requests ADD COLUMN checkpoint_id TEXT;
ALTER TABLE launch_requests ADD COLUMN resume_revision TEXT;
ALTER TABLE launch_requests ADD COLUMN resume_profile TEXT;
ALTER TABLE launch_requests ADD COLUMN resume_path TEXT;

CREATE UNIQUE INDEX launch_resume_once ON launch_requests(resume_root,resume_attempt)
WHERE trigger_kind='codex_resume';

CREATE TABLE codex_profiles (
    profile TEXT PRIMARY KEY NOT NULL,
    next_check TEXT NOT NULL,
    failures INTEGER NOT NULL DEFAULT 0,
    observed_at TEXT,
    error TEXT NOT NULL DEFAULT ''
) STRICT;

CREATE TABLE codex_usage (
    profile TEXT NOT NULL REFERENCES codex_profiles(profile),
    limit_id TEXT NOT NULL,
    payload TEXT NOT NULL CHECK (json_valid(payload)),
    observed_at TEXT NOT NULL,
    PRIMARY KEY(profile,limit_id)
) STRICT;

CREATE TABLE codex_waits (
    run_id TEXT PRIMARY KEY NOT NULL REFERENCES runs(id),
    root_run_id TEXT NOT NULL REFERENCES runs(id),
    repository_id TEXT NOT NULL REFERENCES repositories(id),
    target_node_id TEXT NOT NULL,
    scope_node_id TEXT NOT NULL,
    target_kind TEXT NOT NULL,
    target_number INTEGER NOT NULL,
    workflow_id TEXT NOT NULL,
    workflow_path TEXT NOT NULL,
    workflow_revision TEXT NOT NULL,
    profile TEXT NOT NULL,
    limit_id TEXT NOT NULL,
    limit_json TEXT NOT NULL CHECK (json_valid(limit_json)),
    checkpoint_id TEXT NOT NULL,
    detected_at TEXT NOT NULL,
    attempt INTEGER NOT NULL,
    max_attempts INTEGER NOT NULL,
    state TEXT NOT NULL CHECK (state IN ('waiting','queued','resumed','attention','dismissed')),
    reason TEXT NOT NULL DEFAULT '',
    resume_request_id TEXT REFERENCES launch_requests(id)
) STRICT;

CREATE INDEX codex_wait_profile ON codex_waits(profile,state,detected_at);
CREATE INDEX codex_wait_scope ON codex_waits(repository_id,scope_node_id,state);
