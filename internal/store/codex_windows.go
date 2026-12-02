package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/coco-papiyon/ariadflow/internal/codex"
	"github.com/coco-papiyon/ariadflow/internal/config"
)

type WaitPlan struct {
	Profile, Path, Revision, Checkpoint, Attention string
	Limit                                          codex.Limit
	Maximum, Number                                int
	Detected                                       time.Time
}

type CodexWait struct {
	RunID, Root, Repository, Target, Scope, Kind, Workflow, Path, Revision, Profile, Checkpoint string
	State, Reason, QueuedRequest                                                                string
	Number, Attempt, Maximum                                                                    int
	Detected                                                                                    time.Time
	Limit                                                                                       codex.Limit
}

const waitsSelect = `SELECT run_id,root_run_id,repository_id,target_node_id,scope_node_id,target_kind,
	target_number,workflow_id,workflow_path,workflow_revision,profile,checkpoint_id,state,reason,
	coalesce(resume_request_id,''),attempt,max_attempts,detected_at,limit_json FROM codex_waits`

func readWaits(rows *sql.Rows) ([]CodexWait, error) {
	defer rows.Close()
	waits := make([]CodexWait, 0)
	for rows.Next() {
		var w CodexWait
		var detected, limit string
		if err := rows.Scan(&w.RunID, &w.Root, &w.Repository, &w.Target, &w.Scope, &w.Kind, &w.Number, &w.Workflow,
			&w.Path, &w.Revision, &w.Profile, &w.Checkpoint, &w.State, &w.Reason, &w.QueuedRequest, &w.Attempt, &w.Maximum, &detected, &limit); err != nil {
			return nil, err
		}
		var err error
		w.Detected, err = time.Parse(time.RFC3339Nano, detected)
		if err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(limit), &w.Limit); err != nil {
			return nil, err
		}
		waits = append(waits, w)
	}
	return waits, rows.Err()
}

func createWait(ctx context.Context, tx *sql.Tx, run, repo, target string, plan WaitPlan) error {
	var root, kind, workflow, scope string
	var attempt int
	err := tx.QueryRowContext(ctx, `SELECT coalesce(q.resume_root,r.id),coalesce(q.resume_attempt,0),
		q.target_kind,q.workflow_id,coalesce(l.target_node_id,r.target_node_id)
		FROM runs r JOIN launch_requests q ON q.id=r.request_id LEFT JOIN workflow_locks l ON l.owner=r.id WHERE r.id=?`, run).
		Scan(&root, &attempt, &kind, &workflow, &scope)
	if err != nil {
		return err
	}
	state, reason := "waiting", plan.Attention
	if reason == "" && attempt >= plan.Maximum {
		reason = "automatic resume attempt limit reached"
	}
	if reason != "" {
		state = "attention"
	}
	data, err := json.Marshal(plan.Limit)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO codex_waits(run_id,root_run_id,repository_id,target_node_id,scope_node_id,target_kind,
		target_number,workflow_id,workflow_path,workflow_revision,profile,limit_id,limit_json,checkpoint_id,detected_at,attempt,
		max_attempts,state,reason) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		run, root, repo, target, scope, kind, plan.Number, workflow, plan.Path, plan.Revision, plan.Profile, plan.Limit.ID,
		string(data), plan.Checkpoint, timestamp(plan.Detected), attempt, plan.Maximum, state, reason); err != nil {
		return err
	}
	if state == "waiting" {
		next := codex.NextCheck(time.Now(), 0, plan.Limit.ResetAt)
		_, err = tx.ExecContext(ctx, `INSERT INTO codex_profiles(profile,next_check) VALUES(?,?)
			ON CONFLICT(profile) DO UPDATE SET next_check=min(next_check,excluded.next_check) WHERE failures=0`, plan.Profile, timestamp(next))
	}
	return err
}

func (s *Store) CodexWaits(ctx context.Context) ([]CodexWait, error) {
	rows, err := s.db.QueryContext(ctx, waitsSelect+" ORDER BY detected_at DESC LIMIT 100")
	if err != nil {
		return nil, err
	}
	return readWaits(rows)
}

func (s *Store) ActiveCodexWaits(ctx context.Context) ([]CodexWait, error) {
	rows, err := s.db.QueryContext(ctx, waitsSelect+" WHERE state IN ('waiting','queued') ORDER BY detected_at,run_id")
	if err != nil {
		return nil, err
	}
	return readWaits(rows)
}

type CodexSchedule struct {
	Profile, ObservedAt, Error string
	Next                       time.Time
	Failures                   int
}

type CodexUsage struct {
	Profile, ObservedAt string
	Bucket              codex.Bucket
}

func (s *Store) CodexSchedules(ctx context.Context) (map[string]CodexSchedule, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT profile,next_check,failures,coalesce(observed_at,''),error FROM codex_profiles`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make(map[string]CodexSchedule)
	for rows.Next() {
		var p CodexSchedule
		var next string
		if err := rows.Scan(&p.Profile, &next, &p.Failures, &p.ObservedAt, &p.Error); err != nil {
			return nil, err
		}
		p.Next, err = time.Parse(time.RFC3339Nano, next)
		if err != nil {
			return nil, err
		}
		result[p.Profile] = p
	}
	return result, rows.Err()
}

func (s *Store) CodexUsage(ctx context.Context) ([]CodexUsage, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT profile,observed_at,payload FROM codex_usage ORDER BY profile,limit_id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var usage []CodexUsage
	for rows.Next() {
		var item CodexUsage
		var data string
		if err := rows.Scan(&item.Profile, &item.ObservedAt, &data); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(data), &item.Bucket); err != nil {
			return nil, err
		}
		usage = append(usage, item)
	}
	return usage, rows.Err()
}

func (s *Store) SaveCodexProbe(ctx context.Context, profile string, usage codex.Usage, started, finished time.Time, probeErr error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	failures := 0
	reason := ""
	var observed any
	var reset time.Time
	if probeErr != nil {
		reason = probeErr.Error()
		err := tx.QueryRowContext(ctx, "SELECT failures FROM codex_profiles WHERE profile=?", profile).Scan(&failures)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		failures++
	} else {
		observed = timestamp(started)
		for id, bucket := range usage.Buckets {
			data, err := json.Marshal(bucket)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO codex_profiles(profile,next_check) VALUES(?,?) ON CONFLICT DO NOTHING`,
				profile, timestamp(finished)); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO codex_usage(profile,limit_id,payload,observed_at) VALUES(?,?,?,?)
				ON CONFLICT(profile,limit_id) DO UPDATE SET payload=excluded.payload,observed_at=excluded.observed_at
				WHERE observed_at<excluded.observed_at`, profile, id, string(data), observed); err != nil {
				return err
			}
		}
		// Expired or absent buckets are shown with their previous observation time.
		// The coordinator uses only this response for resumption.
		rows, err := tx.QueryContext(ctx, `SELECT limit_json FROM codex_waits WHERE profile=? AND state='waiting'`, profile)
		if err != nil {
			return err
		}
		for rows.Next() {
			var data string
			if err := rows.Scan(&data); err != nil {
				rows.Close()
				return err
			}
			var limit codex.Limit
			if err := json.Unmarshal([]byte(data), &limit); err != nil {
				rows.Close()
				return err
			}
			if limit.ResetAt.After(finished) && (reset.IsZero() || limit.ResetAt.Before(reset)) {
				reset = limit.ResetAt
			}
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return err
		}
	}
	next := codex.NextCheck(finished, failures, reset)
	if _, err := tx.ExecContext(ctx, `INSERT INTO codex_profiles(profile,next_check,failures,observed_at,error)
		VALUES(?,?,?,?,?) ON CONFLICT(profile) DO UPDATE SET next_check=excluded.next_check,failures=excluded.failures,
		observed_at=coalesce(excluded.observed_at,observed_at),error=excluded.error
		WHERE excluded.observed_at IS NULL OR observed_at IS NULL OR excluded.observed_at>=observed_at`, profile, timestamp(next), failures, observed, reason); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) QueueCodexResume(ctx context.Context, w CodexWait, revision string, maximum int, profile string, usage codex.Usage, observed time.Time) (bool, error) {
	if profile != w.Profile || !observed.After(w.Detected) || !codex.Recovered(usage, w.Limit) || w.Attempt >= min(w.Maximum, maximum) {
		return false, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var active, state, recent string
	if err := tx.QueryRowContext(ctx, "SELECT revision FROM active_config WHERE singleton=1").Scan(&active); err != nil {
		return false, err
	}
	if active != revision {
		return false, ErrStalePoll
	}
	if err := tx.QueryRowContext(ctx, `SELECT w.state,coalesce(p.observed_at,'') FROM codex_waits w
		LEFT JOIN codex_profiles p ON p.profile=w.profile AND p.error='' WHERE w.run_id=?`, w.RunID).Scan(&state, &recent); err != nil {
		return false, err
	}
	if state != "waiting" || recent != timestamp(observed) {
		return false, nil
	}
	id, now := rand.Text(), timestamp(time.Now())
	if _, err := tx.ExecContext(ctx, `INSERT INTO launch_requests(id,repository_id,target_node_id,target_kind,target_number,config_revision,
		workflow_id,trigger_kind,requested_at,reason,resume_root,resume_attempt,origin_run_id,checkpoint_id,resume_revision,resume_profile,resume_path)
		VALUES(?,?,?,?,?,?,?,'codex_resume',?,'Codex usage recovered',?,?,?,?,?,?,?)`,
		id, w.Repository, w.Target, w.Kind, w.Number, revision, w.Workflow, now, w.Root, w.Attempt+1, w.RunID, w.Checkpoint, w.Revision, w.Profile, w.Path); err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE codex_waits SET state='queued',resume_request_id=? WHERE run_id=?", id, w.RunID); err != nil {
		return false, err
	}
	if err := audit(ctx, tx, "codex_resume", w.Repository, w.Target, w.RunID, revision, id, now); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

func (s *Store) CodexWaitTransition(ctx context.Context, run, state, reason string) error {
	if state != "attention" && state != "dismissed" {
		return errors.New("invalid Codex wait transition")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var repo, target, request string
	err = tx.QueryRowContext(ctx, `UPDATE codex_waits SET state=?,reason=? WHERE run_id=?
		AND state IN ('waiting','queued','attention')
		RETURNING repository_id,target_node_id,coalesce(resume_request_id,'')`, state, reason, run).Scan(&repo, &target, &request)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("no active Codex wait for run %s: %w", run, ErrNotClaimed)
	}
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE launch_requests SET state='cancelled',last_error=? WHERE id=? AND state='queued'`, reason, request); err != nil {
		return err
	}
	if err := audit(ctx, tx, "codex_"+state, repo, target, run, "", reason, timestamp(time.Now())); err != nil {
		return err
	}
	if state == "dismissed" {
		if err := wake(ctx, tx, repo); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func CurrentResumeWorkflow(snapshot *config.Snapshot, w CodexWait) (config.Workflow, string) {
	for _, repo := range snapshot.Config.Repositories {
		if repo.ID != w.Repository {
			continue
		}
		workflow, ok := repo.Workflows[w.Workflow]
		if !repo.Enabled || !ok || !workflow.CodexAutoResume {
			return config.Workflow{}, "repository or automatic resume is disabled"
		}
		if workflow.Path != w.Path || workflow.CodexProfile != w.Profile {
			return config.Workflow{}, "workflow path or Codex profile changed"
		}
		if workflow.CodexResumeMaxAttempts == nil || w.Attempt >= min(w.Maximum, *workflow.CodexResumeMaxAttempts) {
			return config.Workflow{}, "automatic resume attempt limit reached"
		}
		return workflow, ""
	}
	return config.Workflow{}, "repository is no longer registered"
}
