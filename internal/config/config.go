// Package config loads and validates the versioned Poller configuration.
package config

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

const (
	Issue       = "issue"
	PullRequest = "pull_request"
	OnMatch     = "on_match"
	OnCreate    = "on_create"
)

type Config struct {
	Version       int           `yaml:"version"`
	PollInterval  time.Duration `yaml:"poll_interval"`
	ParallelRuns  int           `yaml:"parallel_runs"`
	RunTimeout    time.Duration `yaml:"run_timeout"`
	DataDir       string        `yaml:"data_dir"`
	DashboardAddr string        `yaml:"dashboard_addr"`
	Repositories  []Repository  `yaml:"repositories"`
}

type Repository struct {
	ID                string              `yaml:"id"`
	GitHub            string              `yaml:"github"`
	Checkout          string              `yaml:"checkout"`
	AuthProfile       string              `yaml:"auth_profile"`
	Enabled           bool                `yaml:"enabled"`
	TrustedRef        string              `yaml:"trusted_ref"`
	DesignApproval    *Approval           `yaml:"design_approval,omitempty"`
	Workflows         map[string]Workflow `yaml:"workflows"`
	Rules             []Rule              `yaml:"rules,omitempty"`
	PullRequestIssues map[int]int         `yaml:"pull_request_issues,omitempty"`
}

type Workflow struct {
	Path                   string         `yaml:"path"`
	CodexProfile           string         `yaml:"codex_profile,omitempty"`
	CodexAutoResume        bool           `yaml:"codex_auto_resume,omitempty"`
	CodexResumeMaxAttempts *int           `yaml:"codex_resume_max_attempts,omitempty"`
	OnResult               []ResultAction `yaml:"on_result,omitempty"`
}

type ResultAction struct {
	Outcome     string `yaml:"outcome"`
	Code        string `yaml:"code"`
	TargetScope string `yaml:"target_scope,omitempty"`
	Changes     `yaml:",inline"`
}

type Changes struct {
	AddLabels     []string      `yaml:"add_labels,omitempty"`
	RemoveLabels  []string      `yaml:"remove_labels,omitempty"`
	ProjectStatus *StatusChange `yaml:"project_status,omitempty"`
}

type Approval struct {
	AuthProfile string `yaml:"auth_profile,omitempty"`
	Changes     `yaml:",inline"`
}

type StatusChange struct {
	Owner         string  `yaml:"owner"`
	Number        int     `yaml:"number"`
	Field         string  `yaml:"field"`
	Value         string  `yaml:"value"`
	ExpectedValue *string `yaml:"expected_value,omitempty"`
}

type ProjectStatus struct {
	Owner  string `yaml:"owner"`
	Number int    `yaml:"number"`
	Field  string `yaml:"field"`
	Value  string `yaml:"value"`
}

type Rule struct {
	ID       string    `yaml:"id"`
	Enabled  bool      `yaml:"enabled"`
	Target   string    `yaml:"target"`
	When     Condition `yaml:"when"`
	Trigger  string    `yaml:"trigger"`
	Workflow string    `yaml:"workflow"`
}

type Condition struct {
	All           []Condition    `yaml:"all,omitempty"`
	Any           []Condition    `yaml:"any,omitempty"`
	Not           *Condition     `yaml:"not,omitempty"`
	Label         *string        `yaml:"label,omitempty"`
	Assignee      *string        `yaml:"assignee,omitempty"`
	Title         *string        `yaml:"title,omitempty"`
	State         *string        `yaml:"state,omitempty"`
	ProjectStatus *ProjectStatus `yaml:"project_status,omitempty"`
	HasConflicts  *bool          `yaml:"has_conflicts,omitempty"`
}

// Snapshot is a validated version. Consumers treat its configuration as read-only.
type Snapshot struct {
	Revision string
	YAML     string
	Config   Config
	Warnings []string
}

func Load(path string) (*Snapshot, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return Parse(path, string(data))
}

func Parse(filename, data string) (*Snapshot, error) {
	cfg := Config{
		PollInterval:  5 * time.Minute,
		ParallelRuns:  1,
		RunTimeout:    60 * time.Minute,
		DataDir:       "data",
		DashboardAddr: "127.0.0.1:8080",
	}
	decoder := yaml.NewDecoder(strings.NewReader(data))
	decoder.KnownFields(true)
	if err := decoder.Decode(&cfg); err != nil {
		return nil, yamlError(err)
	}
	var extra yaml.Node
	switch err := decoder.Decode(&extra); {
	case errors.Is(err, io.EOF):
	case err != nil:
		return nil, yamlError(err)
	default:
		return nil, errors.New("configuration must contain one YAML document")
	}
	absolute, err := filepath.Abs(filename)
	if err != nil {
		return nil, fmt.Errorf("resolve configuration path: %w", err)
	}
	warnings, err := cfg.validate(filepath.Dir(absolute))
	if err != nil {
		return nil, err
	}
	return &Snapshot{
		Revision: fmt.Sprintf("%x", sha256.Sum256([]byte(data))),
		YAML:     data,
		Config:   cfg,
		Warnings: warnings,
	}, nil
}

var yamlLine = regexp.MustCompile(`\bline [0-9]+\b`)

func yamlError(err error) error {
	// The YAML decoder can include input values in its errors.
	if line := yamlLine.FindString(err.Error()); line != "" {
		return fmt.Errorf("invalid YAML configuration at %s", line)
	}
	return errors.New("invalid or empty YAML configuration")
}
