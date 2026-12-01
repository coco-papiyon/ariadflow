package poller

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/coco-papiyon/ariadflow/internal/config"
	"github.com/coco-papiyon/ariadflow/internal/github"
	"github.com/coco-papiyon/ariadflow/internal/monitor"
	"github.com/coco-papiyon/ariadflow/internal/store"
)

type fetcher interface {
	Fetch(context.Context, config.Repository, monitor.State, time.Time) (monitor.Batch, error)
}

// Monitor runs at most one observation per repository. The caller owns the
// schedule and consumes results on the same event loop as configuration reloads.
type Monitor struct {
	ctx    context.Context
	cancel context.CancelFunc
	store  *store.Store
	source fetcher
	done   chan Observation
	slots  map[string]*pollSlot
	work   sync.WaitGroup
}

type pollSlot struct {
	revision        string
	interval        time.Duration
	periodic, retry time.Time
	pending, busy   bool
}

type Observation struct {
	Repository string
	Targets    int
	Queued     int
	Warnings   []string
	Err        error
	retry      time.Time
	deferred   bool
}

func (s *Session) StartMonitor(ctx context.Context) *Monitor {
	ctx, cancel := context.WithCancel(ctx)
	return &Monitor{
		ctx: ctx, cancel: cancel, store: s.store, source: github.New(),
		done: make(chan Observation), slots: make(map[string]*pollSlot),
	}
}

func (m *Monitor) Close() {
	m.cancel()
	m.work.Wait()
}

func (m *Monitor) Results() <-chan Observation { return m.done }

// Request advances the next poll without moving the periodic deadline. Calls
// before a poll and calls during that poll each collapse to one observation.
func (m *Monitor) Request(repository string) {
	if slot := m.slots[repository]; slot != nil {
		slot.pending = true
	}
}

func (m *Monitor) Step(snapshot *config.Snapshot, now time.Time) {
	active := make(map[string]bool)
	for _, repo := range snapshot.Config.Repositories {
		if !repo.Enabled {
			continue
		}
		active[repo.ID] = true
		slot := m.slots[repo.ID]
		if slot == nil {
			slot = &pollSlot{}
			m.slots[repo.ID] = slot
		}
		if slot.interval != snapshot.Config.PollInterval {
			slot.interval = snapshot.Config.PollInterval
			slot.periodic = now.Add(slot.interval)
		}
		if slot.revision != snapshot.Revision {
			slot.revision = snapshot.Revision
			m.Request(repo.ID)
		}
		if !now.Before(slot.periodic) {
			slot.periodic = now.Add(slot.interval - now.Sub(slot.periodic)%slot.interval)
			m.Request(repo.ID)
		}
		if !slot.busy && slot.pending && !now.Before(slot.retry) {
			slot.busy, slot.pending = true, false
			m.work.Go(func() {
				event := m.poll(repo, snapshot.Revision)
				select {
				case m.done <- event:
				case <-m.ctx.Done():
				}
			})
		}
	}
	for id, slot := range m.slots {
		if !active[id] && !slot.busy {
			delete(m.slots, id)
		}
	}
}

// Finish records a result before the next Step. Deferred and stale observations
// can be retried but have no results for the command's output.
func (m *Monitor) Finish(result Observation) bool {
	slot := m.slots[result.Repository]
	slot.busy, slot.retry = false, result.retry
	stale := errors.Is(result.Err, store.ErrStalePoll)
	if result.deferred || result.Err != nil {
		slot.pending = true
	}
	return !result.deferred && !stale
}

func (m *Monitor) poll(repo config.Repository, revision string) (result Observation) {
	result.Repository = repo.ID
	ctx, cancel := context.WithTimeout(m.ctx, 5*time.Minute)
	defer cancel()
	state, err := m.store.MonitorState(ctx, repo.ID, revision)
	now := time.Now()
	if err != nil {
		result.Err = err
		if !errors.Is(err, store.ErrStalePoll) {
			result.retry = now.Add(time.Minute)
		}
		return result
	}
	if now.Before(state.NextRetry) {
		result.retry, result.deferred = state.NextRetry, true
		return result
	}
	batch, err := m.source.Fetch(ctx, repo, state, now)
	if err == nil {
		result.Queued, err = m.store.CommitPoll(ctx, repo, revision, state.Epoch, batch, time.Now())
		result.Targets, result.Warnings = len(batch.Targets), batch.Warnings
	}
	if err != nil {
		result.Err = err
		if errors.Is(err, store.ErrStalePoll) || m.ctx.Err() != nil {
			return result
		}
		delay := min(time.Minute<<min(state.Failures, 5), 30*time.Minute)
		result.retry = time.Now().Add(delay)
		if api, ok := errors.AsType[*github.APIError](err); ok && api.Retry.After(result.retry) {
			result.retry = api.Retry
		}
		saveCtx, saveCancel := context.WithTimeout(m.ctx, 10*time.Second)
		defer saveCancel()
		if saveErr := m.store.RecordPollFailure(saveCtx, repo.ID, state.Epoch, result.retry, err.Error()); saveErr != nil {
			if errors.Is(saveErr, store.ErrStalePoll) {
				result.Err, result.retry = saveErr, time.Time{}
			} else {
				result.Err = errors.Join(err, saveErr)
			}
		}
	}
	return result
}
