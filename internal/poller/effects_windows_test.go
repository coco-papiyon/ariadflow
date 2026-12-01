package poller

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/coco-papiyon/ariadflow/internal/config"
	"github.com/coco-papiyon/ariadflow/internal/github"
	"github.com/coco-papiyon/ariadflow/internal/monitor"
	"github.com/coco-papiyon/ariadflow/internal/store"
)

type effectsFixture struct {
	status                    string
	labelWrites, statusWrites int
	failWrite                 bool
}

func (f *effectsFixture) TargetNode(_ context.Context, _ config.Repository, id, kind string) (monitor.Target, error) {
	if id == "foreign" {
		return monitor.Target{}, github.ErrOutOfScope
	}
	return monitor.Target{ID: id, Kind: kind, Number: 123, State: "open"}, nil
}
func (f *effectsFixture) ChangeLabel(context.Context, config.Repository, monitor.Target, string, bool) error {
	f.labelWrites++
	return nil
}
func (f *effectsFixture) ReadProjectItem(context.Context, config.Repository, string, config.StatusChange) (github.ProjectItem, error) {
	return github.ProjectItem{ItemID: "item", Current: f.status}, nil
}
func (f *effectsFixture) WriteProjectItem(context.Context, config.Repository, github.ProjectItem) error {
	f.statusWrites++
	if f.failWrite {
		return errors.New("fixture write failure")
	}
	f.status = "Design Approved"
	return nil
}

func TestEffectRetriesOnlyMissingWritesAndObservesExternalChanges(t *testing.T) {
	for _, external := range []bool{false, true} {
		name := "retry"
		if external {
			name = "external edit"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			path := filepath.Join(t.TempDir(), "poller.yaml")
			const yaml = `version: 1
repositories:
  - id: one
    github: owner/repo
    checkout: checkout
    auth_profile: default
    trusted_ref: refs/heads/main
    design_approval:
      add_labels: [approved]
      project_status: {owner: owner, number: 1, field: Status, expected_value: Design Review, value: Design Approved}
`
			if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
				t.Fatal(err)
			}
			session, err := Open(ctx, path, "")
			if err != nil {
				t.Fatal(err)
			}
			defer session.Close()
			snapshot := session.Current()
			repo := snapshot.Config.Repositories[0]
			plan := store.EffectPlan{ID: "approval-fixture", GitHub: repo.GitHub, Profile: repo.AuthProfile,
				Specs: EffectSteps("I_123", config.Issue, repo.DesignApproval.Changes)}
			for range 2 {
				if err := session.store.SaveApproval(ctx, plan, repo.ID, "I_123", snapshot.Revision); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := session.store.Enqueue(ctx, "blocked-by-effects", repo.ID, "develop", snapshot.Revision,
				monitor.Target{ID: "I_123", Kind: config.Issue, Number: 123}); err != nil {
				t.Fatal(err)
			}
			e := session.StartEffects(ctx)
			defer e.Close()
			fake := &effectsFixture{status: "Design Review", failWrite: true}
			e.source = fake
			apply := func() {
				t.Helper()
				b, err := session.store.PendingEffect(ctx)
				if err != nil || b.ID == "" {
					t.Fatalf("missing pending effects: %+v %v", b, err)
				}
				if err := e.apply(b); err != nil {
					t.Fatal(err)
				}
			}
			state := func() (store.EffectBatch, []store.Request) {
				t.Helper()
				b, err := session.store.Effects(ctx, plan.ID)
				if err != nil || len(b) != 1 {
					t.Fatalf("approval count: %v %v", b, err)
				}
				q, err := session.store.Pending(ctx, snapshot.Revision)
				if err != nil {
					t.Fatal(err)
				}
				return b[0], q
			}
			apply()
			b, q := state()
			if b.State != "failed" || len(q) != 0 || b.Steps[0].State != "done" || b.Steps[1].BeforeValue == nil ||
				*b.Steps[1].BeforeValue != "Design Review" {
				t.Fatalf("partial state: %+v / %v", b, q)
			}
			if err := session.store.RetryEffects(ctx, plan.ID, false); err != nil {
				t.Fatal(err)
			}
			fake.failWrite = false
			if external {
				fake.status = "Done"
			}
			apply()
			b, q = state()
			if fake.labelWrites != 1 {
				t.Fatal("completed label was replayed")
			}
			if external {
				if b.State != "attention" || fake.statusWrites != 1 || fake.status != "Done" || len(q) != 0 {
					t.Fatalf("external change was overwritten: %+v / %+v", b, fake)
				}
				if err := session.store.RetryEffects(ctx, plan.ID, true); err != nil {
					t.Fatal(err)
				}
				b, q = state()
			} else if fake.statusWrites != 2 || fake.status != "Design Approved" {
				t.Fatalf("missing retry: %+v", fake)
			}
			if b.State != "done" || len(q) != 1 {
				t.Fatalf("queue did not resume: %+v / %v", b, q)
			}
			wake, err := session.PollWakeups(ctx)
			if err != nil || len(wake) != 1 || wake[0] != repo.ID {
				t.Fatalf("missing poll wakeup: %v %v", wake, err)
			}
		})
	}
}

func TestDependentEffectsRequireTheTriggerProject(t *testing.T) {
	waiting := "Prerequisite Check"
	status := &config.StatusChange{Owner: "owner", Number: 3, Field: "Status", Value: "Design Ready", ExpectedValue: &waiting}
	workflow := config.Workflow{OnResult: []config.ResultAction{{
		Outcome: "completed", Code: "dependent_prerequisites_satisfied", TargetScope: "dependent_issues", Changes: config.Changes{ProjectStatus: status},
	}}}
	rule := &config.Rule{When: config.Condition{ProjectStatus: &config.ProjectStatus{Owner: "owner", Number: 4, Field: "Status", Value: "Done"}}}
	request := store.Request{TargetKind: config.Issue, TargetID: "origin"}
	body := `{"version":1,"outcome":"completed","code":"dependent_prerequisites_satisfied","issue_node_ids":["candidate","candidate","origin"]}`
	plan := resultEffects(config.Repository{}, workflow, request, rule, "run", body)
	if plan.Attention == "" || len(plan.Specs) != 0 {
		t.Fatalf("cross-project action was accepted: %+v", plan)
	}
	rule.When.ProjectStatus.Number = 3
	plan = resultEffects(config.Repository{}, workflow, request, rule, "run", body)
	if plan.Attention != "" || len(plan.Specs) != 1 || plan.Specs[0].Target != "candidate" ||
		plan.Specs[0].OriginStatus == nil || plan.Specs[0].OriginStatus.Value != "Done" {
		t.Fatalf("invalid scoped plan: %+v", plan)
	}
}
