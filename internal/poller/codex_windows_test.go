package poller

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/coco-papiyon/ariadflow/internal/codex"
	"github.com/coco-papiyon/ariadflow/internal/config"
	"github.com/coco-papiyon/ariadflow/internal/monitor"
	"github.com/coco-papiyon/ariadflow/internal/runner"
)

func TestCodexQuotaRecoveryDispatchesPinnedCheckpoint(t *testing.T) {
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
      work: {path: workflow.yaml, codex_profile: dev, codex_auto_resume: true}
`
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	check(os.WriteFile(path, []byte(yaml), 0o600))
	session, err := Open(ctx, path, "")
	check(err)
	defer session.Close()
	snapshot := session.Current()
	d, err := session.StartDispatcher(ctx)
	check(err)
	defer d.Close()
	quota := session.StartQuota(ctx)
	defer quota.Close()
	target := monitor.Target{ID: "issue", Kind: config.Issue, Number: 1}
	d.source = dispatcherSource{target}
	const revision = "0123456789012345678901234567890123456789"
	d.prepare = func(context.Context, string, string, config.Repository, config.Workflow) (runner.Prepared, error) {
		return runner.Prepared{Revision: revision}, nil
	}
	d.prepareResume = func(_ context.Context, _, _ string, _ config.Repository, _ config.Workflow, pinned string) (runner.Prepared, error) {
		if pinned != revision {
			return runner.Prepared{}, errors.New("resume did not pin the original workflow")
		}
		return runner.Prepared{Revision: pinned}, nil
	}
	var resumed runner.Input
	reset := time.Now().Add(time.Minute)
	d.run = func(_ context.Context, _ runner.Prepared, input runner.Input) runner.Result {
		if input.Trigger.Kind == "codex_resume" {
			resumed = input
			return runner.Result{ResultJSON: `{"version":1,"outcome":"blocked","code":"checkpoint_changed","message":"PR HEAD changed"}`}
		}
		path := filepath.Join(snapshot.Config.DataDir, "runs", input.RunID, "checkpoints", "stage.json")
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return runner.Result{Failure: err.Error()}
		}
		if err := os.WriteFile(path, []byte(`{"version":1}`), 0o600); err != nil {
			return runner.Result{Failure: err.Error()}
		}
		outcome := runner.WorkflowResult{Version: 1, Outcome: "waiting", Code: "codex_usage_limit", Message: new("limit"),
			CodexResume: &runner.CodexResume{Limit: codex.Limit{ID: "codex", Account: "fixture", Windows: 1, ResetAt: reset}, CheckpointID: "stage"}}
		data, err := json.Marshal(outcome)
		if err != nil {
			return runner.Result{Failure: err.Error()}
		}
		return runner.Result{ResultJSON: string(data)}
	}
	dispatch := func() Execution {
		t.Helper()
		check(d.Step(snapshot))
		select {
		case e := <-d.Results():
			d.Finish(e)
			check(e.Err)
			return e
		case <-ctx.Done():
			t.Fatal("dispatcher did not complete")
			return Execution{}
		}
	}
	_, err = session.store.Enqueue(ctx, "initial", "one", "work", snapshot.Revision, target)
	check(err)
	original := dispatch()
	waits, err := session.store.ActiveCodexWaits(ctx)
	check(err)
	if len(waits) != 1 || waits[0].RunID != original.RunID {
		t.Fatalf("Codex result was not persisted: %+v", waits)
	}
	started := waits[0].Detected.Add(time.Second)
	n, err := quota.Finish(snapshot, Probe{Profile: "dev", Started: started, Finished: started,
		Usage: codex.Usage{Account: "fixture", Buckets: map[string]codex.Bucket{"codex": {ID: "codex",
			Primary: &codex.Window{Used: new(5.0), Minutes: new(300), Reset: new(reset.Unix())}}}}})
	check(err)
	if n != 1 {
		t.Fatalf("quota did not schedule exactly one resume: %d", n)
	}
	dispatch()
	if resumed.WorkflowRevision != revision || resumed.Trigger.OriginRunID != original.RunID ||
		resumed.Trigger.CheckpointID != "stage" || resumed.CheckpointPath == "" || resumed.CodexProfile != "dev" {
		t.Fatalf("resume input: %+v", resumed)
	}
	history, err := session.store.CodexWaits(ctx)
	check(err)
	if len(history) != 1 || history[0].State != "attention" || history[0].Reason != "PR HEAD changed" {
		t.Fatalf("invalid checkpoint did not retain the wait: %+v", history)
	}
}
