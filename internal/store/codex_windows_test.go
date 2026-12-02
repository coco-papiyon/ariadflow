package store

import (
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/coco-papiyon/ariadflow/internal/codex"
	"github.com/coco-papiyon/ariadflow/internal/config"
	"github.com/coco-papiyon/ariadflow/internal/monitor"
)

func TestCodexResumeSurvivesRestartAndUsesSameFreshQuota(t *testing.T) {
	ctx, dir := t.Context(), t.TempDir()
	s := openTestStore(t, dir)
	defer func() { _ = s.Close() }()
	path := filepath.Join(dir, "poller.yaml")
	snapshot, err := config.Parse(path, repositoryYAML)
	if err != nil {
		t.Fatal(err)
	}
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	check(s.Activate(ctx, path, snapshot))
	queue := func(t *testing.T, id, kind, node string) {
		t.Helper()
		_, err := s.Enqueue(ctx, id, "one", "work", snapshot.Revision, monitor.Target{ID: node, Kind: kind, Number: 7})
		check(err)
	}
	pending := func() []Request {
		t.Helper()
		requests, err := s.Pending(ctx, snapshot.Revision)
		check(err)
		return requests
	}
	queue(t, "initial", config.PullRequest, "pr")
	run, err := s.Claim(ctx, pending()[0], snapshot.Revision, "issue", 2)
	check(err)
	detected := time.Now().Add(-time.Minute)
	limit := codex.Limit{ID: "codex", Account: "fixture", Windows: 1, ResetAt: detected.Add(3 * time.Minute)}
	plan := WaitPlan{Path: ".conductor/workflows/work.yaml", Revision: "pinned-sha", Profile: "dev", Checkpoint: "stage", Detected: detected, Number: 7, Maximum: 3, Limit: limit}
	check(s.FinishRun(ctx, run, Completion{CodexWait: &plan}, false))
	queue(t, "later", config.PullRequest, "pr")
	queue(t, "other-pr", config.PullRequest, "sibling")
	queue(t, "other-issue", config.Issue, "unrelated")
	check(s.Close())
	s = openTestStore(t, dir)
	check(s.RecoverRuns(ctx))
	waits, err := s.ActiveCodexWaits(ctx)
	check(err)
	if len(waits) != 1 || waits[0].RunID != run || waits[0].Scope != "issue" {
		t.Fatalf("saved wait: %+v", waits)
	}
	requests := pending()
	if len(requests) != 2 {
		t.Fatalf("pending outside the saved PR: %+v", requests)
	}
	for _, q := range requests {
		if q.ID == "other-pr" {
			if _, err := s.Claim(ctx, q, snapshot.Revision, "issue", 2); !errors.Is(err, ErrJobLocked) {
				t.Fatalf("sibling PR bypassed the Issue hold: %v", err)
			}
		} else if q.ID == "other-issue" {
			other, err := s.Claim(ctx, q, snapshot.Revision, "unrelated", 2)
			check(err)
			check(s.FinishRun(ctx, other, Completion{}, false))
		}
	}
	usage := func(id, account string, used float64) codex.Usage {
		return codex.Usage{Account: account, Buckets: map[string]codex.Bucket{id: {ID: id, Primary: &codex.Window{Used: &used, Minutes: new(300), Reset: new(limit.ResetAt.Unix())}}}}
	}
	for _, bad := range []struct {
		profile  string
		data     codex.Usage
		observed time.Time
		err      error
	}{
		{"dev", usage("codex", "fixture", 30), detected.Add(-time.Second), nil},
		{"other", usage("codex", "fixture", 30), detected.Add(time.Second), nil},
		{"dev", usage("other", "fixture", 30), detected.Add(2 * time.Second), nil},
		{"dev", usage("codex", "different", 30), detected.Add(3 * time.Second), nil},
		{"dev", usage("codex", "fixture", 100), detected.Add(4 * time.Second), nil},
		{"dev", usage("codex", "fixture", 30), detected.Add(5 * time.Second), errors.New("probe unavailable")},
	} {
		check(s.SaveCodexProbe(ctx, bad.profile, bad.data, bad.observed, bad.observed, bad.err))
		queued, err := s.QueueCodexResume(ctx, waits[0], snapshot.Revision, 3, bad.profile, bad.data, bad.observed)
		check(err)
		if queued {
			t.Fatalf("resumed on invalid observation: %+v", bad)
		}
	}
	for attempt := 1; attempt <= 3; attempt++ {
		observed := plan.Detected.Add(10 * time.Second)
		fresh := usage("codex", "fixture", 25)
		check(s.SaveCodexProbe(ctx, "dev", fresh, observed, observed, nil))
		var concurrent sync.WaitGroup
		results := make(chan bool, 2)
		failures := make(chan error, 2)
		for range 2 {
			concurrent.Go(func() {
				ok, err := s.QueueCodexResume(ctx, waits[0], snapshot.Revision, 3, "dev", fresh, observed)
				results <- ok
				failures <- err
			})
		}
		concurrent.Wait()
		check(<-failures)
		check(<-failures)
		if (<-results) == (<-results) {
			t.Fatal("expected exactly one atomic enqueue")
		}
		var next Request
		for _, q := range pending() {
			if q.Trigger == "codex_resume" {
				next = q
			} else if q.ID == "later" {
				t.Fatal("ordinary request overtook a checkpoint")
			}
		}
		if next.OriginRun != waits[0].RunID || next.ResumeRevision != plan.Revision || next.Checkpoint != "stage" || next.ResumeScope != "issue" {
			t.Fatalf("resume inputs missing: %+v", next)
		}
		newRun, err := s.Claim(ctx, next, snapshot.Revision, "issue", 2)
		check(err)
		plan.Detected = observed.Add(time.Second)
		check(s.FinishRun(ctx, newRun, Completion{CodexWait: &plan}, false))
		waits, err = s.ActiveCodexWaits(ctx)
		check(err)
		if attempt < 3 && (len(waits) != 1 || waits[0].Attempt != attempt || waits[0].Root != run) {
			t.Fatalf("attempt %d: %+v", attempt, waits)
		}
		if attempt == 3 {
			history, err := s.CodexWaits(ctx)
			check(err)
			if len(waits) != 0 || len(history) != 4 || history[0].State != "attention" || history[0].Attempt != 3 {
				t.Fatalf("resume cap: %+v", history)
			}
			check(s.CodexWaitTransition(ctx, newRun, "dismissed", "operator verified the worktree"))
		}
	}
	for _, q := range pending() {
		if q.ID == "later" {
			return
		}
	}
	t.Fatal("operator release did not unblock the queued request")
}
