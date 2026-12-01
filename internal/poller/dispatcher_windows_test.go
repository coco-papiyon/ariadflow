package poller

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/coco-papiyon/ariadflow/internal/config"
	"github.com/coco-papiyon/ariadflow/internal/monitor"
	"github.com/coco-papiyon/ariadflow/internal/runner"
)

type dispatcherSource struct {
	target monitor.Target
}

func (s dispatcherSource) Lookup(_ context.Context, _ config.Repository, _ string, _ int, rule *config.Rule) (monitor.Target, monitor.Match, error) {
	match := monitor.Unknown
	if rule != nil {
		match = monitor.NoMatch
	}
	return s.target, match, nil
}

func (s dispatcherSource) LockTarget(_ context.Context, _ config.Repository, target monitor.Target) (string, error) {
	return target.ID, nil
}

func TestDispatchManualAndRecheckAutomaticRequest(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	path := filepath.Join(t.TempDir(), "poller.yaml")
	const yaml = `version: 1
repositories:
  - id: one
    github: owner/repo
    checkout: checkout
    enabled: true
    auth_profile: default
    trusted_ref: refs/heads/main
    workflows:
      work:
        path: workflow.yaml
        on_result:
          - {outcome: completed, code: ok, add_labels: [finished]}
    rules:
      - id: was-open
        enabled: true
        target: issue
        trigger: on_match
        workflow: work
        when: {state: open}
`
	if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	session, err := Open(ctx, path, "")
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	d, err := session.StartDispatcher(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	snapshot := session.Current()
	repo := snapshot.Config.Repositories[0]
	state, err := session.store.MonitorState(ctx, repo.ID, snapshot.Revision)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Add(time.Second)
	target := monitor.Target{ID: "I_123", Kind: config.Issue, State: "open", Number: 123,
		URL: "https://github.com/owner/repo/issues/123", CreatedAt: now, UpdatedAt: now}
	if n, err := session.store.CommitPoll(ctx, repo, snapshot.Revision, state.Epoch, monitor.Batch{
		StartedAt: now, Full: true, Targets: map[string]monitor.Target{target.ID: target},
	}, now); err != nil || n != 1 {
		t.Fatalf("automatic observation: %d %v", n, err)
	}
	target.State = "closed"
	d.source = dispatcherSource{target}
	called := make(chan runner.Input, 1)
	d.prepare = func(_ context.Context, _ string, _ string, _ config.Repository, _ config.Workflow) (runner.Prepared, error) {
		return runner.Prepared{Revision: "pinned", LogPath: "fixture.log"}, nil
	}
	d.run = func(_ context.Context, _ runner.Prepared, input runner.Input) runner.Result {
		called <- input
		return runner.Result{ExitCode: new(0), ResultJSON: `{"version":1,"outcome":"completed","code":"ok","message":""}`}
	}
	dispatch := func() Execution {
		t.Helper()
		if err := d.Step(snapshot); err != nil {
			t.Fatal(err)
		}
		select {
		case e := <-d.Results():
			d.Finish(e)
			if e.Err != nil {
				t.Fatal(e.Err)
			}
			return e
		case <-ctx.Done():
			t.Fatal("dispatcher did not finish")
			return Execution{}
		}
	}
	auto := dispatch()
	entries, err := session.store.QueueEntries(ctx, auto.RequestID)
	if err != nil || len(entries) != 1 || entries[0].RequestState != "cancelled" || auto.RunID != "" {
		t.Fatalf("stale automatic request was not cancelled: %+v %v", entries, err)
	}
	id, err := session.store.Enqueue(ctx, "manual", repo.ID, "work", snapshot.Revision, target)
	if err != nil || id != "manual" {
		t.Fatal(id, err)
	}
	manual := dispatch()
	select {
	case input := <-called:
		if input.Target.NodeID != target.ID || input.Trigger.Kind != "manual" || input.WorkflowRevision != "pinned" {
			t.Fatalf("invalid workflow input: %+v", input)
		}
	default:
		t.Fatal("manual request never reached the launcher")
	}
	entries, err = session.store.QueueEntries(ctx, manual.RunID)
	if err != nil || len(entries) != 1 || entries[0].RunState != "finished" || entries[0].Result == "" || entries[0].LogPath != "fixture.log" {
		t.Fatalf("run did not record result and metadata: %+v %v", entries, err)
	}
	batches, err := session.store.Effects(ctx, manual.RunID)
	if err != nil || len(batches) != 1 || batches[0].State != "pending" ||
		len(batches[0].Steps) != 1 || batches[0].Steps[0].Spec.Label != "finished" {
		t.Fatalf("completion and planned effect were not stored together: %+v %v", batches, err)
	}
}
