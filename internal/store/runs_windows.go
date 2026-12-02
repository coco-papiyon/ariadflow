package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

type Completion struct {
	ExitCode                                 *int
	ResultJSON, Failure                      string
	Interrupted, TimedOut, NeedsConfirmation bool
	Cancelled                                bool
	Effects                                  *EffectPlan
	CodexWait                                *WaitPlan
	ResumeAttention                          string
}

func (s *Store) PrepareRun(ctx context.Context, id string, epoch int64, sha, logPath string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := verifyEpoch(ctx, tx, epoch); err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `UPDATE runs SET workflow_revision=?, log_path=?
		WHERE id=? AND state='running' AND stop_requested=0`, sha, logPath, id)
	if err != nil {
		return err
	}
	if err := requireChange(result); err != nil {
		return err
	}
	return tx.Commit()
}

// ReleaseBeforeLaunch returns the original request to the queue. It is only
// used before a Conductor process has been created.
func (s *Store) ReleaseBeforeLaunch(ctx context.Context, id, reason string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var request, repo, target, revision string
	var stop bool
	err = tx.QueryRowContext(ctx, `SELECT request_id,repository_id,target_node_id,config_revision,stop_requested
		FROM runs WHERE id=? AND state='running'`, id).Scan(&request, &repo, &target, &revision, &stop)
	if err != nil {
		return err
	}
	if stop {
		return ErrNotClaimed
	}
	for _, statement := range []string{
		"DELETE FROM workflow_locks WHERE owner=?",
		"UPDATE operations SET run_id=NULL WHERE run_id=?",
		"DELETE FROM runs WHERE id=?",
	} {
		if _, err := tx.ExecContext(ctx, statement, id); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE launch_requests SET state='queued',last_error=?,retry_at=? WHERE id=?`,
		reason, timestamp(time.Now().Add(time.Minute)), request); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE codex_waits SET state='queued' WHERE resume_request_id=? AND state='resumed'", request); err != nil {
		return err
	}
	if err := audit(ctx, tx, "defer", repo, target, "", revision, request+": "+reason, timestamp(time.Now())); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) FinishRun(ctx context.Context, id string, result Completion, requestPoll bool) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var repo, target, revision string
	if err := tx.QueryRowContext(ctx, `SELECT repository_id,target_node_id,config_revision FROM runs WHERE id=?`, id).
		Scan(&repo, &target, &revision); err != nil {
		return err
	}
	now, state := timestamp(time.Now()), "finished"
	if result.Interrupted {
		state = "interrupted"
	}
	updated, err := tx.ExecContext(ctx, `UPDATE runs SET state=?,needs_confirmation=?,ended_at=?,exit_code=?,
		timed_out=?,failure_reason=nullif(?,''),result_json=nullif(?,'') WHERE id=? AND state='running'`,
		state, result.NeedsConfirmation, now, result.ExitCode, result.TimedOut, result.Failure, result.ResultJSON, id)
	if err != nil {
		return err
	}
	if err := requireChange(updated); err != nil {
		return err
	}
	if result.Cancelled {
		if _, err := tx.ExecContext(ctx, `UPDATE launch_requests SET state='cancelled',last_error=?
			WHERE id=(SELECT request_id FROM runs WHERE id=?)`, result.Failure, id); err != nil {
			return err
		}
	}
	if result.CodexWait != nil {
		if err := createWait(ctx, tx, id, repo, target, *result.CodexWait); err != nil {
			return err
		}
	}
	if result.ResumeAttention != "" {
		if _, err := tx.ExecContext(ctx, `UPDATE codex_waits SET state='attention',reason=? WHERE state='resumed'
			AND resume_request_id=(SELECT request_id FROM runs WHERE id=?)`, result.ResumeAttention, id); err != nil {
			return err
		}
		if err := audit(ctx, tx, "codex_attention", repo, target, id, revision, result.ResumeAttention, now); err != nil {
			return err
		}
	}
	if !result.NeedsConfirmation {
		if _, err := tx.ExecContext(ctx, "DELETE FROM workflow_locks WHERE owner=?", id); err != nil {
			return err
		}
	}
	if err := audit(ctx, tx, state, repo, target, id, revision, result.Failure, now); err != nil {
		return err
	}
	if result.Effects != nil {
		if err := createEffects(ctx, tx, *result.Effects, repo, target, revision, id, "result", now); err != nil {
			return err
		}
	} else if requestPoll {
		if err := wake(ctx, tx, repo); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) RecoverRuns(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := timestamp(time.Now())
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO operations(id,kind,repository_id,target_node_id,run_id,config_revision,occurred_at,details)
		SELECT lower(hex(randomblob(16))), 'interrupted', repository_id,target_node_id,id,config_revision,?,
		       '{"detail":"Poller restarted with an unfinished run"}'
		FROM runs WHERE state='running'`, now); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE runs SET state='interrupted',needs_confirmation=1,ended_at=?,
		failure_reason='Poller restarted with an unfinished run' WHERE state='running'`, now); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) CancelRequest(ctx context.Context, q Request, reason string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if q.Epoch != 0 {
		if err := verifyEpoch(ctx, tx, q.Epoch); err != nil {
			return err
		}
	}
	var repo, target, rev string
	err = tx.QueryRowContext(ctx, `UPDATE launch_requests SET state='cancelled',last_error=?,retry_at=NULL
		WHERE id=? AND state='queued' RETURNING repository_id,target_node_id,config_revision`, reason, q.ID).Scan(&repo, &target, &rev)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotClaimed
	}
	if err != nil {
		return err
	}
	if err := audit(ctx, tx, "cancel", repo, target, "", rev, reason, timestamp(time.Now())); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE codex_waits SET state='attention',reason=? WHERE resume_request_id=? AND state='queued'", reason, q.ID); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) ChangeRun(ctx context.Context, id, action string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var statement string
	switch action {
	case "stop":
		statement = "UPDATE runs SET stop_requested=1 WHERE id=? AND state='running'"
	case "resolve":
		statement = "UPDATE runs SET needs_confirmation=0 WHERE id=? AND state<>'running' AND needs_confirmation=1"
	default:
		return errors.New("unknown run action")
	}
	var repo, target, rev string
	err = tx.QueryRowContext(ctx, statement+" RETURNING repository_id,target_node_id,config_revision", id).
		Scan(&repo, &target, &rev)
	if errors.Is(err, sql.ErrNoRows) {
		return errors.New("run is not in a state that accepts this action")
	}
	if err != nil {
		return err
	}
	if action == "resolve" {
		if _, err := tx.ExecContext(ctx, "DELETE FROM workflow_locks WHERE owner=?", id); err != nil {
			return err
		}
	}
	if err := audit(ctx, tx, action, repo, target, id, rev, action, timestamp(time.Now())); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) Running(ctx context.Context) (map[string]bool, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT id, stop_requested FROM runs WHERE state='running'")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	runs := make(map[string]bool)
	for rows.Next() {
		var id string
		var stop bool
		if err := rows.Scan(&id, &stop); err != nil {
			return nil, err
		}
		runs[id] = stop
	}
	return runs, rows.Err()
}

type QueueEntry struct {
	RequestID, Repository, Target, TargetKind, Workflow, Trigger, RequestState, RequestError string
	RunID, RunState, Failure, Revision, LogPath, Result, RequestedAt, StartedAt, EndedAt     string
	TargetNumber                                                                             int
	ExitCode                                                                                 *int64
	NeedsConfirmation, StopRequested, TimedOut                                               bool
	Rule, Reason, ConfigRevision, DetectedAt                                                 string
	CodexState                                                                               string
	EffectsAttention                                                                         bool
}

type QueueFilter struct {
	ID, Repository, Target, Status string
	Offset                         int
}

func (s *Store) QueueEntries(ctx context.Context, id string) ([]QueueEntry, error) {
	return s.QueueHistory(ctx, QueueFilter{ID: id})
}

func (s *Store) QueueHistory(ctx context.Context, filter QueueFilter) ([]QueueEntry, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT q.id,q.repository_id,q.target_node_id,q.target_kind,coalesce(q.target_number,s.number,0),
		       q.workflow_id,q.trigger_kind,q.state,coalesce(q.last_error,''),
		       coalesce(r.id,''),coalesce(r.state,''),coalesce(r.failure_reason,''),coalesce(r.workflow_revision,''),
		       coalesce(r.log_path,''),coalesce(r.result_json,''),q.requested_at,coalesce(r.started_at,''),
		       coalesce(r.ended_at,''),r.exit_code,coalesce(r.needs_confirmation,0),coalesce(r.stop_requested,0),
		       coalesce(r.timed_out,0),coalesce(q.rule_id,''),q.reason,q.config_revision,coalesce(q.detected_at,''),
		       coalesce(c.state,''),exists(SELECT 1 FROM effect_batches b WHERE b.run_id=r.id AND b.state='attention')
		FROM launch_requests q LEFT JOIN runs r ON r.request_id=q.id
		LEFT JOIN snapshots s ON s.repository_id=q.repository_id AND s.node_id=q.target_node_id
		LEFT JOIN codex_waits c ON c.run_id=r.id
		WHERE (?1='' OR q.id=?1 OR r.id=?1) AND (?2='' OR q.repository_id=?2) AND (?3='' OR q.target_node_id=?3)
		  AND (?4='' OR ?4=CASE WHEN coalesce(r.needs_confirmation,0)=1 OR c.state='attention'
		    OR exists(SELECT 1 FROM effect_batches b WHERE b.run_id=r.id AND b.state='attention') THEN 'attention'
		    WHEN c.state='waiting' THEN 'waiting'
		    WHEN r.state IS NOT NULL THEN r.state ELSE q.state END)
		ORDER BY q.requested_at DESC,q.id DESC LIMIT 100 OFFSET ?5`, filter.ID, filter.Repository, filter.Target, filter.Status, filter.Offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	entries := make([]QueueEntry, 0)
	for rows.Next() {
		var e QueueEntry
		if err := rows.Scan(&e.RequestID, &e.Repository, &e.Target, &e.TargetKind, &e.TargetNumber, &e.Workflow, &e.Trigger, &e.RequestState, &e.RequestError,
			&e.RunID, &e.RunState, &e.Failure, &e.Revision, &e.LogPath, &e.Result, &e.RequestedAt, &e.StartedAt, &e.EndedAt,
			&e.ExitCode, &e.NeedsConfirmation, &e.StopRequested, &e.TimedOut, &e.Rule, &e.Reason, &e.ConfigRevision, &e.DetectedAt,
			&e.CodexState, &e.EffectsAttention); err != nil {
			return nil, err
		}
		entries = append(entries, e)
	}
	return entries, rows.Err()
}
