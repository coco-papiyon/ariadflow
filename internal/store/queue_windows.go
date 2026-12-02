package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/coco-papiyon/ariadflow/internal/monitor"
)

type Request struct {
	ID, Repository, TargetID, TargetKind, Workflow, Trigger, Rule, Requested, Detected string
	Number                                                                             int
	Epoch                                                                              int64
	OriginRun, Checkpoint, ResumeRevision, ResumeProfile, ResumePath, ResumeScope      string
	ResumeAttempt                                                                      int
}

var ErrNotClaimed = errors.New("request is no longer available for execution")
var ErrJobLocked = errors.New("the corresponding Issue or PR has an active or unconfirmed workflow")

func (s *Store) Enqueue(ctx context.Context, id, repository, workflow, revision string, target monitor.Target) (string, error) {
	if id == "" {
		id = rand.Text()
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	var old Request
	err = tx.QueryRowContext(ctx, `SELECT repository_id, target_node_id, target_kind, workflow_id, trigger_kind
		FROM launch_requests WHERE id = ?`, id).Scan(&old.Repository, &old.TargetID, &old.TargetKind, &old.Workflow, &old.Trigger)
	if err == nil {
		if old.Repository == repository && old.TargetID == target.ID && old.TargetKind == target.Kind &&
			old.Workflow == workflow && old.Trigger == "manual" {
			return id, nil
		}
		return "", errors.New("request ID already belongs to a different launch request")
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	var current string
	if err := tx.QueryRowContext(ctx, "SELECT revision FROM active_config WHERE singleton = 1").Scan(&current); err != nil {
		return "", err
	}
	if current != revision {
		return "", ErrStalePoll
	}
	now := timestamp(time.Now())
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO launch_requests(id,repository_id,target_node_id,target_kind,target_number,config_revision,
		                            workflow_id,trigger_kind,requested_at,reason)
		VALUES (?,?,?,?,?,?,?,'manual',?,'manual request')`, id, repository, target.ID, target.Kind, target.Number, revision, workflow, now); err != nil {
		return "", err
	}
	if err := audit(ctx, tx, "enqueue", repository, target.ID, "", revision, id, now); err != nil {
		return "", err
	}
	if err := wake(ctx, tx, repository); err != nil {
		return "", err
	}
	return id, tx.Commit()
}

func (s *Store) Pending(ctx context.Context, revision string) ([]Request, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT q.id,q.repository_id,q.target_node_id,q.target_kind,coalesce(q.target_number,s.number,0),
		       q.workflow_id,q.trigger_kind,coalesce(q.rule_id,''),q.requested_at,coalesce(q.detected_at,''),a.epoch,
		       coalesce(q.origin_run_id,''),coalesce(q.checkpoint_id,''),coalesce(q.resume_revision,''),
		       coalesce(q.resume_profile,''),coalesce(q.resume_path,''),coalesce(w.scope_node_id,''),coalesce(q.resume_attempt,0)
		FROM launch_requests q JOIN active_config a ON a.singleton=1 AND a.revision=?
		LEFT JOIN snapshots s ON s.repository_id=q.repository_id AND s.node_id=q.target_node_id
		LEFT JOIN codex_waits w ON w.run_id=q.origin_run_id
		WHERE q.state='queued' AND (q.retry_at IS NULL OR q.retry_at <= ?)
		  AND NOT EXISTS (SELECT 1 FROM held_effect_targets h WHERE h.repository_id=q.repository_id AND h.target_node_id=q.target_node_id)
		  AND NOT EXISTS (SELECT 1 FROM codex_waits c WHERE c.repository_id=q.repository_id
		    AND q.target_node_id IN (c.target_node_id,c.scope_node_id)
		    AND c.state IN ('waiting','queued','attention') AND q.id<>coalesce(c.resume_request_id,''))
		  AND NOT EXISTS (
		    SELECT 1 FROM runs r WHERE r.repository_id=q.repository_id AND r.target_node_id=q.target_node_id
		      AND (r.state='running' OR r.needs_confirmation=1)
		  ) AND (q.trigger_kind='codex_resume' OR NOT EXISTS (
		    SELECT 1 FROM launch_requests earlier WHERE earlier.repository_id=q.repository_id
		      AND earlier.target_node_id=q.target_node_id AND earlier.state='queued'
		      AND (earlier.requested_at,earlier.id) < (q.requested_at,q.id)
		  ))
		ORDER BY q.requested_at,q.id LIMIT 100`, revision, timestamp(time.Now()))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var requests []Request
	for rows.Next() {
		var item Request
		if err := rows.Scan(&item.ID, &item.Repository, &item.TargetID, &item.TargetKind, &item.Number,
			&item.Workflow, &item.Trigger, &item.Rule, &item.Requested, &item.Detected, &item.Epoch,
			&item.OriginRun, &item.Checkpoint, &item.ResumeRevision, &item.ResumeProfile, &item.ResumePath, &item.ResumeScope, &item.ResumeAttempt); err != nil {
			return nil, err
		}
		requests = append(requests, item)
	}
	return requests, rows.Err()
}

func (s *Store) DeferRequest(ctx context.Context, q Request, delay time.Duration, reason string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE launch_requests SET last_error=?, retry_at=?
		WHERE id=? AND state='queued' AND ?=(SELECT epoch FROM active_config WHERE singleton=1)`,
		reason, timestamp(time.Now().Add(delay)), q.ID, q.Epoch)
	return err
}

func (s *Store) Claim(ctx context.Context, q Request, revision, lockTarget string, parallel int) (string, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	if err := verifyEpoch(ctx, tx, q.Epoch); err != nil {
		return "", err
	}
	var locked int
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM workflow_locks WHERE repository_id=? AND target_node_id=?)
		OR EXISTS(SELECT 1 FROM runs WHERE repository_id=? AND target_node_id=? AND (state='running' OR needs_confirmation=1))
		OR EXISTS(SELECT 1 FROM held_effect_targets WHERE repository_id=? AND target_node_id IN (?,?))
		OR EXISTS(SELECT 1 FROM codex_waits c WHERE c.repository_id=? AND c.state IN ('waiting','queued','attention')
		  AND (c.target_node_id IN (?,?) OR c.scope_node_id IN (?,?)) AND coalesce(c.resume_request_id,'')<>?)`,
		q.Repository, lockTarget, q.Repository, q.TargetID, q.Repository, q.TargetID, lockTarget,
		q.Repository, q.TargetID, lockTarget, q.TargetID, lockTarget, q.ID).Scan(&locked); err != nil {
		return "", err
	}
	if locked != 0 {
		return "", ErrJobLocked
	}
	result, err := tx.ExecContext(ctx, `UPDATE launch_requests SET state='started', last_error=NULL, retry_at=NULL
		WHERE id=? AND state='queued' AND (SELECT count(*) FROM runs WHERE state='running') < ?
		  AND (trigger_kind='codex_resume' OR NOT EXISTS (SELECT 1 FROM launch_requests earlier
		    WHERE earlier.repository_id=launch_requests.repository_id AND earlier.target_node_id=launch_requests.target_node_id
		      AND earlier.state='queued' AND (earlier.requested_at,earlier.id) < (launch_requests.requested_at,launch_requests.id)))`, q.ID, parallel)
	if err != nil {
		return "", err
	}
	if err := requireChange(result); err != nil {
		return "", err
	}
	id, now := rand.Text(), timestamp(time.Now())
	if _, err := tx.ExecContext(ctx, `INSERT INTO runs(id,request_id,repository_id,target_node_id,config_revision,state,started_at)
		VALUES (?,?,?,?,?,'running',?)`, id, q.ID, q.Repository, q.TargetID, revision, now); err != nil {
		return "", err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO workflow_locks(repository_id,target_node_id,owner) VALUES (?,?,?)",
		q.Repository, lockTarget, id); err != nil {
		return "", err
	}
	if err := audit(ctx, tx, "claim", q.Repository, q.TargetID, id, revision, q.ID, now); err != nil {
		return "", err
	}
	if q.Trigger == "codex_resume" {
		changed, err := tx.ExecContext(ctx, `UPDATE codex_waits SET state='resumed' WHERE run_id=? AND resume_request_id=? AND state='queued'`,
			q.OriginRun, q.ID)
		if err != nil {
			return "", err
		}
		if err := requireChange(changed); err != nil {
			return "", err
		}
	}
	return id, tx.Commit()
}

func requireChange(result sql.Result) error {
	n, err := result.RowsAffected()
	if err == nil && n != 1 {
		return ErrNotClaimed
	}
	return err
}

func audit(ctx context.Context, tx *sql.Tx, kind, repo, target, run, revision, detail, now string) error {
	body, err := json.Marshal(map[string]string{"detail": detail})
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO operations(id,kind,repository_id,target_node_id,run_id,config_revision,occurred_at,details)
		VALUES (?,?,?,?,nullif(?,''),nullif(?,''),?,?)`, rand.Text(), kind, repo, target, run, revision, now, string(body))
	return err
}

func wake(ctx context.Context, tx *sql.Tx, repository string) error {
	_, err := tx.ExecContext(ctx, "INSERT INTO poll_wakeups VALUES (?) ON CONFLICT DO NOTHING", repository)
	return err
}

func (s *Store) DrainWakeups(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, "DELETE FROM poll_wakeups RETURNING repository_id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var repos []string
	for rows.Next() {
		var repo string
		if err := rows.Scan(&repo); err != nil {
			return nil, err
		}
		repos = append(repos, repo)
	}
	return repos, rows.Err()
}
