package poller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	ctx       context.Context
	cancel    context.CancelFunc
	store     *store.Store
	source    targetSource
	prepare   func(context.Context, string, string, config.Repository, config.Workflow) (runner.Prepared, error)
	run       func(context.Context, runner.Prepared, runner.Input) runner.Result
	tasks     map[string]*task
	done      chan Execution
	work      sync.WaitGroup
	nextPrune time.Time
}

func (s *Session) StartDispatcher(ctx context.Context) (*Dispatcher, error) {
	if err := s.store.RecoverRuns(ctx); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	return &Dispatcher{ctx: ctx, cancel: cancel, store: s.store, source: github.New(), prepare: runner.Prepare, run: runner.Run,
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
	if q.Trigger != "manual" && rule == nil {
		event.Err = d.store.DeferRequest(ctx, q, time.Minute, "this request type cannot be started")
		return event
	}
	if q.Number == 0 {
		event.Err = d.store.DeferRequest(ctx, q, time.Minute, "target number is unknown")
		return event
	}
	target, match, err := d.source.Lookup(ctx, repo, q.TargetKind, q.Number, rule)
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
	requestPoll := result.ResultJSON != "" && !hasResultAction(workflow, result.ResultJSON)
	event.Err = d.store.FinishRun(finishCtx, id, store.Completion{
		ExitCode: result.ExitCode, ResultJSON: result.ResultJSON, Failure: result.Failure, Interrupted: result.Interrupted,
		TimedOut: result.TimedOut, NeedsConfirmation: result.NeedsConfirmation, Cancelled: cancelled,
	}, requestPoll)
	return event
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
	prepared, err := d.prepare(ctx, snapshot.Config.DataDir, id, repo, workflow)
	if err != nil {
		return preflightFailure(ctx, err.Error()), false, false
	}
	defer func() {
		if retry || cancelled {
			runner.DiscardWorktree(prepared, repo)
		}
	}()
	target, match, err := d.source.Lookup(ctx, repo, q.TargetKind, q.Number, rule)
	if err != nil {
		return preflightFailure(ctx, "could not refresh the GitHub target before launch"), false, ctx.Err() == nil
	}
	if target.ID != q.TargetID || (rule != nil && match == monitor.NoMatch) {
		return runner.Result{Failure: "GitHub target or rule changed before launch"}, true, false
	}
	if rule != nil && match == monitor.Unknown {
		return runner.Result{Failure: "GitHub rule is unknown before launch"}, false, true
	}
	currentScope, err := d.source.LockTarget(ctx, repo, target)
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
	if q.Detected != "" {
		detected, err := time.Parse(time.RFC3339Nano, q.Detected)
		if err != nil {
			return runner.Result{Failure: "invalid saved detection timestamp"}, false, false
		}
		trigger.DetectedAt = &detected
	}
	return d.run(ctx, prepared, runner.Input{
		Version: 1, RunID: id, ConfigRevision: snapshot.Revision, WorkflowID: q.Workflow, WorkflowRevision: prepared.Revision,
		CodexProfile: workflow.CodexProfile, Repository: runner.Repository{ID: repo.ID, FullName: repo.GitHub},
		Target: runner.TargetFrom(target), Trigger: trigger,
	}), false, false
}

func preflightFailure(ctx context.Context, reason string) runner.Result {
	if err := ctx.Err(); err != nil {
		return runner.Result{Failure: fmt.Sprintf("preflight: %v", err), Interrupted: true, TimedOut: errors.Is(err, context.DeadlineExceeded)}
	}
	return runner.Result{Failure: reason}
}

func hasResultAction(w config.Workflow, result string) bool {
	var body runner.WorkflowResult
	if json.Unmarshal([]byte(result), &body) != nil {
		return false
	}
	for _, action := range w.OnResult {
		if action.Outcome == body.Outcome && action.Code == body.Code {
			return true
		}
	}
	return false
}

func (s *Session) PollWakeups(ctx context.Context) ([]string, error) {
	return s.store.DrainWakeups(ctx)
}
