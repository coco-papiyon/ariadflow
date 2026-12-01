package config

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

var (
	idPattern     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
	repoPattern   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]*/[A-Za-z0-9_.-]+$`)
	refCharacters = regexp.MustCompile(`[\x00-\x20\x7f~^:?*\[\\]`)
	windowsDevice = regexp.MustCompile(`(?i)^(?:CON|PRN|AUX|NUL|CONIN\$|CONOUT\$|(?:COM|LPT)[1-9¹²³])$`)
)

func (cfg *Config) validate(base string) ([]string, error) {
	if cfg.Version != 1 {
		return nil, errors.New("version must be 1")
	}
	if cfg.PollInterval <= 0 || cfg.ParallelRuns <= 0 || cfg.RunTimeout <= 0 {
		return nil, errors.New("poll_interval, parallel_runs and run_timeout must be positive")
	}
	dataDir, err := resolvePath(base, cfg.DataDir)
	if err != nil {
		return nil, fmt.Errorf("data_dir: %w", err)
	}
	cfg.DataDir = dataDir
	host, port, err := net.SplitHostPort(cfg.DashboardAddr)
	portNumber, portErr := strconv.ParseUint(port, 10, 16)
	if err != nil || portErr != nil || portNumber == 0 || !net.ParseIP(host).IsLoopback() {
		return nil, errors.New("dashboard_addr must use a loopback IP address and a valid port")
	}

	ids := make(map[string]bool)
	githubNames := make(map[string]bool)
	checkouts := make(map[string]bool)
	var warnings []string
	for i := range cfg.Repositories {
		repo := &cfg.Repositories[i]
		where := fmt.Sprintf("repositories[%d]", i)
		if err := repo.validate(base); err != nil {
			return nil, fmt.Errorf("%s: %w", where, err)
		}
		github := strings.ToLower(repo.GitHub)
		checkout := strings.ToLower(repo.Checkout)
		if ids[repo.ID] || githubNames[github] || checkouts[checkout] {
			return nil, fmt.Errorf("%s: duplicate repository ID, GitHub repository, or checkout", where)
		}
		ids[repo.ID], githubNames[github], checkouts[checkout] = true, true, true
		warnings = append(warnings, repo.resultWarnings()...)
	}
	return warnings, nil
}

func resolvePath(base, value string) (string, error) {
	if strings.TrimSpace(value) == "" || strings.ContainsRune(value, 0) {
		return "", errors.New("must be a nonempty filesystem path")
	}
	if !filepath.IsAbs(value) {
		if filepath.VolumeName(value) != "" || os.IsPathSeparator(value[0]) {
			return "", errors.New("use a full drive path or a path relative to the YAML file")
		}
		value = filepath.Join(base, value)
	}
	value = filepath.Clean(value)
	if resolved, err := filepath.EvalSymlinks(value); err == nil {
		value = resolved
	}
	return value, nil
}

func (repo *Repository) validate(base string) error {
	if !idPattern.MatchString(repo.ID) || !repoPattern.MatchString(repo.GitHub) ||
		strings.HasSuffix(repo.GitHub, "/.") || strings.HasSuffix(repo.GitHub, "/..") {
		return errors.New("id and github (owner/name) must be valid identifiers")
	}
	if !idPattern.MatchString(repo.AuthProfile) {
		return errors.New("auth_profile must name an external authentication profile")
	}
	if !validRef(repo.TrustedRef) {
		return errors.New("trusted_ref must be a full Git ref under refs/")
	}
	for pr, issue := range repo.PullRequestIssues {
		if pr <= 0 || issue < 0 || pr == issue {
			return errors.New("pull_request_issues maps positive PR numbers to an Issue number or 0 for a standalone PR")
		}
	}
	checkout, err := resolvePath(base, repo.Checkout)
	if err != nil {
		return fmt.Errorf("checkout: %w", err)
	}
	repo.Checkout = checkout
	if repo.DesignApproval != nil {
		if err := repo.DesignApproval.validate(); err != nil {
			return fmt.Errorf("design_approval: %w", err)
		}
		if profile := repo.DesignApproval.AuthProfile; profile != "" && !idPattern.MatchString(profile) {
			return errors.New("design_approval.auth_profile must name an authentication profile")
		}
	}
	for _, id := range slices.Sorted(maps.Keys(repo.Workflows)) {
		if !idPattern.MatchString(id) {
			return errors.New("invalid workflow ID")
		}
		workflow := repo.Workflows[id]
		if err := workflow.validate(); err != nil {
			return fmt.Errorf("workflows.%s: %w", id, err)
		}
		repo.Workflows[id] = workflow
	}

	seen := make(map[string]bool)
	for i, rule := range repo.Rules {
		if !idPattern.MatchString(rule.ID) || seen[rule.ID] {
			return fmt.Errorf("rules[%d]: invalid or duplicate rule ID", i)
		}
		seen[rule.ID] = true
		if err := rule.validate(repo.Workflows); err != nil {
			return fmt.Errorf("rules.%s: %w", rule.ID, err)
		}
	}
	return nil
}

func validRef(value string) bool {
	if !strings.HasPrefix(value, "refs/") || strings.Contains(value, "..") ||
		strings.Contains(value, "@{") || strings.HasSuffix(value, ".") || refCharacters.MatchString(value) {
		return false
	}
	for _, part := range strings.Split(value, "/") {
		if part == "" || strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".lock") {
			return false
		}
	}
	return true
}

func (workflow *Workflow) validate() error {
	if workflow.Path == "." || !fs.ValidPath(workflow.Path) ||
		strings.ContainsAny(workflow.Path, "\\:<>|\"?*") {
		return errors.New("path must be relative to the checkout, with no parent traversal")
	}
	for _, part := range strings.Split(workflow.Path, "/") {
		base, _, _ := strings.Cut(part, ".")
		if strings.TrimRight(part, ". ") != part || strings.EqualFold(part, ".git") ||
			windowsDevice.MatchString(strings.TrimRight(base, " ")) ||
			strings.IndexFunc(part, func(r rune) bool { return r < 32 }) >= 0 {
			return errors.New("path contains an invalid Windows path component")
		}
	}
	if workflow.CodexProfile != "" || workflow.CodexAutoResume {
		if !idPattern.MatchString(workflow.CodexProfile) {
			return errors.New("codex_profile must name an execution profile")
		}
	}
	if workflow.CodexResumeMaxAttempts == nil {
		workflow.CodexResumeMaxAttempts = new(int)
		*workflow.CodexResumeMaxAttempts = 3
	} else if *workflow.CodexResumeMaxAttempts <= 0 {
		return errors.New("codex_resume_max_attempts must be positive")
	}
	seen := make(map[[2]string]bool)
	for i, action := range workflow.OnResult {
		key := [2]string{action.Outcome, action.Code}
		if seen[key] {
			return fmt.Errorf("on_result[%d]: duplicate outcome and code", i)
		}
		seen[key] = true
		if err := action.validate(); err != nil {
			return fmt.Errorf("on_result[%d]: %w", i, err)
		}
	}
	return nil
}

func (action ResultAction) validate() error {
	switch action.Outcome {
	case "completed", "waiting", "blocked":
	default:
		return errors.New("outcome must be completed, waiting, or blocked")
	}
	if !idPattern.MatchString(action.Code) {
		return errors.New("invalid result code")
	}
	switch action.TargetScope {
	case "":
	case "dependent_issues":
		if action.Outcome != "completed" || action.ProjectStatus == nil ||
			action.ProjectStatus.ExpectedValue == nil || len(action.AddLabels)+len(action.RemoveLabels) != 0 {
			return errors.New("dependent_issues requires completed and only a project_status with expected_value")
		}
	default:
		return errors.New("invalid target_scope")
	}
	return action.Changes.validate()
}

func (changes Changes) validate() error {
	if len(changes.AddLabels)+len(changes.RemoveLabels) == 0 && changes.ProjectStatus == nil {
		return errors.New("at least one label or Project Status change is required")
	}
	seen := make(map[string]bool)
	for _, list := range [][]string{changes.AddLabels, changes.RemoveLabels} {
		for _, label := range list {
			key := strings.ToLower(label)
			if !nonblank(label) || seen[key] {
				return errors.New("blank, duplicate, or conflicting label change")
			}
			seen[key] = true
		}
	}
	if status := changes.ProjectStatus; status != nil {
		if !validStatus(status.Owner, status.Number, status.Field, status.Value) ||
			(status.ExpectedValue != nil && !nonblank(*status.ExpectedValue)) {
			return errors.New("project_status requires an owner, positive number, field and nonblank values")
		}
	}
	return nil
}

func (rule Rule) validate(workflows map[string]Workflow) error {
	if _, ok := workflows[rule.Workflow]; !ok {
		return errors.New("workflow must refer to a registered workflow")
	}
	if rule.Target != Issue && rule.Target != PullRequest {
		return errors.New("target must be issue or pull_request")
	}
	if rule.Trigger != OnMatch && (rule.Trigger != OnCreate || rule.Target != PullRequest) {
		return errors.New("trigger must be on_match, or on_create for pull_request")
	}
	return rule.When.validate(rule.Target)
}

func (condition Condition) validate(target string) error {
	count := 0
	for _, present := range []bool{
		condition.All != nil, condition.Any != nil, condition.Not != nil, condition.Label != nil,
		condition.Assignee != nil, condition.Title != nil, condition.State != nil,
		condition.ProjectStatus != nil, condition.HasConflicts != nil,
	} {
		if present {
			count++
		}
	}
	if count != 1 {
		return errors.New("each when expression must have exactly one operator or condition")
	}
	for _, group := range [][]Condition{condition.All, condition.Any} {
		if group != nil && len(group) == 0 {
			return errors.New("all and any require at least one condition")
		}
		for _, child := range group {
			if err := child.validate(target); err != nil {
				return err
			}
		}
	}
	if condition.Not != nil {
		return condition.Not.validate(target)
	}
	for _, value := range []*string{condition.Label, condition.Assignee, condition.Title} {
		if value != nil && !nonblank(*value) {
			return errors.New("label, assignee, and title conditions must be nonblank")
		}
	}
	if condition.State != nil && *condition.State != "open" && *condition.State != "closed" {
		return errors.New("state must be open or closed")
	}
	if status := condition.ProjectStatus; status != nil &&
		!validStatus(status.Owner, status.Number, status.Field, status.Value) {
		return errors.New("invalid project_status condition")
	}
	if condition.HasConflicts != nil && target != PullRequest {
		return errors.New("has_conflicts is available for pull_request only")
	}
	return nil
}

func validStatus(owner string, number int, field, value string) bool {
	return idPattern.MatchString(owner) && number > 0 && nonblank(field) && nonblank(value)
}

func nonblank(value string) bool {
	return strings.TrimSpace(value) != "" && !strings.ContainsRune(value, 0)
}
