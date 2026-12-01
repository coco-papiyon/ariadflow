CREATE TABLE effect_batches (
    id TEXT PRIMARY KEY NOT NULL,
    repository_id TEXT NOT NULL REFERENCES repositories(id),
    github TEXT NOT NULL,
    auth_profile TEXT NOT NULL,
    target_node_id TEXT NOT NULL,
    config_revision TEXT NOT NULL REFERENCES config_revisions(revision),
    run_id TEXT UNIQUE REFERENCES runs(id),
    kind TEXT NOT NULL CHECK (kind IN ('result','approval')),
    state TEXT NOT NULL CHECK (state IN ('pending','failed','attention','done')),
    reason TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL
) STRICT;

CREATE TABLE effect_steps (
    batch_id TEXT NOT NULL REFERENCES effect_batches(id),
    position INTEGER NOT NULL,
    target_node_id TEXT NOT NULL,
    spec TEXT NOT NULL CHECK (json_valid(spec)),
    state TEXT NOT NULL DEFAULT 'pending' CHECK (state IN ('pending','failed','attention','done','skipped')),
    before_value TEXT,
    before_item TEXT,
    reason TEXT NOT NULL DEFAULT '',
    PRIMARY KEY(batch_id, position)
) STRICT;

CREATE INDEX effect_target ON effect_steps(target_node_id, batch_id);
CREATE INDEX effect_batch_target ON effect_batches(repository_id, target_node_id, state);

CREATE VIEW held_effect_targets AS
SELECT b.repository_id, b.target_node_id, b.id, b.created_at
FROM effect_batches b WHERE b.state <> 'done'
UNION
SELECT b.repository_id, s.target_node_id, b.id, b.created_at
FROM effect_batches b JOIN effect_steps s ON s.batch_id=b.id WHERE b.state <> 'done';
