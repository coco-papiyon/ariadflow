package store

import (
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coco-papiyon/ariadflow/internal/config"
	"github.com/coco-papiyon/ariadflow/internal/monitor"
)

const monitorYAML = `version: 1
repositories:
  - id: one
    github: owner/repo
    checkout: checkout
    enabled: true
    trusted_ref: refs/heads/main
    auth_profile: gh
    workflows:
      work: {path: workflow.yaml}
    rules:
      - id: issues
        enabled: true
        target: issue
        trigger: on_match
        workflow: work
        when:
          project_status: {owner: owner, number: 1, field: Status, value: Ready}
      - id: conflicts
        enabled: true
        target: pull_request
        trigger: on_match
        workflow: work
        when:
          all: [{state: open}, {has_conflicts: true}]
      - id: new-prs
        enabled: true
        target: pull_request
        trigger: on_create
        workflow: work
        when: {state: open}
`

func TestMonitorTransitionsAndReopen(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	filename := filepath.Join(dir, "poller.yaml")
	s := openTestStore(t, dir)
	defer func() { _ = s.Close() }()
	snapshot, err := config.Parse(filename, monitorYAML)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Activate(ctx, filename, snapshot); err != nil {
		t.Fatal(err)
	}
	repo := snapshot.Config.Repositories[0]
	now := time.Now().Add(time.Minute)
	key := monitor.FieldKey(*repo.Rules[0].When.ProjectStatus)
	targets := map[string]monitor.Target{
		"I": {ID: "I", Number: 1, Kind: config.Issue, State: "open", CreatedAt: now.Add(-time.Hour), UpdatedAt: now,
			Statuses: map[string]string{key: "Ready"}},
		"P": {ID: "P", Number: 2, Kind: config.PullRequest, State: "open", CreatedAt: now.Add(-time.Hour), UpdatedAt: now,
			HasConflicts: new(false)},
	}
	commit := func(expected int, full, known bool) {
		t.Helper()
		state, err := s.MonitorState(ctx, repo.ID, snapshot.Revision)
		if err != nil {
			t.Fatal(err)
		}
		n, err := s.CommitPoll(ctx, repo, snapshot.Revision, state.Epoch, monitor.Batch{
			Targets: targets, KnownFields: map[string]bool{key: known}, Full: full, StartedAt: now,
		}, now)
		if err != nil || n != expected {
			t.Fatalf("requested %d, want %d: %v", n, expected, err)
		}
		now = now.Add(time.Minute)
	}
	setIssueStatus := func(value string) {
		target := targets["I"]
		target.Statuses = nil
		if value != "" {
			target.Statuses = map[string]string{key: value}
		}
		targets["I"] = target
	}
	setConflicts := func(value *bool) {
		target := targets["P"]
		target.HasConflicts = value
		targets["P"] = target
	}

	commit(0, true, true) // Existing issue already matches; existing PR is never created again.
	setIssueStatus("")
	setConflicts(nil)
	commit(0, false, false) // Unavailable fields preserve each prior state.
	setIssueStatus("Ready")
	setConflicts(new(true))
	commit(1, false, true)
	targets["new"] = monitor.Target{ID: "new", Number: 3, Kind: config.PullRequest, State: "open", CreatedAt: now, UpdatedAt: now}
	commit(1, false, true)
	commit(0, false, true)
	setIssueStatus("Other")
	setConflicts(new(false))
	commit(0, false, true)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = openTestStore(t, dir)
	if err := s.Activate(ctx, filename, snapshot); err != nil {
		t.Fatal(err)
	}
	setIssueStatus("Ready")
	setConflicts(new(true))
	commit(2, false, true) // True transitions, including recurrent conflicts, survive a restart.
	delete(targets, "I")
	commit(0, true, true)
	var available, state string
	if err := s.db.QueryRow("SELECT availability, state FROM snapshots WHERE node_id = 'I'").Scan(&available, &state); err != nil || available != "missing" || state != "open" {
		t.Fatalf("disappearance treated as closure: %s/%s, %v", available, state, err)
	}
}

func TestPollRollbackAndRuleReactivation(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	filename := filepath.Join(dir, "poller.yaml")
	s := openTestStore(t, dir)
	defer s.Close()
	apply := func(data string) *config.Snapshot {
		t.Helper()
		sn, err := config.Parse(filename, data)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Activate(ctx, filename, sn); err != nil {
			t.Fatal(err)
		}
		return sn
	}
	active := apply(monitorYAML)
	repo := active.Config.Repositories[0]
	old, err := s.MonitorState(ctx, repo.ID, active.Revision)
	if err != nil {
		t.Fatal(err)
	}
	apply(strings.Replace(monitorYAML, "enabled: true", "enabled: false", 1))
	apply(monitorYAML) // Even a return to the same YAML hash has a new activation epoch.
	now := time.Now().Add(time.Minute)
	batch := monitor.Batch{StartedAt: now, Targets: map[string]monitor.Target{
		"P": {ID: "P", Number: 2, State: "open", Kind: config.PullRequest, CreatedAt: now, UpdatedAt: now},
	}}
	if _, err := s.CommitPoll(ctx, repo, active.Revision, old.Epoch, batch, now); !errors.Is(err, ErrStalePoll) {
		t.Fatalf("accepted stale activation: %v", err)
	}
	exec := func(query string) {
		t.Helper()
		if _, err := s.db.Exec(query); err != nil {
			t.Fatal(err)
		}
	}
	exec("CREATE TRIGGER reject_request BEFORE INSERT ON launch_requests BEGIN SELECT raise(ABORT, 'fixture'); END")
	fresh, err := s.MonitorState(ctx, repo.ID, active.Revision)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CommitPoll(ctx, repo, active.Revision, fresh.Epoch, batch, now); err == nil {
		t.Fatal("simulated queue error did not fail the transaction")
	}
	after, err := s.MonitorState(ctx, repo.ID, active.Revision)
	if err != nil || len(after.Targets) != 0 || !after.Watermark.IsZero() {
		t.Fatalf("failed poll leaked state: %+v, %v", after, err)
	}
	exec("DROP TRIGGER reject_request")
	if count, err := s.CommitPoll(ctx, repo, active.Revision, fresh.Epoch, batch, now); err != nil || count != 1 {
		t.Fatalf("could not retry transaction: %d, %v", count, err)
	}
}

func TestUpgradeOriginalSchema(t *testing.T) {
	dir := t.TempDir()
	db, err := sql.Open("sqlite", filepath.Join(dir, "poller.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(initialSchema + "PRAGMA user_version = 1;"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO repositories VALUES ('old', 'owner/existing')"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	s := openTestStore(t, dir)
	defer s.Close()
	var repo string
	if err := s.db.QueryRow("SELECT github FROM repositories WHERE id = 'old'").Scan(&repo); err != nil || repo != "owner/existing" {
		t.Fatalf("migration lost schema 1 state: %q %v", repo, err)
	}
}
