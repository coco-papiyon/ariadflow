ALTER TABLE active_config ADD COLUMN epoch INTEGER NOT NULL DEFAULT 1;
ALTER TABLE rule_baselines ADD COLUMN signature TEXT NOT NULL DEFAULT '';
ALTER TABLE rule_baselines ADD COLUMN enabled INTEGER NOT NULL DEFAULT 0 CHECK (enabled IN (0, 1));

CREATE TABLE monitor_status (
    repository_id TEXT PRIMARY KEY NOT NULL REFERENCES repositories(id),
    last_ok TEXT,
    last_full TEXT,
    failures INTEGER NOT NULL DEFAULT 0 CHECK (failures >= 0),
    next_retry TEXT,
    error TEXT
) STRICT;
