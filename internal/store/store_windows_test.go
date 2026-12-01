package store

import (
	"bufio"
	"context"
	"database/sql"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coco-papiyon/ariadflow/internal/config"
)

const repositoryYAML = `version: 1
repositories:
  - id: one
    github: owner/repo
    checkout: checkout
    trusted_ref: refs/heads/main
    auth_profile: gh
`

func openTestStore(t *testing.T, dir string) *Store {
	t.Helper()
	s, err := Open(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestMigrateAndReopen(t *testing.T) {
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "日本語 # data")
	filename := filepath.Join(dir, "poller.yaml")
	s := openTestStore(t, dir)
	t.Cleanup(func() {
		if s != nil {
			_ = s.Close()
		}
	})
	snapshot, err := config.Parse(filename, repositoryYAML)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Activate(ctx, filename, snapshot); err != nil {
		t.Fatal(err)
	}
	replacement, err := config.Parse(filename, strings.Replace(repositoryYAML, "owner/repo", "owner/different", 1))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Activate(ctx, filename, replacement); err == nil {
		t.Fatal("a repository ID was reassigned to a different GitHub repository")
	}
	execSQL := func(statement string, args ...any) {
		t.Helper()
		if _, err := s.db.ExecContext(ctx, statement, args...); err != nil {
			t.Fatal(err)
		}
	}
	execSQL(`INSERT INTO launch_requests(id, repository_id, target_node_id, target_kind,
		config_revision, workflow_id, trigger_kind, requested_at, reason)
		VALUES ('request', 'one', 'node', 'issue', ?, 'design', 'manual', '2026-12-01T00:00:00Z', 'manual')`, snapshot.Revision)
	execSQL(`INSERT INTO runs(id, request_id, repository_id, target_node_id, config_revision, state, started_at)
		VALUES ('run', 'request', 'one', 'node', ?, 'running', '2026-12-01T00:00:00Z')`, snapshot.Revision)
	execSQL("PRAGMA application_id = 0") // Emulate a database created before application identification.

	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = nil
	s = openTestStore(t, dir)
	active, err := s.Active(ctx, filename)
	if err != nil || active.Revision != snapshot.Revision {
		t.Fatalf("reopened wrong active configuration: %v, %v", active, err)
	}
	var state, revision string
	if err := s.db.QueryRowContext(ctx, "SELECT state, config_revision FROM runs WHERE id = 'run'").
		Scan(&state, &revision); err != nil || state != "running" || revision != snapshot.Revision {
		t.Fatalf("reopened wrong run state: %q %q %v", state, revision, err)
	}
	var version, id, configCount int
	if err := s.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil || version != 1 {
		t.Fatalf("schema version %d: %v", version, err)
	}
	if err := s.db.QueryRowContext(ctx, "PRAGMA application_id").Scan(&id); err != nil || id != applicationID {
		t.Fatalf("legacy database application ID %d: %v", id, err)
	}
	if err := s.db.QueryRowContext(ctx, "SELECT count(*) FROM config_revisions").Scan(&configCount); err != nil || configCount != 1 {
		t.Fatalf("failed activation was persisted: %d %v", configCount, err)
	}
}

func TestOpenPreservesUnrelatedDatabase(t *testing.T) {
	for _, schema := range []string{
		"PRAGMA user_version = 0",
		"PRAGMA user_version = 1",
		"PRAGMA application_id = 12345",
	} {
		t.Run(schema, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "poller.sqlite")
			db, err := sql.Open("sqlite", path)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if _, err := db.Exec("CREATE TABLE other (name TEXT); INSERT INTO other VALUES ('preserve me'); " + schema); err != nil {
				t.Fatal(err)
			}
			if store, err := Open(t.Context(), dir); err == nil {
				_ = store.Close()
				t.Fatal("opened an unrelated database")
			}
			var mode, name string
			if err := db.QueryRow("PRAGMA journal_mode").Scan(&mode); err != nil || mode != "delete" {
				t.Fatalf("unrelated database journal mode: %q, %v", mode, err)
			}
			if err := db.QueryRow("SELECT name FROM other").Scan(&name); err != nil || name != "preserve me" {
				t.Fatalf("unrelated database contents: %q, %v", name, err)
			}
		})
	}
}

func TestRequestDeduplicationAndRunExclusion(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	s := openTestStore(t, dir)
	defer s.Close()
	path := filepath.Join(dir, "poller.yaml")
	snapshot, err := config.Parse(path, repositoryYAML)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Activate(ctx, path, snapshot); err != nil {
		t.Fatal(err)
	}

	add := func(id, rule, trigger string, transition any) error {
		_, err := s.db.ExecContext(ctx, `INSERT INTO launch_requests(id, repository_id, target_node_id,
			target_kind, config_revision, workflow_id, trigger_kind, rule_id, transition_no, detected_at,
			requested_at, reason) VALUES (?, 'one', 'node', 'pull_request', ?, 'review', ?, ?, ?, 'now', 'now', 'test')`,
			id, snapshot.Revision, trigger, rule, transition)
		return err
	}
	for _, item := range []struct {
		id, rule, trigger string
		transition        any
		accepted          bool
	}{
		{"first", "x", "on_match", 1, true},
		{"duplicate", "x", "on_match", 1, false},
		{"next", "x", "on_match", 2, true},
		{"other", "y", "on_match", 1, true},
		{"created", "x", "on_create", nil, true},
		{"created-duplicate", "x", "on_create", nil, false},
		{"missing-transition", "x", "on_match", nil, false},
	} {
		if err := add(item.id, item.rule, item.trigger, item.transition); (err == nil) != item.accepted {
			t.Fatalf("add %s: %v", item.id, err)
		}
	}
	start := func(id, request, target string) error {
		_, err := s.db.ExecContext(ctx, `INSERT INTO runs(id, request_id, repository_id,
			target_node_id, config_revision, state, started_at)
			VALUES (?, ?, 'one', ?, ?, 'running', 'now')`, id, request, target, snapshot.Revision)
		return err
	}
	if err := start("wrong-target", "first", "wrong"); err == nil {
		t.Fatal("request and run target differed")
	}
	if err := start("first-run", "first", "node"); err != nil {
		t.Fatal(err)
	}
	if err := start("second-run", "next", "node"); err == nil {
		t.Fatal("second run on the same target started")
	}
	if _, err := s.db.ExecContext(ctx, "UPDATE runs SET state = 'interrupted', needs_confirmation = 1"); err != nil {
		t.Fatal(err)
	}
	if err := start("second-run", "next", "node"); err == nil {
		t.Fatal("second run started while confirmation was pending")
	}
	if _, err := s.db.ExecContext(ctx, "UPDATE runs SET needs_confirmation = 0"); err != nil {
		t.Fatal(err)
	}
	if err := start("second-run", "next", "node"); err != nil {
		t.Fatal(err)
	}
}

func TestProcessLockReleasedAfterTermination(t *testing.T) {
	if dir := os.Getenv("ARIADFLOW_TEST_LOCK_DIR"); dir != "" {
		s := openTestStore(t, dir)
		defer s.Close()
		_, _ = os.Stdout.WriteString("lock acquired\n")
		time.Sleep(15 * time.Second)
		return
	}
	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestProcessLockReleasedAfterTermination$")
	cmd.Env = append(os.Environ(), "ARIADFLOW_TEST_LOCK_DIR="+dir)
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}()
	line, err := bufio.NewReader(pipe).ReadString('\n')
	if err != nil || strings.TrimSpace(line) != "lock acquired" {
		t.Fatalf("child did not acquire data directory: %q %v", line, err)
	}
	if s, err := Open(ctx, dir); !errors.Is(err, ErrDataDirInUse) {
		if s != nil {
			_ = s.Close()
		}
		t.Fatalf("second process got the data directory: %v", err)
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	s := openTestStore(t, dir)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
}
