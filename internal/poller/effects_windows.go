package poller

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/coco-papiyon/ariadflow/internal/config"
	"github.com/coco-papiyon/ariadflow/internal/github"
	"github.com/coco-papiyon/ariadflow/internal/monitor"
	"github.com/coco-papiyon/ariadflow/internal/runner"
	"github.com/coco-papiyon/ariadflow/internal/store"
)

type effectSource interface {
	TargetNode(context.Context, config.Repository, string, string) (monitor.Target, error)
	ChangeLabel(context.Context, config.Repository, monitor.Target, string, bool) error
	ReadProjectItem(context.Context, config.Repository, string, config.StatusChange) (github.ProjectItem, error)
	WriteProjectItem(context.Context, config.Repository, github.ProjectItem) error
}

type Effects struct {
	ctx    context.Context
	cancel context.CancelFunc
	store  *store.Store
	source effectSource
	busy   bool
	done   chan error
	work   sync.WaitGroup
	next   time.Time
}

func (s *Session) StartEffects(ctx context.Context) *Effects {
	ctx, cancel := context.WithCancel(ctx)
	return &Effects{ctx: ctx, cancel: cancel, store: s.store, source: github.New(), done: make(chan error)}
}

func (e *Effects) Close()                { e.cancel(); e.work.Wait() }
func (e *Effects) Results() <-chan error { return e.done }
func (e *Effects) Finish(err error) {
	e.busy = false
	if err != nil {
		e.next = time.Now().Add(5 * time.Second)
	}
}

func (e *Effects) Step() error {
	if e.busy || time.Now().Before(e.next) {
		return nil
	}
	batch, err := e.store.PendingEffect(e.ctx)
	if err != nil || batch.ID == "" {
		return err
	}
	e.busy = true
	e.work.Go(func() {
		err := e.apply(batch)
		select {
		case e.done <- err:
		case <-e.ctx.Done():
		}
	})
	return nil
}

func (e *Effects) apply(batch store.EffectBatch) error {
	repo := config.Repository{ID: batch.Repository, GitHub: batch.GitHub, AuthProfile: batch.Profile}
	for _, step := range batch.Steps {
		if step.State != "pending" {
			continue
		}
		ctx, cancel := context.WithTimeout(e.ctx, 2*time.Minute)
		state, reason, err := e.applyStep(ctx, repo, batch, step)
		cancel()
		if err != nil {
			return err
		}
		if e.ctx.Err() != nil {
			return e.ctx.Err()
		}
		if err := e.store.RecordEffect(e.ctx, batch, step, state, reason); err != nil {
			return err
		}
	}
	return nil
}

func (e *Effects) applyStep(ctx context.Context, repo config.Repository, batch store.EffectBatch, step store.EffectStep) (string, string, error) {
	spec := step.Spec
	target, err := e.source.TargetNode(ctx, repo, spec.Target, spec.Kind)
	if spec.Dependent && (errors.Is(err, github.ErrOutOfScope) || (err == nil && target.State != "open")) {
		return "skipped", "dependent Issue is closed or outside this repository", nil
	}
	if err != nil {
		return "failed", err.Error(), nil
	}
	if batch.Kind == "approval" && target.State != "open" {
		return "attention", "the Issue has closed", nil
	}
	if spec.Status == nil {
		if err := e.source.ChangeLabel(ctx, repo, target, spec.Label, spec.Add); err != nil {
			return "failed", err.Error(), nil
		}
		return "done", "", nil
	}
	if spec.OriginStatus != nil {
		origin, err := e.source.ReadProjectItem(ctx, repo, batch.Target, *spec.OriginStatus)
		if err != nil {
			return "failed", err.Error(), nil
		}
		if origin.Current != spec.OriginStatus.Value {
			return "skipped", "origin Issue is no longer in the completed Status", nil
		}
	}
	item, err := e.source.ReadProjectItem(ctx, repo, spec.Target, *spec.Status)
	if spec.Dependent && errors.Is(err, github.ErrProjectItemMissing) {
		return "skipped", "dependent Issue is outside the configured Project", nil
	}
	if err != nil {
		return "failed", err.Error(), nil
	}
	if item.Current == spec.Status.Value {
		return "done", "already reflected", nil
	}
	if step.BeforeValue != nil {
		if item.Current != *step.BeforeValue || step.BeforeItem == nil || item.ItemID != *step.BeforeItem {
			if spec.Dependent {
				return "skipped", "dependent Issue advanced outside the expected state", nil
			}
			return "attention", "GitHub Status or Project item changed since the first attempt", nil
		}
	} else {
		if expected := spec.Status.ExpectedValue; expected != nil && *expected != item.Current {
			if spec.Dependent {
				return "skipped", "dependent Issue is no longer waiting", nil
			}
			return "attention", "GitHub Status differs from the expected value", nil
		}
		if err := e.store.RecordBeforeStatus(ctx, batch.ID, step.Position, item.Current, item.ItemID); err != nil {
			return "", "", err
		}
	}
	if err := e.source.WriteProjectItem(ctx, repo, item); err != nil {
		return "failed", err.Error(), nil
	}
	return "done", "", nil
}

func EffectSteps(target, kind string, changes config.Changes) []store.EffectSpec {
	var steps []store.EffectSpec
	for _, label := range changes.AddLabels {
		steps = append(steps, store.EffectSpec{Target: target, Kind: kind, Label: label, Add: true})
	}
	for _, label := range changes.RemoveLabels {
		steps = append(steps, store.EffectSpec{Target: target, Kind: kind, Label: label})
	}
	if changes.ProjectStatus != nil {
		steps = append(steps, store.EffectSpec{Target: target, Kind: kind, Status: changes.ProjectStatus})
	}
	return steps
}

func resultEffects(repo config.Repository, w config.Workflow, q store.Request, rule *config.Rule, id, result string) *store.EffectPlan {
	var body runner.WorkflowResult
	if json.Unmarshal([]byte(result), &body) != nil {
		return nil
	}
	for _, action := range w.OnResult {
		if action.Outcome != body.Outcome || action.Code != body.Code {
			continue
		}
		plan := &store.EffectPlan{ID: "result-" + id, GitHub: repo.GitHub, Profile: repo.AuthProfile}
		if action.TargetScope != "dependent_issues" {
			plan.Specs = EffectSteps(q.TargetID, q.TargetKind, action.Changes)
			return plan
		}
		if q.TargetKind != config.Issue || action.ProjectStatus == nil {
			plan.Attention = "dependent updates require an origin Issue and a Project"
			return plan
		}
		origin, ok := originStatus(repo, q, rule, *action.ProjectStatus)
		if !ok {
			plan.Attention = "the origin rule does not identify the configured completion Status in this Project"
			return plan
		}
		seen := make(map[string]bool)
		for _, candidate := range body.IssueNodeIDs {
			if candidate == q.TargetID || strings.TrimSpace(candidate) == "" || seen[candidate] {
				continue
			}
			seen[candidate] = true
			plan.Specs = append(plan.Specs, store.EffectSpec{Target: candidate, Kind: config.Issue, Status: action.ProjectStatus, Dependent: true, OriginStatus: &origin})
		}
		if len(plan.Specs) == 0 {
			return nil
		}
		return plan
	}
	return nil
}

func originStatus(repo config.Repository, q store.Request, rule *config.Rule, target config.StatusChange) (config.StatusChange, bool) {
	values := make(map[string]bool)
	var collect func(config.Condition)
	collect = func(c config.Condition) {
		if p := c.ProjectStatus; p != nil && strings.EqualFold(p.Owner, target.Owner) && p.Number == target.Number &&
			p.Field == target.Field && p.Value != target.Value && (target.ExpectedValue == nil || p.Value != *target.ExpectedValue) {
			values[p.Value] = true
		}
		for _, child := range c.All {
			collect(child)
		}
		// A status only found in an OR/NOT is not an observed source Status.
	}
	if rule != nil {
		collect(rule.When)
	} else {
		for _, candidate := range repo.Rules {
			if candidate.Target == config.Issue && candidate.Workflow == q.Workflow {
				collect(candidate.When)
			}
		}
	}
	if len(values) != 1 {
		return config.StatusChange{}, false
	}
	for value := range values {
		target.Value, target.ExpectedValue = value, nil
	}
	return target, true
}
