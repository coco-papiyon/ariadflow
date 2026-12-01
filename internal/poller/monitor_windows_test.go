package poller

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/coco-papiyon/ariadflow/internal/config"
	"github.com/coco-papiyon/ariadflow/internal/monitor"
)

type testFetcher func(context.Context, config.Repository, monitor.State, time.Time) (monitor.Batch, error)

func (fetch testFetcher) Fetch(ctx context.Context, repo config.Repository, state monitor.State, started time.Time) (monitor.Batch, error) {
	return fetch(ctx, repo, state, started)
}

func TestMonitorSeparatesRepositoriesAndCombinesRequests(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cfg := `version: 1
poll_interval: 5m
repositories:
  - id: healthy
    github: owner/healthy
    checkout: healthy
    auth_profile: user
    trusted_ref: refs/heads/main
    enabled: true
  - id: unavailable
    github: owner/unavailable
    checkout: unavailable
    auth_profile: other-user
    trusted_ref: refs/heads/main
    enabled: true
`
	path := filepath.Join(t.TempDir(), "poller.yaml")
	if err := os.WriteFile(path, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	session, err := Open(ctx, path, "")
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	m := session.StartMonitor(ctx)
	defer m.Close()
	started := make(chan string, 6)
	releaseHealthy := make(chan struct{})
	releaseUnavailable := make(chan struct{})
	m.source = testFetcher(func(ctx context.Context, repo config.Repository, _ monitor.State, now time.Time) (monitor.Batch, error) {
		started <- repo.ID
		switch repo.ID {
		case "healthy":
			select {
			case <-releaseHealthy:
				return monitor.Batch{StartedAt: now, Full: true}, nil
			case <-ctx.Done():
				return monitor.Batch{}, ctx.Err()
			}
		default:
			select {
			case <-releaseUnavailable:
				return monitor.Batch{}, errors.New("fixture authentication failure")
			case <-ctx.Done():
				return monitor.Batch{}, ctx.Err()
			}
		}
	})
	receive := func() Observation {
		t.Helper()
		select {
		case result := <-m.Results():
			m.Finish(result)
			return result
		case <-ctx.Done():
			t.Fatal("no poll result")
			return Observation{}
		}
	}
	nextStarted := func() string {
		t.Helper()
		select {
		case repo := <-started:
			return repo
		case <-ctx.Done():
			t.Fatal("poll did not start")
			return ""
		}
	}
	current := session.Current()
	now := time.Now()
	m.Step(current, now)
	if a, b := nextStarted(), nextStarted(); a == b {
		t.Fatal("the two repositories did not start independently")
	}
	m.Request("healthy")
	m.Request("healthy")
	m.Step(current, now.Add(time.Second))
	if !m.slots["healthy"].busy || !m.slots["healthy"].pending {
		t.Fatal("lost the follow-up poll while busy")
	}
	close(releaseHealthy)
	if result := receive(); result.Repository != "healthy" || result.Err != nil {
		t.Fatalf("unavailable repository interfered with the healthy one: %+v", result)
	}
	m.Step(current, now.Add(time.Second))
	if id := nextStarted(); id != "healthy" {
		t.Fatalf("wrong repository polled: %s", id)
	}
	if result := receive(); result.Err != nil {
		t.Fatal(result.Err)
	}
	if slot := m.slots["healthy"]; slot.pending || !slot.periodic.Equal(now.Add(5*time.Minute)) {
		t.Fatalf("poll requests were not coalesced or moved the regular deadline: %+v", slot)
	}
	close(releaseUnavailable)
	if result := receive(); result.Repository != "unavailable" || result.Err == nil {
		t.Fatalf("authentication failure was lost: %+v", result)
	}
	state, err := session.store.MonitorState(ctx, "unavailable", current.Revision)
	if err != nil || state.Failures != 1 || !state.NextRetry.After(now) || !state.Watermark.IsZero() {
		t.Fatalf("failed repository advanced or lost its retry deadline: %+v / %v", state, err)
	}
	m.Request("unavailable")
	m.Step(current, now.Add(time.Second))
	if m.slots["unavailable"].busy {
		t.Fatal("an early request bypassed the backoff")
	}
}
