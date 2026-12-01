CREATE TABLE config_revisions (
    revision TEXT PRIMARY KEY NOT NULL,
    yaml TEXT NOT NULL,
    recorded_at TEXT NOT NULL
) STRICT;

CREATE TABLE active_config (
    singleton INTEGER PRIMARY KEY CHECK (singleton = 1),
    source_path TEXT NOT NULL,
    revision TEXT NOT NULL REFERENCES config_revisions(revision)
) STRICT;

CREATE TABLE repositories (
    id TEXT PRIMARY KEY NOT NULL,
    github TEXT NOT NULL
) STRICT;

CREATE TABLE snapshots (
    repository_id TEXT NOT NULL REFERENCES repositories(id),
    node_id TEXT NOT NULL,
    kind TEXT NOT NULL CHECK (kind IN ('issue', 'pull_request')),
    number INTEGER NOT NULL CHECK (number > 0),
    state TEXT NOT NULL CHECK (state IN ('open', 'closed')),
    availability TEXT NOT NULL DEFAULT 'available'
        CHECK (availability IN ('available', 'deleted', 'inaccessible', 'missing')),
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    observed_at TEXT NOT NULL,
    payload TEXT NOT NULL CHECK (json_valid(payload)),
    PRIMARY KEY (repository_id, node_id)
) STRICT;

CREATE TABLE fetch_cursors (
    repository_id TEXT NOT NULL REFERENCES repositories(id),
    stream TEXT NOT NULL,
    cursor TEXT NOT NULL,
    fetched_at TEXT NOT NULL,
    PRIMARY KEY (repository_id, stream)
) STRICT;

CREATE TABLE rule_baselines (
    repository_id TEXT NOT NULL REFERENCES repositories(id),
    rule_id TEXT NOT NULL,
    generation INTEGER NOT NULL CHECK (generation > 0),
    config_revision TEXT NOT NULL REFERENCES config_revisions(revision),
    baseline_at TEXT NOT NULL,
    PRIMARY KEY (repository_id, rule_id)
) STRICT;

CREATE TABLE rule_matches (
    repository_id TEXT NOT NULL,
    rule_id TEXT NOT NULL,
    node_id TEXT NOT NULL,
    generation INTEGER NOT NULL CHECK (generation > 0),
    matched INTEGER NOT NULL CHECK (matched IN (0, 1)),
    transition_no INTEGER NOT NULL CHECK (transition_no >= 0),
    PRIMARY KEY (repository_id, rule_id, node_id),
    FOREIGN KEY (repository_id, rule_id) REFERENCES rule_baselines(repository_id, rule_id),
    FOREIGN KEY (repository_id, node_id) REFERENCES snapshots(repository_id, node_id)
) STRICT;

CREATE TABLE launch_requests (
    id TEXT PRIMARY KEY NOT NULL,
    repository_id TEXT NOT NULL REFERENCES repositories(id),
    target_node_id TEXT NOT NULL,
    target_kind TEXT NOT NULL CHECK (target_kind IN ('issue', 'pull_request')),
    config_revision TEXT NOT NULL REFERENCES config_revisions(revision),
    workflow_id TEXT NOT NULL,
    trigger_kind TEXT NOT NULL CHECK (trigger_kind IN ('on_match', 'on_create', 'manual', 'codex_resume')),
    rule_id TEXT,
    transition_no INTEGER,
    detected_at TEXT,
    requested_at TEXT NOT NULL,
    reason TEXT NOT NULL,
    state TEXT NOT NULL DEFAULT 'queued' CHECK (state IN ('queued', 'started', 'cancelled')),
    UNIQUE (id, repository_id, target_node_id),
    CHECK (
        (trigger_kind = 'on_match' AND rule_id IS NOT NULL AND transition_no IS NOT NULL
         AND transition_no > 0 AND detected_at IS NOT NULL)
        OR (trigger_kind = 'on_create' AND rule_id IS NOT NULL AND target_kind = 'pull_request'
            AND transition_no IS NULL AND detected_at IS NOT NULL)
        OR (trigger_kind IN ('manual', 'codex_resume') AND rule_id IS NULL AND transition_no IS NULL)
    )
) STRICT;

CREATE UNIQUE INDEX launch_match_once
    ON launch_requests(repository_id, rule_id, target_node_id, transition_no)
    WHERE trigger_kind = 'on_match';

CREATE UNIQUE INDEX launch_create_once
    ON launch_requests(repository_id, rule_id, target_node_id)
    WHERE trigger_kind = 'on_create';

CREATE INDEX launch_queue ON launch_requests(state, requested_at, id);

CREATE TABLE runs (
    id TEXT PRIMARY KEY NOT NULL,
    request_id TEXT NOT NULL UNIQUE,
    repository_id TEXT NOT NULL,
    target_node_id TEXT NOT NULL,
    config_revision TEXT NOT NULL REFERENCES config_revisions(revision),
    workflow_revision TEXT,
    state TEXT NOT NULL CHECK (state IN ('running', 'finished', 'interrupted')),
    needs_confirmation INTEGER NOT NULL DEFAULT 0 CHECK (needs_confirmation IN (0, 1)),
    started_at TEXT NOT NULL,
    ended_at TEXT,
    exit_code INTEGER,
    timed_out INTEGER NOT NULL DEFAULT 0 CHECK (timed_out IN (0, 1)),
    failure_reason TEXT,
    result_json TEXT CHECK (json_valid(result_json)),
    log_path TEXT,
    FOREIGN KEY (request_id, repository_id, target_node_id)
        REFERENCES launch_requests(id, repository_id, target_node_id)
) STRICT;

CREATE UNIQUE INDEX run_active_target
    ON runs(repository_id, target_node_id)
    WHERE state = 'running' OR needs_confirmation = 1;

CREATE TABLE operations (
    id TEXT PRIMARY KEY NOT NULL,
    kind TEXT NOT NULL,
    repository_id TEXT REFERENCES repositories(id),
    target_node_id TEXT,
    run_id TEXT REFERENCES runs(id),
    config_revision TEXT REFERENCES config_revisions(revision),
    occurred_at TEXT NOT NULL,
    details TEXT NOT NULL CHECK (json_valid(details))
) STRICT;
