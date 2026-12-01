package store

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/coco-papiyon/ariadflow/internal/config"
	"github.com/coco-papiyon/ariadflow/internal/monitor"
)

func TestQueueControlRecoveryAndIssueLock(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	s := openTestStore(t, dir)
	defer func() { _ = s.Close() }()
	path := filepath.Join(dir, "poller.yaml")
	snapshot, err := config.Parse(path, repositoryYAML)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Activate(ctx, path, snapshot); err != nil {
		t.Fatal(err)
	}
	control, err := OpenControl(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer control.Close()
	for _, req := range []struct {
		id, node, kind string
		number         int
	}{
		{"first", "issue-id", config.Issue, 1},
		{"first", "issue-id", config.Issue, 1}, // Request retry is idempotent.
		{"later", "issue-id", config.Issue, 1},
		{"pr", "pr-id", config.PullRequest, 2},
	} {
		if id, err := control.Enqueue(ctx, req.id, "one", "work", snapshot.Revision,
			monitor.Target{ID: req.node, Kind: req.kind, Number: req.number}); err != nil || id != req.id {
			t.Fatalf("enqueue %s: %s %v", req.id, id, err)
		}
	}
	pending, err := s.Pending(ctx, snapshot.Revision)
	if err != nil || len(pending) != 2 || pending[0].ID != "first" || pending[1].ID != "pr" {
		t.Fatalf("invalid target FIFO: %+v %v", pending, err)
	}
	id, err := s.Claim(ctx, pending[0], snapshot.Revision, "issue-id", 2)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Claim(ctx, pending[1], snapshot.Revision, "issue-id", 2); !errors.Is(err, ErrJobLocked) {
		t.Fatalf("PR bypassed its Issue lock: %v", err)
	}
	if err := s.ReleaseBeforeLaunch(ctx, id, "unknown before launch"); err != nil {
		t.Fatal(err)
	}
	e, err := control.QueueEntries(ctx, "first")
	if err != nil || len(e) != 1 || e[0].RequestState != "queued" || e[0].RunID != "" {
		t.Fatalf("preflight lost the queued request: %+v %v", e, err)
	}
	prRun, err := s.Claim(ctx, pending[1], snapshot.Revision, "issue-id", 2)
	if err != nil {
		t.Fatal(err)
	}
	if err := control.ChangeRun(ctx, prRun, "stop"); err != nil {
		t.Fatal(err)
	}
	running, err := s.Running(ctx)
	if err != nil || !running[prRun] {
		t.Fatalf("stop flag missing: %v %v", running, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = openTestStore(t, dir)
	if err := s.RecoverRuns(ctx); err != nil {
		t.Fatal(err)
	}
	e, err = control.QueueEntries(ctx, prRun)
	if err != nil || len(e) != 1 || e[0].RunState != "interrupted" || !e[0].NeedsConfirmation {
		t.Fatalf("restart did not retain confirmation: %+v %v", e, err)
	}
	if _, err := s.Claim(ctx, pending[0], snapshot.Revision, "issue-id", 2); !errors.Is(err, ErrJobLocked) {
		t.Fatalf("interrupted scope was released: %v", err)
	}
	if err := control.ChangeRun(ctx, prRun, "resolve"); err != nil {
		t.Fatal(err)
	}
	id, err = s.Claim(ctx, pending[0], snapshot.Revision, "issue-id", 2)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.FinishRun(ctx, id, Completion{ExitCode: new(0), ResultJSON: `{"version":1}`}, true); err != nil {
		t.Fatal(err)
	}
	repos, err := s.DrainWakeups(ctx)
	if err != nil || len(repos) != 1 || repos[0] != "one" {
		t.Fatalf("manual and finish wakeups: %v %v", repos, err)
	}
	if err := control.CancelRequest(ctx, Request{ID: "later"}, "fixture cancellation"); err != nil {
		t.Fatal(err)
	}
}
