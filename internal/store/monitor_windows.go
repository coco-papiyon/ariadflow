package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/coco-papiyon/ariadflow/internal/config"
	"github.com/coco-papiyon/ariadflow/internal/monitor"
)

const timeLayout = "2006-01-02T15:04:05.000000000Z"

var ErrStalePoll = errors.New("configuration changed during GitHub observation")

func timestamp(t time.Time) string {
	return t.UTC().Format(timeLayout)
}

func syncRules(ctx context.Context, tx *sql.Tx, snapshot *config.Snapshot, now time.Time) error {
	for _, repo := range snapshot.Config.Repositories {
		if !repo.Enabled {
			continue
		}
		for _, rule := range repo.Rules {
			if !rule.Enabled {
				continue
			}
			body, err := json.Marshal(rule)
			if err != nil {
				return err
			}
			signature := fmt.Sprintf("%x", sha256.Sum256(body))
			_, err = tx.ExecContext(ctx, `
				INSERT INTO rule_baselines(repository_id, rule_id, generation, config_revision, baseline_at, signature, enabled)
				VALUES (?, ?, 1, ?, ?, ?, 1)
				ON CONFLICT(repository_id, rule_id) DO UPDATE SET
				    generation = generation + (enabled = 0 OR signature <> excluded.signature),
				    baseline_at = CASE WHEN enabled = 0 OR signature <> excluded.signature
				                       THEN excluded.baseline_at ELSE baseline_at END,
				    enabled = 1, signature = excluded.signature, config_revision = excluded.config_revision`,
				repo.ID, rule.ID, snapshot.Revision, timestamp(now), signature)
			if err != nil {
				return err
			}
		}
	}
	_, err := tx.ExecContext(ctx, "UPDATE rule_baselines SET enabled = 0 WHERE enabled = 1 AND config_revision <> ?", snapshot.Revision)
	return err
}

func (s *Store) MonitorState(ctx context.Context, repository, revision string) (monitor.State, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return monitor.State{}, err
	}
	defer tx.Rollback()
	state := monitor.State{Targets: make(map[string]monitor.Target)}
	var current string
	if err := tx.QueryRowContext(ctx, "SELECT revision, epoch FROM active_config WHERE singleton = 1").
		Scan(&current, &state.Epoch); err != nil {
		return state, err
	}
	if revision != current {
		return state, ErrStalePoll
	}
	var watermark, full, retry string
	err = tx.QueryRowContext(ctx, `
		SELECT coalesce(f.cursor,''), coalesce(m.last_full,''), coalesce(m.next_retry,''), coalesce(m.failures,0)
		FROM repositories r LEFT JOIN fetch_cursors f ON f.repository_id = r.id AND f.stream = 'github'
		LEFT JOIN monitor_status m ON m.repository_id = r.id WHERE r.id = ?`, repository).
		Scan(&watermark, &full, &retry, &state.Failures)
	if err != nil {
		return state, err
	}
	for _, value := range []struct {
		text string
		dest *time.Time
	}{{watermark, &state.Watermark}, {full, &state.LastFull}, {retry, &state.NextRetry}} {
		if value.text != "" {
			*value.dest, err = time.Parse(time.RFC3339Nano, value.text)
			if err != nil {
				return state, err
			}
		}
	}
	rows, err := tx.QueryContext(ctx, "SELECT payload FROM snapshots WHERE repository_id = ? AND availability = 'available'", repository)
	if err != nil {
		return state, err
	}
	defer rows.Close()
	for rows.Next() {
		var data string
		var target monitor.Target
		if err := rows.Scan(&data); err != nil {
			return state, err
		}
		if err := json.Unmarshal([]byte(data), &target); err != nil {
			return state, err
		}
		state.Targets[target.ID] = target
	}
	return state, rows.Err()
}

func verifyEpoch(ctx context.Context, tx *sql.Tx, epoch int64) error {
	var current int64
	if err := tx.QueryRowContext(ctx, "SELECT epoch FROM active_config WHERE singleton = 1").Scan(&current); err != nil {
		return err
	}
	if current != epoch {
		return ErrStalePoll
	}
	return nil
}

func (s *Store) RecordPollFailure(ctx context.Context, repo string, epoch int64, retry time.Time, reason string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := verifyEpoch(ctx, tx, epoch); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO monitor_status(repository_id, failures, next_retry, error) VALUES (?, 1, ?, ?)
		ON CONFLICT(repository_id) DO UPDATE SET failures = failures + 1, next_retry = excluded.next_retry,
		                                         error = excluded.error`, repo, timestamp(retry), reason)
	if err != nil {
		return err
	}
	return tx.Commit()
}

// CommitPoll publishes the observations, cursor, rule transitions and queue entries together.
func (s *Store) CommitPoll(ctx context.Context, repo config.Repository, revision string, epoch int64, batch monitor.Batch, observed time.Time) (int, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	if err := verifyEpoch(ctx, tx, epoch); err != nil {
		return 0, err
	}
	if batch.Full {
		if _, err := tx.ExecContext(ctx, "UPDATE snapshots SET availability = 'missing' WHERE repository_id = ? AND availability = 'available'", repo.ID); err != nil {
			return 0, err
		}
	}
	targets := slices.Sorted(maps.Keys(batch.Targets))
	for _, id := range targets {
		if err := saveTarget(ctx, tx, repo.ID, batch.Targets[id], observed); err != nil {
			return 0, err
		}
	}
	count := 0
	held, err := effectHolds(ctx, tx, repo.ID)
	if err != nil {
		return 0, err
	}
	for _, rule := range repo.Rules {
		if rule.Enabled {
			queued, err := commitRule(ctx, tx, repo.ID, revision, rule, batch, targets, held, observed)
			if err != nil {
				return 0, err
			}
			count += queued
		}
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO fetch_cursors(repository_id,stream,cursor,fetched_at) VALUES (?,'github',?,?)
		ON CONFLICT(repository_id,stream) DO UPDATE SET cursor=excluded.cursor,fetched_at=excluded.fetched_at`,
		repo.ID, timestamp(batch.StartedAt), timestamp(observed)); err != nil {
		return 0, err
	}
	var full any
	if batch.Full {
		full = timestamp(batch.StartedAt)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO monitor_status(repository_id, last_ok, last_full) VALUES (?, ?, ?)
		ON CONFLICT(repository_id) DO UPDATE SET last_ok=excluded.last_ok,
		  last_full=coalesce(excluded.last_full,last_full), failures=0, next_retry=NULL, error=NULL`,
		repo.ID, timestamp(observed), full); err != nil {
		return 0, err
	}
	return count, tx.Commit()
}

func saveTarget(ctx context.Context, tx *sql.Tx, repo string, target monitor.Target, observed time.Time) error {
	payload, err := json.Marshal(target)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO snapshots(repository_id,node_id,kind,number,state,availability,created_at,updated_at,observed_at,payload)
		VALUES (?,?,?,?,?,'available',?,?,?,?)
		ON CONFLICT(repository_id,node_id) DO UPDATE SET kind=excluded.kind, number=excluded.number,
		    state=excluded.state, availability='available', created_at=excluded.created_at, updated_at=excluded.updated_at,
		    observed_at=excluded.observed_at, payload=excluded.payload`,
		repo, target.ID, target.Kind, target.Number, target.State, timestamp(target.CreatedAt),
		timestamp(target.UpdatedAt), timestamp(observed), string(payload))
	return err
}

type ruleMatch struct {
	generation, transition int
	matched                bool
}

func commitRule(ctx context.Context, tx *sql.Tx, repo, revision string, rule config.Rule,
	batch monitor.Batch, targets []string, held map[string]bool, observed time.Time) (int, error) {
	var generation int
	var baseline string
	if err := tx.QueryRowContext(ctx, `
		SELECT generation, baseline_at FROM rule_baselines
		WHERE repository_id = ? AND rule_id = ? AND config_revision = ? AND enabled = 1`,
		repo, rule.ID, revision).Scan(&generation, &baseline); err != nil {
		return 0, err
	}
	baselineAt, err := time.Parse(time.RFC3339Nano, baseline)
	if err != nil {
		return 0, err
	}
	previous, err := ruleMatches(ctx, tx, repo, rule.ID)
	if err != nil {
		return 0, err
	}
	count := 0
	for _, id := range targets {
		target := batch.Targets[id]
		if target.Kind != rule.Target || held[id] {
			continue
		}
		old := previous[id]
		inGeneration := old.generation == generation
		if rule.Trigger == config.OnCreate && (inGeneration || !target.CreatedAt.After(baselineAt)) {
			continue
		}
		evaluation := monitor.Evaluate(rule.When, target, batch.KnownFields)
		if evaluation == monitor.Unknown {
			continue
		}
		matched := evaluation == monitor.Matched
		if inGeneration && old.matched == matched {
			continue
		}
		newMatch := matched && (inGeneration || target.CreatedAt.After(baselineAt))
		transition := old.transition
		if newMatch {
			var sequence any
			if rule.Trigger == config.OnMatch {
				transition++
				sequence = transition
			}
			result, err := tx.ExecContext(ctx, `
				INSERT INTO launch_requests(id,repository_id,target_node_id,target_kind,config_revision,workflow_id,
				                            trigger_kind,rule_id,transition_no,detected_at,requested_at,reason)
				VALUES (?,?,?,?,?,?,?,?,?,?,?,?)
				ON CONFLICT DO NOTHING`, rand.Text(), repo, id, target.Kind, revision, rule.Workflow,
				rule.Trigger, rule.ID, sequence, timestamp(observed), timestamp(observed), rule.Trigger+" "+rule.ID)
			if err != nil {
				return 0, err
			}
			inserted, err := result.RowsAffected()
			if err != nil {
				return 0, err
			}
			count += int(inserted)
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO rule_matches(repository_id,rule_id,node_id,generation,matched,transition_no)
			VALUES (?,?,?,?,?,?)
			ON CONFLICT(repository_id,rule_id,node_id) DO UPDATE SET
			    generation=excluded.generation, matched=excluded.matched, transition_no=excluded.transition_no`,
			repo, rule.ID, id, generation, matched, transition); err != nil {
			return 0, err
		}
	}
	return count, nil
}

func ruleMatches(ctx context.Context, tx *sql.Tx, repo, rule string) (map[string]ruleMatch, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT node_id,generation,matched,transition_no FROM rule_matches
		WHERE repository_id=? AND rule_id=?`, repo, rule)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make(map[string]ruleMatch)
	for rows.Next() {
		var id string
		var match ruleMatch
		if err := rows.Scan(&id, &match.generation, &match.matched, &match.transition); err != nil {
			return nil, err
		}
		result[id] = match
	}
	return result, rows.Err()
}
