package store

import (
	"context"
	"encoding/json"

	"github.com/coco-papiyon/ariadflow/internal/monitor"
)

type RepositoryStatus struct {
	ID, LastOK, NextRetry, Error string
	Queued, Running, Attention   int
}

func (s *Store) RepositoryStatuses(ctx context.Context) (map[string]RepositoryStatus, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT r.id,coalesce(m.last_ok,''),coalesce(m.next_retry,''),coalesce(m.error,''),
		(SELECT count(*) FROM launch_requests q WHERE q.repository_id=r.id AND q.state='queued'),
		(SELECT count(*) FROM runs x WHERE x.repository_id=r.id AND x.state='running'),
		(SELECT count(*) FROM runs x WHERE x.repository_id=r.id AND (x.needs_confirmation=1
		  OR exists(SELECT 1 FROM effect_batches b WHERE b.run_id=x.id AND b.state='attention')
		  OR exists(SELECT 1 FROM codex_waits c WHERE c.run_id=x.id AND c.state='attention')))
		FROM repositories r LEFT JOIN monitor_status m ON m.repository_id=r.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make(map[string]RepositoryStatus)
	for rows.Next() {
		var row RepositoryStatus
		if err := rows.Scan(&row.ID, &row.LastOK, &row.NextRetry, &row.Error, &row.Queued, &row.Running, &row.Attention); err != nil {
			return nil, err
		}
		items[row.ID] = row
	}
	return items, rows.Err()
}

type TargetSnapshot struct {
	monitor.Target
	Repository, ObservedAt, Availability string
}

type TargetFilter struct {
	Repository, Node, Kind, State, Label string
	Offset                               int
}

func (s *Store) TargetSnapshots(ctx context.Context, repos []string, filter TargetFilter) ([]TargetSnapshot, error) {
	registered, err := json.Marshal(repos)
	if err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT s.repository_id,s.observed_at,s.availability,s.payload
		FROM snapshots s
		WHERE s.repository_id IN (SELECT value FROM json_each(?1))
		AND (?2='' OR s.repository_id=?2) AND (?3='' OR s.node_id=?3) AND (?4='' OR s.kind=?4)
		AND (?5='' OR (?5 IN ('open','closed') AND s.availability='available' AND s.state=?5) OR s.availability=?5)
		AND (?6='' OR EXISTS(SELECT 1 FROM json_each(s.payload,'$.Labels') WHERE value=?6 COLLATE NOCASE))
		ORDER BY s.updated_at DESC,s.repository_id,s.node_id LIMIT 100 OFFSET ?7`,
		string(registered), filter.Repository, filter.Node, filter.Kind, filter.State, filter.Label, filter.Offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []TargetSnapshot
	for rows.Next() {
		var item TargetSnapshot
		var payload string
		if err := rows.Scan(&item.Repository, &item.ObservedAt, &item.Availability, &payload); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(payload), &item.Target); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

type RuleEvaluation struct {
	Rule, Target, Since    string
	Generation, Transition int
	Matched                bool
}

func (s *Store) RecentRuleEvaluations(ctx context.Context, repo, node string) ([]RuleEvaluation, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT b.rule_id,m.node_id,b.baseline_at,b.generation,m.transition_no,m.matched
		FROM rule_baselines b JOIN rule_matches m ON m.repository_id=b.repository_id AND m.rule_id=b.rule_id
		  AND m.generation=b.generation JOIN snapshots t ON t.repository_id=m.repository_id AND t.node_id=m.node_id
		WHERE b.repository_id=? AND b.enabled=1 AND (?='' OR m.node_id=?)
		ORDER BY t.observed_at DESC,b.rule_id,m.node_id LIMIT 50`, repo, node, node)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []RuleEvaluation
	for rows.Next() {
		var row RuleEvaluation
		if err := rows.Scan(&row.Rule, &row.Target, &row.Since, &row.Generation, &row.Transition, &row.Matched); err != nil {
			return nil, err
		}
		items = append(items, row)
	}
	return items, rows.Err()
}
