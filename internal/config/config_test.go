package config

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const validYAML = `version: 1
repositories:
  - id: example
    github: owner/repo
    checkout: checkout
    trusted_ref: refs/remotes/origin/main
    auth_profile: gh-default
    workflows:
      build:
        path: .conductor/build.yaml
        codex_profile: dev
        codex_auto_resume: true
    rules:
      - id: mergeable
        enabled: true
        target: pull_request
        workflow: build
        trigger: on_create
        when:
          all:
            - has_conflicts: false
            - not:
                any:
                  - label: blocked
                  - state: closed
`

func TestParseDefaultsAndExplicitFalse(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings", "poller.yaml")
	snapshot, err := Parse(path, validYAML)
	if err != nil {
		t.Fatal(err)
	}
	cfg := snapshot.Config
	repo := cfg.Repositories[0]
	if cfg.DataDir != filepath.Join(filepath.Dir(path), "data") ||
		cfg.PollInterval != 5*time.Minute || cfg.ParallelRuns != 1 ||
		repo.Checkout != filepath.Join(filepath.Dir(path), "checkout") || repo.Enabled {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}
	if value := repo.Rules[0].When.All[0].HasConflicts; value == nil || *value {
		t.Fatal("explicit false conflict condition was lost")
	}
	if attempts := repo.Workflows["build"].CodexResumeMaxAttempts; attempts == nil || *attempts != 3 {
		t.Fatal("missing resume default")
	}
	changed, err := Parse(path, validYAML+"# new revision\n")
	if err != nil || changed.Revision == snapshot.Revision {
		t.Fatalf("edit did not change the revision: %v", err)
	}
}

func TestParseRejectsInvalidSettings(t *testing.T) {
	for _, tc := range []struct{ name, from, to, want string }{
		{"new schema", "version: 1", "version: 2", "version"},
		{"unknown field", "version: 1", "version: 1\ntoken: hidden-token", "invalid YAML"},
		{"duplicate workflow key", "      build:", "      build: {}\n      build:", "invalid YAML"},
		{"workflow traversal", ".conductor/build.yaml", "../build.yaml", "path"},
		{"invalid ref", "refs/remotes/origin/main", "refs/heads/../main", "trusted_ref"},
		{"missing workflow", "workflow: build", "workflow: missing", "registered workflow"},
		{"issue create", "target: pull_request", "target: issue", "trigger"},
		{"issue conflicts", "target: pull_request\n        workflow: build\n        trigger: on_create",
			"target: issue\n        workflow: build\n        trigger: on_match", "has_conflicts"},
		{"codex missing profile", "        codex_profile: dev\n", "", "codex_profile"},
		{"codex explicit zero", "        codex_auto_resume: true", "        codex_auto_resume: true\n        codex_resume_max_attempts: 0", "positive"},
		{"public dashboard", "version: 1", "version: 1\ndashboard_addr: 0.0.0.0:8080", "loopback"},
		{"second document", validYAML, validYAML + "---\nversion: 1\n", "one YAML document"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse("poller.yaml", strings.Replace(validYAML, tc.from, tc.to, 1))
			if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "hidden-token") {
				t.Fatalf("got %v, want %q without raw input", err, tc.want)
			}
		})
	}
}

func TestResultActionsAndCycleWarnings(t *testing.T) {
	data := `version: 1
repositories:
  - id: one
    github: owner/repo
    checkout: checkout
    auth_profile: gh
    trusted_ref: refs/heads/main
    workflows:
      a:
        path: a.yaml
        on_result:
          - outcome: completed
            code: a_done
            add_labels: [b]
            remove_labels: [a]
      b:
        path: b.yaml
        on_result:
          - outcome: waiting
            code: b_done
            add_labels: [a]
            remove_labels: [b]
    rules:
      - id: start-a
        enabled: true
        target: issue
        trigger: on_match
        workflow: a
        when:
          label: a
      - id: start-b
        enabled: true
        target: issue
        trigger: on_match
        workflow: b
        when:
          all:
            - label: b
            - not: {label: a}
`
	snapshot, err := Parse("poller.yaml", data)
	if err != nil {
		t.Fatal(err)
	}
	warnings := strings.Join(snapshot.Warnings, "\n")
	if !strings.Contains(warnings, "possible cycle") || !strings.Contains(warnings, "use completed") {
		t.Fatalf("missing warnings: %q", warnings)
	}
	duplicate := strings.Replace(data, "            remove_labels: [a]",
		"            remove_labels: [a]\n          - outcome: completed\n            code: a_done\n            add_labels: [c]", 1)
	if _, err := Parse("poller.yaml", duplicate); err == nil || !strings.Contains(err.Error(), "duplicate outcome") {
		t.Fatalf("unexpected duplicate action result: %v", err)
	}
	impossible := strings.Replace(data, "            - not: {label: a}", "            - label: a", 1)
	snapshot, err = Parse("poller.yaml", impossible)
	if err != nil || (snapshot != nil && strings.Contains(strings.Join(snapshot.Warnings, " "), "possible cycle")) {
		t.Fatalf("reported an impossible transition: %v, %v", snapshot, err)
	}
	// The result can still activate start-a when workflow b is only run manually.
	manual := strings.SplitN(data, "      - id: start-b", 2)[0]
	snapshot, err = Parse("poller.yaml", manual)
	if err != nil || len(snapshot.Warnings) != 1 || !strings.Contains(snapshot.Warnings[0], "use completed") {
		t.Fatalf("missing next-stage warning for manually run workflow: %v, %v", snapshot, err)
	}
}
