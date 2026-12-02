package poller

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/coco-papiyon/ariadflow/internal/codex"
	"github.com/coco-papiyon/ariadflow/internal/config"
	"github.com/coco-papiyon/ariadflow/internal/runner"
	"github.com/coco-papiyon/ariadflow/internal/store"
)

type quotaSource interface {
	Read(context.Context, string) (codex.Usage, error)
}

type Quota struct {
	ctx    context.Context
	cancel context.CancelFunc
	store  *store.Store
	source quotaSource
	active map[string]bool
	done   chan Probe
	work   sync.WaitGroup
}

type Probe struct {
	Profile           string
	Started, Finished time.Time
	Usage             codex.Usage
	Err               error
}

func (s *Session) StartQuota(ctx context.Context) *Quota {
	ctx, cancel := context.WithCancel(ctx)
	return &Quota{ctx: ctx, cancel: cancel, store: s.store, source: codex.Client{}, active: make(map[string]bool), done: make(chan Probe)}
}

func (q *Quota) Close()                { q.cancel(); q.work.Wait() }
func (q *Quota) Results() <-chan Probe { return q.done }

func (q *Quota) Step(snapshot *config.Snapshot, now time.Time) error {
	waits, err := q.store.ActiveCodexWaits(q.ctx)
	if err != nil {
		return err
	}
	profiles := make(map[string]bool)
	for _, repo := range snapshot.Config.Repositories {
		if !repo.Enabled {
			continue
		}
		for _, workflow := range repo.Workflows {
			if workflow.CodexProfile != "" {
				profiles[workflow.CodexProfile] = true
			}
		}
	}
	for _, w := range waits {
		if _, reason := store.CurrentResumeWorkflow(snapshot, w); reason != "" {
			if err := q.store.CodexWaitTransition(q.ctx, w.RunID, "attention", reason); err != nil && !errors.Is(err, store.ErrNotClaimed) {
				return err
			}
			continue
		}
		if w.State == "waiting" {
			profiles[w.Profile] = true
		}
	}
	schedules, err := q.store.CodexSchedules(q.ctx)
	if err != nil {
		return err
	}
	for profile := range profiles {
		if q.active[profile] || now.Before(schedules[profile].Next) {
			continue
		}
		q.active[profile] = true
		q.work.Go(func() {
			result := Probe{Profile: profile, Started: time.Now()}
			result.Usage, result.Err = q.source.Read(q.ctx, profile)
			result.Finished = time.Now()
			select {
			case q.done <- result:
			case <-q.ctx.Done():
			}
		})
	}
	return nil
}

func (q *Quota) Finish(snapshot *config.Snapshot, probe Probe) (int, error) {
	delete(q.active, probe.Profile)
	if err := q.store.SaveCodexProbe(q.ctx, probe.Profile, probe.Usage, probe.Started, probe.Finished, probe.Err); err != nil {
		return 0, err
	}
	if probe.Err != nil {
		return 0, probe.Err
	}
	waits, err := q.store.ActiveCodexWaits(q.ctx)
	if err != nil {
		return 0, err
	}
	count := 0
	for _, w := range waits {
		if w.Profile != probe.Profile || w.State != "waiting" || !probe.Started.After(w.Detected) {
			continue
		}
		workflow, reason := store.CurrentResumeWorkflow(snapshot, w)
		if reason == "" && w.Limit.Account != "" && probe.Usage.Account != "" && w.Limit.Account != probe.Usage.Account {
			reason = "the authenticated Codex account changed"
		}
		if reason == "" && !codex.Recovered(probe.Usage, w.Limit) {
			continue
		}
		if reason == "" {
			if _, err := runner.Checkpoint(snapshot.Config.DataDir, w.RunID, w.Checkpoint); err != nil {
				reason = err.Error()
			}
		}
		if reason != "" {
			if err := q.store.CodexWaitTransition(q.ctx, w.RunID, "attention", reason); err != nil && !errors.Is(err, store.ErrNotClaimed) {
				return count, err
			}
			continue
		}
		resumed, err := q.store.QueueCodexResume(q.ctx, w, snapshot.Revision, *workflow.CodexResumeMaxAttempts, probe.Profile, probe.Usage, probe.Started)
		if errors.Is(err, store.ErrStalePoll) {
			return count, nil
		}
		if err != nil {
			return count, err
		}
		if resumed {
			count++
		}
	}
	return count, nil
}
