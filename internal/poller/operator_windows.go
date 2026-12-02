package poller

import (
	"context"
	"crypto/rand"
	"errors"
	"regexp"

	"github.com/coco-papiyon/ariadflow/internal/config"
	"github.com/coco-papiyon/ariadflow/internal/github"
	"github.com/coco-papiyon/ariadflow/internal/monitor"
	"github.com/coco-papiyon/ariadflow/internal/store"
)

type Operator struct {
	db     *store.Store
	lookup func(context.Context, config.Repository, string, int, *config.Rule) (monitor.Target, monitor.Match, error)
}

func NewOperator(db *store.Store) Operator {
	return Operator{db: db, lookup: github.New().Lookup}
}

var requestIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,99}$`)

func ValidRequestID(id string) bool { return requestIDPattern.MatchString(id) }

func (o Operator) Approve(ctx context.Context, snapshot *config.Snapshot, repoID string, number int, id, expectedTarget string) (string, error) {
	if id == "" {
		id = rand.Text()
	}
	if !ValidRequestID(id) {
		return "", errors.New("invalid approval request ID")
	}
	repo, registered := repository(snapshot, repoID)
	if !registered {
		return "", errors.New("repository is not registered")
	}
	if repo.DesignApproval == nil {
		return "", errors.New("design_approval is not configured for this repository")
	}
	if p := repo.DesignApproval.AuthProfile; p != "" {
		repo.AuthProfile = p
	}
	target, _, err := o.lookup(ctx, repo, config.Issue, number, nil)
	if err != nil {
		return "", err
	}
	if expectedTarget != "" && expectedTarget != target.ID {
		return "", errors.New("the saved GitHub target identity changed")
	}
	if target.State != "open" {
		return "", errors.New("the Issue is closed")
	}
	plan := store.EffectPlan{ID: "approval-" + id, GitHub: repo.GitHub, Profile: repo.AuthProfile,
		Specs: EffectSteps(target.ID, config.Issue, repo.DesignApproval.Changes)}
	return plan.ID, o.db.SaveApproval(ctx, plan, repo.ID, target.ID, snapshot.Revision)
}

func (o Operator) Enqueue(ctx context.Context, snapshot *config.Snapshot, repoID, kind string, number int, workflow, id, expectedTarget string) (string, error) {
	if id != "" && !ValidRequestID(id) {
		return "", errors.New("invalid launch request ID")
	}
	repo, registered := repository(snapshot, repoID)
	if !registered {
		return "", errors.New("repository is not registered")
	}
	if _, ok := repo.Workflows[workflow]; !ok {
		return "", errors.New("workflow is not registered for this repository")
	}
	target, _, err := o.lookup(ctx, repo, kind, number, nil)
	if err != nil {
		return "", err
	}
	if expectedTarget != "" && expectedTarget != target.ID {
		return "", errors.New("the saved GitHub target identity changed")
	}
	return o.db.Enqueue(ctx, id, repoID, workflow, snapshot.Revision, target)
}

func (o Operator) Rerun(ctx context.Context, snapshot *config.Snapshot, previous, id string) (string, error) {
	entries, err := o.db.QueueEntries(ctx, previous)
	if err != nil {
		return "", err
	}
	if len(entries) != 1 || entries[0].TargetNumber == 0 {
		return "", errors.New("saved request or target number is unavailable")
	}
	e := entries[0]
	if e.RunState == "running" || e.NeedsConfirmation || e.RequestState == "queued" {
		return "", errors.New("finish or resolve the previous request before rerunning it")
	}
	return o.Enqueue(ctx, snapshot, e.Repository, e.TargetKind, e.TargetNumber, e.Workflow, id, e.Target)
}
