package poller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coco-papiyon/ariadflow/internal/config"
	"github.com/coco-papiyon/ariadflow/internal/github"
	"github.com/coco-papiyon/ariadflow/internal/monitor"
	"github.com/coco-papiyon/ariadflow/internal/runner"
	"github.com/coco-papiyon/ariadflow/internal/store"
)

type targetSource interface {
	Lookup(context.Context, config.Repository, string, int, *config.Rule) (monitor.Target, monitor.Match, error)
	LockTarget(context.Context, config.Repository, monitor.Target) (string, error)
}

type task struct {
	cancel context.CancelFunc
	runID  atomic.Pointer[string]
}

type Execution struct {
	RequestID, RunID string
	Err              error
}

// Dispatcher and its event loop have the same owner as Monitor.
type Dispatcher struct {
	ctx           context.Context
	cancel        context.CancelFunc
	store         *store.Store
	source        targetSource
	prepare       func(context.Context, string, string, config.Repository, config.Workflow) (runner.Prepared, error)
	prepareResume func(context.Context, string, string, config.Repository, config.Workflow, string) (runner.Prepared, error)
	run           func(context.Context, runner.Prepared, runner.Input) runner.Result
	tasks         map[string]*task
	done          chan Execution
	work          sync.WaitGroup
	nextPrune     time.Time
}

func (s *Session) StartDispatcher(ctx context.Context) (*Dispatcher, error) {
	if err := s.store.RecoverRuns(ctx); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	return &Dispatcher{ctx: ctx, cancel: cancel, store: s.store, source: github.New(), prepare: runner.Prepare, prepareResume: runner.PrepareResume, run: runner.Run,
		tasks: make(map[string]*task), done: make(chan Execution)}, nil
}

func (d *Dispatcher) Close() {
	d.cancel()
	d.work.Wait()
}

func (d *Dispatcher) Results() <-chan Execution { return d.done }

func (d *Dispatcher) Finish(result Execution) {
	delete(d.tasks, result.RequestID)
}

func (d *Dispatcher) Step(snapshot *config.Snapshot) error {
	runs, err := d.store.Running(d.ctx)
	if err != nil {
		return err
	}
	for _, item := range d.tasks {
		if id := item.runID.Load(); id != nil && runs[*id] {
			item.cancel()
		}
	}
	if now := time.Now(); !now.Before(d.nextPrune) {
		runner.PruneLogs(snapshot.Config.DataDir, now, runs)
		d.nextPrune = now.Add(time.Hour)
	}
	if len(d.tasks) >= snapshot.Config.ParallelRuns {
		return nil
	}
	pending, err := d.store.Pending(d.ctx, snapshot.Revision)
	if err != nil {
		return err
	}
	for _, q := range pending {
		if d.tasks[q.ID] != nil {
			continue
		}
		ctx, cancel := context.WithTimeout(d.ctx, snapshot.Config.RunTimeout)
		item := &task{cancel: cancel}
		d.tasks[q.ID] = item
		d.work.Go(func() {
			defer cancel()
			result := d.execute(ctx, snapshot, q, item)
			select {
			case d.done <- result:
			case <-d.ctx.Done():
			}
		})
		if len(d.tasks) >= snapshot.Config.ParallelRuns {
			break
		}
	}
	return nil
}

func repository(snapshot *config.Snapshot, id string) (config.Repository, bool) {
	for _, repo := range snapshot.Config.Repositories {
		if repo.ID == id {
			return repo, true
		}
	}
	return config.Repository{}, false
}

func activeRule(repo config.Repository, q store.Request) *config.Rule {
	for _, rule := range repo.Rules {
		if rule.ID == q.Rule && rule.Enabled && rule.Target == q.TargetKind && rule.Trigger == q.Trigger && rule.Workflow == q.Workflow {
			return &rule
		}
	}
	return nil
}

func (d *Dispatcher) execute(ctx context.Context, snapshot *config.Snapshot, q store.Request, item *task) (event Execution) {
	event.RequestID = q.ID
	repo, registered := repository(snapshot, q.Repository)
	workflow, available := repo.Workflows[q.Workflow]
	resume := q.Trigger == "codex_resume"
	if resume && (!registered || !repo.Enabled || !available || !workflow.CodexAutoResume ||
		workflow.Path != q.ResumePath || workflow.CodexProfile != q.ResumeProfile || q.OriginRun == "" || q.Number == 0) {
		event.Err = d.store.CancelRequest(ctx, q, "saved Codex resume no longer matches the registered workflow")
		return event
	}
	if resume && (workflow.CodexResumeMaxAttempts == nil || q.ResumeAttempt > *workflow.CodexResumeMaxAttempts) {
		event.Err = d.store.CancelRequest(ctx, q, "automatic Codex resume attempt limit reached")
		return event
	}
	var rule *config.Rule
	if q.Trigger == config.OnMatch || q.Trigger == config.OnCreate {
		rule = activeRule(repo, q)
		if !repo.Enabled || rule == nil {
			event.Err = d.store.CancelRequest(ctx, q, "automatic rule or repository is disabled or changed")
			return event
		}
	}
	if !registered || !available {
		event.Err = d.store.CancelRequest(ctx, q, "workflow is no longer registered")
		return event
	}
	if q.Trigger != "manual" && !resume && rule == nil {
		event.Err = d.store.DeferRequest(ctx, q, time.Minute, "this request type cannot be started")
		return event
	}
	if q.Number == 0 {
		event.Err = d.store.DeferRequest(ctx, q, time.Minute, "target number is unknown")
		return event
	}
	target, match, err := d.source.Lookup(ctx, repo, q.TargetKind, q.Number, rule)
	if resume && targetMissing(err) {
		event.Err = d.store.CancelRequest(ctx, q, "GitHub target is no longer available")
		return event
	}
	if err != nil || (rule != nil && match == monitor.Unknown) {
		event.Err = d.deferLookup(q, err)
		return event
	}
	if target.ID != q.TargetID || (rule != nil && match == monitor.NoMatch) {
		event.Err = d.store.CancelRequest(ctx, q, "GitHub target changed or the conditions no longer match")
		return event
	}
	scope, err := d.source.LockTarget(ctx, repo, target)
	if err != nil || scope == "" {
		event.Err = d.deferLookup(q, err)
		return event
	}
	if resume && scope != q.ResumeScope {
		event.Err = d.store.CancelRequest(ctx, q, "the corresponding Issue changed before Codex resume")
		return event
	}
	id, err := d.store.Claim(ctx, q, snapshot.Revision, scope, snapshot.Config.ParallelRuns)
	switch {
	case errors.Is(err, store.ErrJobLocked):
		event.Err = d.store.DeferRequest(ctx, q, 5*time.Second, err.Error())
		return event
	case errors.Is(err, store.ErrStalePoll), errors.Is(err, store.ErrNotClaimed):
		return event
	case err != nil:
		event.Err = err
		return event
	}
	event.RunID = id
	item.runID.Store(&id)
	result, cancelled, retry := d.launch(ctx, snapshot, q, repo, workflow, rule, id, scope)
	finishCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if retry && ctx.Err() == nil {
		if err := d.store.ReleaseBeforeLaunch(finishCtx, id, result.Failure); err == nil {
			event.RunID = ""
			return event
		} else if !errors.Is(err, store.ErrNotClaimed) {
			event.Err = err
			return event
		}
		result = runner.Result{Failure: "stopped before launch", Interrupted: true}
	}
	if resume && result.ResultJSON == "" && result.Failure != "" && !result.NeedsConfirmation && result.ResumeAttention == "" {
		result.ResumeAttention = result.Failure
	}
	var outcome runner.WorkflowResult
	_ = json.Unmarshal([]byte(result.ResultJSON), &outcome)
	wait := codexWaitPlan(snapshot.Config.DataDir, id, q, workflow, result, outcome)
	if resume && outcome.Code == "checkpoint_changed" {
		result.ResumeAttention = "the saved workflow checkpoint changed"
		if outcome.Message != nil && *outcome.Message != "" {
			result.ResumeAttention = *outcome.Message
		}
	}
	effects := resultEffects(repo, workflow, q, rule, id, result.ResultJSON)
	requestPoll := result.ResultJSON != "" && effects == nil && wait == nil && result.ResumeAttention == ""
	event.Err = d.store.FinishRun(finishCtx, id, store.Completion{
		ExitCode: result.ExitCode, ResultJSON: result.ResultJSON, Failure: result.Failure, Interrupted: result.Interrupted,
		TimedOut: result.TimedOut, NeedsConfirmation: result.NeedsConfirmation, Cancelled: cancelled, Effects: effects,
		CodexWait: wait, ResumeAttention: result.ResumeAttention,
	}, requestPoll)
	return event
}

func targetMissing(err error) bool {
	var api *github.APIError
	return errors.As(err, &api) && (api.Status == 404 || api.Status == 410)
}

func codexWaitPlan(dataDir, id string, q store.Request, workflow config.Workflow, result runner.Result, outcome runner.WorkflowResult) *store.WaitPlan {
	if outcome.Outcome != "waiting" || outcome.Code != "codex_usage_limit" {
		return nil
	}
	w := &store.WaitPlan{Number: q.Number, Path: workflow.Path, Revision: result.WorkflowRevision,
		Profile: workflow.CodexProfile, Detected: time.Now()}
	if workflow.CodexResumeMaxAttempts != nil {
		w.Maximum = *workflow.CodexResumeMaxAttempts
	}
	if outcome.CodexResume != nil {
		w.Limit, w.Checkpoint = outcome.CodexResume.Limit, outcome.CodexResume.CheckpointID
	}
	switch {
	case !workflow.CodexAutoResume:
		w.Attention = "automatic Codex resume is disabled"
	case w.Profile == "" || w.Revision == "" || w.Limit.ID == "" || w.Limit.ResetAt.IsZero() || w.Limit.Windows < 1 || w.Limit.Windows > 3:
		w.Attention = "the saved Codex resume metadata is incomplete"
	default:
		if _, err := runner.Checkpoint(dataDir, id, w.Checkpoint); err != nil {
			w.Attention = err.Error()
		}
	}
	return w
}

func (d *Dispatcher) deferLookup(q store.Request, cause error) error {
	if d.ctx.Err() != nil {
		return nil
	}
	delay, reason := time.Minute, "GitHub conditions are still unknown"
	if cause != nil {
		reason = cause.Error()
	}
	var rate *github.APIError
	if errors.As(cause, &rate) {
		delay = max(delay, time.Until(rate.Retry))
	}
	ctx, cancel := context.WithTimeout(d.ctx, 5*time.Second)
	defer cancel()
	return d.store.DeferRequest(ctx, q, delay, reason)
}

func (d *Dispatcher) launch(ctx context.Context, snapshot *config.Snapshot, q store.Request, repo config.Repository,
	workflow config.Workflow, rule *config.Rule, id, scope string) (result runner.Result, cancelled, retry bool) {
	resume := q.Trigger == "codex_resume"
	var prepared runner.Prepared
	var checkpoint string
	var err error
	if resume {
		checkpoint, err = runner.Checkpoint(snapshot.Config.DataDir, q.OriginRun, q.Checkpoint)
		if err != nil {
			return resumeFailure(err.Error()), false, false
		}
		prepared, err = d.prepareResume(ctx, snapshot.Config.DataDir, id, repo, workflow, q.ResumeRevision)
	} else {
		prepared, err = d.prepare(ctx, snapshot.Config.DataDir, id, repo, workflow)
	}
	if err != nil {
		if resume && ctx.Err() == nil {
			return resumeFailure(err.Error()), false, false
		}
		return preflightFailure(ctx, err.Error()), false, false
	}
	defer func() {
		if retry || cancelled {
			runner.DiscardWorktree(prepared, repo)
		}
	}()
	target, match, err := d.source.Lookup(ctx, repo, q.TargetKind, q.Number, rule)
	if err != nil {
		if resume && targetMissing(err) {
			return resumeFailure("GitHub target disappeared before Codex resume"), true, false
		}
		return preflightFailure(ctx, "could not refresh the GitHub target before launch"), false, ctx.Err() == nil
	}
	if target.ID != q.TargetID || (rule != nil && match == monitor.NoMatch) {
		if resume {
			return resumeFailure("GitHub target changed before Codex resume"), true, false
		}
		return runner.Result{Failure: "GitHub target or rule changed before launch"}, true, false
	}
	if rule != nil && match == monitor.Unknown {
		return runner.Result{Failure: "GitHub rule is unknown before launch"}, false, true
	}
	currentScope, err := d.source.LockTarget(ctx, repo, target)
	if resume && err == nil && currentScope != scope {
		return resumeFailure("the corresponding Issue changed before Codex resume"), true, false
	}
	if err != nil || currentScope != scope {
		return preflightFailure(ctx, "the corresponding Issue could not be confirmed before launch"), false, ctx.Err() == nil
	}
	if err := d.store.PrepareRun(ctx, id, q.Epoch, prepared.Revision, prepared.LogPath); err != nil {
		if errors.Is(err, store.ErrNotClaimed) {
			return runner.Result{Failure: "stopped before launch", Interrupted: true}, false, false
		}
		return preflightFailure(ctx, "run could not be authorized before launch"), false, ctx.Err() == nil
	}
	requested, err := time.Parse(time.RFC3339Nano, q.Requested)
	if err != nil {
		return runner.Result{Failure: "invalid saved request timestamp"}, false, false
	}
	trigger := runner.Trigger{Kind: q.Trigger, RuleID: q.Rule, RequestedAt: requested}
	trigger.OriginRunID, trigger.CheckpointID = q.OriginRun, q.Checkpoint
	if q.Detected != "" {
		detected, err := time.Parse(time.RFC3339Nano, q.Detected)
		if err != nil {
			return runner.Result{Failure: "invalid saved detection timestamp"}, false, false
		}
		trigger.DetectedAt = &detected
	}
	prepared.CodexAdapter, err = os.Executable()
	if err != nil {
		return preflightFailure(ctx, "the Codex adapter executable path is unavailable"), false, false
	}
	result = d.run(ctx, prepared, runner.Input{
		Version: 1, RunID: id, ConfigRevision: snapshot.Revision, WorkflowID: q.Workflow, WorkflowRevision: prepared.Revision,
		CodexProfile: workflow.CodexProfile, CodexAutoResume: workflow.CodexAutoResume, CheckpointPath: checkpoint,
		Repository: runner.Repository{ID: repo.ID, FullName: repo.GitHub},
		Target:     runner.TargetFrom(target), Trigger: trigger,
	})
	result.WorkflowRevision = prepared.Revision
	return result, false, false
}

func resumeFailure(reason string) runner.Result {
	return runner.Result{Failure: reason, ResumeAttention: reason}
}

func preflightFailure(ctx context.Context, reason string) runner.Result {
	if err := ctx.Err(); err != nil {
		return runner.Result{Failure: fmt.Sprintf("preflight: %v", err), Interrupted: true, TimedOut: errors.Is(err, context.DeadlineExceeded)}
	}
	return runner.Result{Failure: reason}
}

func (s *Session) PollWakeups(ctx context.Context) ([]string, error) {
	return s.store.DrainWakeups(ctx)
}
