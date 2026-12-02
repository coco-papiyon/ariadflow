package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"time"

	"github.com/coco-papiyon/ariadflow/internal/config"
)

type EffectSpec struct {
	Target, Kind, Label string
	Add, Dependent      bool
	Status              *config.StatusChange
	OriginStatus        *config.StatusChange
}

type EffectPlan struct {
	ID, GitHub, Profile string
	Specs               []EffectSpec
	Attention           string
}

type EffectBatch struct {
	ID, Repository, GitHub, Profile, Target, Revision, RunID, Kind, State, Reason string
	Steps                                                                         []EffectStep
}

type EffectStep struct {
	Position                int
	Spec                    EffectSpec
	State, Reason           string
	BeforeValue, BeforeItem *string
}

func createEffects(ctx context.Context, tx *sql.Tx, plan EffectPlan, repo, target, revision, run, kind, now string) error {
	state := "pending"
	if plan.Attention != "" {
		state = "attention"
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO effect_batches(id,repository_id,github,auth_profile,target_node_id,
		config_revision,run_id,kind,state,reason,created_at) VALUES (?,?,?,?,?,?,nullif(?,''),?,?,?,?)`,
		plan.ID, repo, plan.GitHub, plan.Profile, target, revision, run, kind, state, plan.Attention, now); err != nil {
		return err
	}
	for i, spec := range plan.Specs {
		value, err := json.Marshal(spec)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO effect_steps(batch_id,position,target_node_id,spec) VALUES (?,?,?,?)`,
			plan.ID, i, spec.Target, string(value)); err != nil {
			return err
		}
	}
	return audit(ctx, tx, "effects_"+kind, repo, target, run, revision, plan.ID, now)
}

func (s *Store) SaveApproval(ctx context.Context, plan EffectPlan, repo, target, revision string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	existing, err := readBatch(ctx, tx, plan.ID)
	if err == nil {
		if existing.Repository != repo || existing.Target != target || existing.Kind != "approval" {
			return errors.New("approval operation ID already belongs to a different request")
		}
		if len(existing.Steps) != len(plan.Specs) {
			return errors.New("approval operation ID has a different set of changes")
		}
		for i, step := range existing.Steps {
			if !reflect.DeepEqual(step.Spec, plan.Specs[i]) {
				return errors.New("approval operation ID has different changes")
			}
		}
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	var current string
	if err := tx.QueryRowContext(ctx, "SELECT revision FROM active_config WHERE singleton=1").Scan(&current); err != nil {
		return err
	}
	if current != revision {
		return ErrStalePoll
	}
	if err := createEffects(ctx, tx, plan, repo, target, revision, "", "approval", timestamp(time.Now())); err != nil {
		return err
	}
	return tx.Commit()
}

func readBatch(ctx context.Context, tx *sql.Tx, id string) (b EffectBatch, err error) {
	err = tx.QueryRowContext(ctx, `SELECT id,repository_id,github,auth_profile,target_node_id,config_revision,
		coalesce(run_id,''),kind,state,reason FROM effect_batches WHERE id=?`, id).Scan(
		&b.ID, &b.Repository, &b.GitHub, &b.Profile, &b.Target, &b.Revision, &b.RunID, &b.Kind, &b.State, &b.Reason)
	if err != nil {
		return b, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT position,spec,state,reason,before_value,before_item FROM effect_steps
		WHERE batch_id=? ORDER BY position`, id)
	if err != nil {
		return b, err
	}
	defer rows.Close()
	for rows.Next() {
		var step EffectStep
		var body string
		if err := rows.Scan(&step.Position, &body, &step.State, &step.Reason, &step.BeforeValue, &step.BeforeItem); err != nil {
			return b, err
		}
		if err := json.Unmarshal([]byte(body), &step.Spec); err != nil {
			return b, err
		}
		b.Steps = append(b.Steps, step)
	}
	return b, rows.Err()
}

func (s *Store) Effects(ctx context.Context, id string) ([]EffectBatch, error) {
	return s.effects(ctx, `SELECT id FROM effect_batches WHERE ?='' OR id=? OR run_id=? ORDER BY created_at DESC,id LIMIT 100`, id, id, id)
}

func (s *Store) ApprovalEffects(ctx context.Context, repo, node string) ([]EffectBatch, error) {
	return s.effects(ctx, `SELECT id FROM effect_batches WHERE repository_id=? AND target_node_id=? AND kind='approval'
		ORDER BY created_at DESC,id LIMIT 30`, repo, node)
}

func (s *Store) effects(ctx context.Context, query string, args ...any) ([]EffectBatch, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	var ids []string
	for rows.Next() {
		var candidate string
		if err := rows.Scan(&candidate); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, candidate)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	batches := make([]EffectBatch, 0, len(ids))
	for _, candidate := range ids {
		b, err := readBatch(ctx, tx, candidate)
		if err != nil {
			return nil, err
		}
		batches = append(batches, b)
	}
	return batches, nil
}

func (s *Store) PendingEffect(ctx context.Context) (EffectBatch, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return EffectBatch{}, err
	}
	defer tx.Rollback()
	var id string
	err = tx.QueryRowContext(ctx, `SELECT b.id FROM effect_batches b
		WHERE b.state='pending' AND NOT EXISTS(
		  SELECT 1 FROM effect_steps step JOIN runs r ON r.repository_id=b.repository_id
		  LEFT JOIN workflow_locks l ON l.owner=r.id
		  WHERE step.batch_id=b.id AND step.state='pending' AND (r.state='running' OR r.needs_confirmation=1)
		    AND (r.target_node_id=step.target_node_id OR l.target_node_id=step.target_node_id)
		) AND NOT EXISTS(
		  SELECT 1 FROM held_effect_targets mine JOIN held_effect_targets earlier
		    ON earlier.repository_id=mine.repository_id AND earlier.target_node_id=mine.target_node_id
		  WHERE mine.id=b.id AND (earlier.created_at,earlier.id)<(b.created_at,b.id)
		) ORDER BY b.created_at,b.id LIMIT 1`).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return EffectBatch{}, nil
	}
	if err != nil {
		return EffectBatch{}, err
	}
	return readBatch(ctx, tx, id)
}

func (s *Store) RecordBeforeStatus(ctx context.Context, batch string, position int, value, item string) error {
	r, err := s.db.ExecContext(ctx, `UPDATE effect_steps SET before_value=?,before_item=? WHERE batch_id=? AND position=?
		AND state='pending' AND before_value IS NULL`, value, item, batch, position)
	if err != nil {
		return err
	}
	return requireChange(r)
}

func (s *Store) RecordEffect(ctx context.Context, batch EffectBatch, step EffectStep, state, reason string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	r, err := tx.ExecContext(ctx, `UPDATE effect_steps SET state=?,reason=? WHERE batch_id=? AND position=? AND state='pending'`,
		state, reason, batch.ID, step.Position)
	if err != nil {
		return err
	}
	if err := requireChange(r); err != nil {
		return err
	}
	if err := audit(ctx, tx, "effect_"+state, batch.Repository, step.Spec.Target, batch.RunID, batch.Revision,
		fmt.Sprintf("%s/%d %s", batch.ID, step.Position, reason), timestamp(time.Now())); err != nil {
		return err
	}
	if err := summarizeEffects(ctx, tx, batch.ID, batch.Repository); err != nil {
		return err
	}
	return tx.Commit()
}

func summarizeEffects(ctx context.Context, tx *sql.Tx, id, repo string) error {
	var state string
	err := tx.QueryRowContext(ctx, `UPDATE effect_batches SET state=CASE
		WHEN EXISTS(SELECT 1 FROM effect_steps WHERE batch_id=?1 AND state='pending') THEN 'pending'
		WHEN EXISTS(SELECT 1 FROM effect_steps WHERE batch_id=?1 AND state='attention') THEN 'attention'
		WHEN EXISTS(SELECT 1 FROM effect_steps WHERE batch_id=?1 AND state='failed') THEN 'failed'
		ELSE 'done' END WHERE id=?1 RETURNING state`, id).Scan(&state)
	if err != nil {
		return err
	}
	if state == "done" {
		return wake(ctx, tx, repo)
	}
	return nil
}

func (s *Store) RetryEffects(ctx context.Context, id string, acceptCurrent bool) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	b, err := readBatch(ctx, tx, id)
	if err != nil {
		return err
	}
	if b.State == "pending" || b.State == "done" {
		return nil
	}
	if acceptCurrent {
		if b.State != "attention" {
			return errors.New("only an effect waiting for operator confirmation can be accepted")
		}
		if _, err := tx.ExecContext(ctx, `UPDATE effect_steps SET state='skipped',reason='operator kept current value'
			WHERE batch_id=? AND state='attention'`, id); err != nil {
			return err
		}
	} else {
		if _, err := tx.ExecContext(ctx, `UPDATE effect_steps SET state='pending',reason='' WHERE batch_id=? AND state='failed'`, id); err != nil {
			return err
		}
	}
	// Empty attention batches record a rejected scope and require explicit acceptance.
	if len(b.Steps) == 0 && !acceptCurrent {
		return errors.New(b.Reason)
	}
	if err := audit(ctx, tx, "effects_retry", b.Repository, b.Target, b.RunID, b.Revision, id, timestamp(time.Now())); err != nil {
		return err
	}
	if err := summarizeEffects(ctx, tx, id, b.Repository); err != nil {
		return err
	}
	return tx.Commit()
}

func effectHolds(ctx context.Context, tx *sql.Tx, repository string) (map[string]bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT target_node_id FROM held_effect_targets WHERE repository_id=?
		UNION SELECT target_node_id FROM codex_waits WHERE repository_id=? AND state IN ('waiting','queued','attention')
		UNION SELECT scope_node_id FROM codex_waits WHERE repository_id=? AND state IN ('waiting','queued','attention')`,
		repository, repository, repository)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make(map[string]bool)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		result[id] = true
	}
	return result, rows.Err()
}
