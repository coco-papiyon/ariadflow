package initializer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/coco-papiyon/ariadflow/examples/standard"
	"github.com/coco-papiyon/ariadflow/internal/config"
	"github.com/coco-papiyon/ariadflow/internal/runner"
	"gopkg.in/yaml.v3"
)

var standardResults = map[string][]outcome{
	"check_prerequisites": {{"completed", "prerequisites_satisfied"}, {"completed", "dependent_prerequisites_satisfied"}, {"waiting", "prerequisites_pending"}},
	"design":              {{"waiting", "design_review_requested"}, {"blocked", "design_blocked"}},
	"develop":             {{"completed", "pr_created"}, {"blocked", "verification_blocked"}, {"waiting", "design_missing"}},
	"pr_review":           {{"completed", "changes_requested"}, {"completed", "merge_ready"}, {"completed", "merged"}, {"waiting", "ci_pending"}, {"waiting", "merge_pending"}},
	"pr_review_fix":       {{"completed", "fix_completed"}, {"blocked", "verification_blocked"}, {"blocked", "fork_not_configured"}},
	"pr_conflict_fix":     {{"completed", "conflict_resolved"}, {"blocked", "verification_blocked"}, {"blocked", "fork_not_configured"}},
}

type workflowDoc struct {
	Workflow struct {
		Name  string
		Input map[string]struct {
			Type     string
			Required bool
		}
	}
	Agents []struct {
		Type, Command string
		Args          []string
	}
	Output map[string]yaml.Node
}

var outcomePattern = regexp.MustCompile(`(?m)^\s*(?:default\s*\{\s*|if\s+[^\r\n]*\{\s*|elseif\s+[^\r\n]*\{\s*)?(?:return\s+|\$[A-Za-z:.]+\s*=\s*)?New-Outcome\s+['"]([a-z_]+)['"]\s+['"]([A-Za-z0-9._-]+)['"]`)
var resultName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

func contract(id string, file proposedFile, p proposal, root *os.Root, m manifest) ([]outcome, error) {
	var doc workflowDoc
	if err := yaml.Unmarshal(file.Body, &doc); err != nil {
		return nil, errors.New("invalid workflow YAML")
	}
	input := doc.Workflow.Input["context_path"]
	if doc.Workflow.Name == "" || input.Type != "string" || !input.Required {
		return nil, errors.New("workflow must declare the required string context_path input")
	}
	for _, key := range []string{"version", "outcome", "code", "message"} {
		if _, ok := doc.Output[key]; !ok {
			return nil, fmt.Errorf("missing workflow result field %s", key)
		}
	}
	var evidence []outcome
	main := p.Files[".conductor/scripts/standard.ps1"]
	deps := p.Files[".conductor/scripts/dependencies.ps1"]
	tools := p.Files[".conductor/scripts/tools.ps1"]
	standardSafe := !file.Custom && !main.Custom && !tools.Custom && (id != "check_prerequisites" || !deps.Custom)
	for _, agent := range doc.Agents {
		if agent.Type != "script" {
			continue
		}
		var refs []string
		if ref := agent.Command; strings.ContainsAny(ref, "/\\:") {
			refs = append(refs, ref)
		}
		for i, arg := range agent.Args {
			if i > 0 && strings.EqualFold(agent.Args[i-1], "-File") || strings.HasPrefix(arg, "./") ||
				strings.HasPrefix(arg, "../") || strings.HasPrefix(arg, ".conductor/") || strings.HasPrefix(arg, "scripts/") {
				refs = append(refs, arg)
			}
		}
		for _, ref := range refs {
			ref = strings.TrimPrefix(ref, "./")
			if !fs.ValidPath(ref) || ref == "." || strings.ContainsAny(ref, "\\:") || strings.HasPrefix(ref, ".git/") {
				return nil, fmt.Errorf("script reference is outside the proposed repository: %q", ref)
			}
			data := p.Files[ref].Body
			if data == nil {
				var err error
				data, err = readText(root, ref)
				if err != nil {
					return nil, fmt.Errorf("script reference not found: %s", ref)
				}
			}
			for _, match := range outcomePattern.FindAllStringSubmatch(string(data), -1) {
				evidence = append(evidence, outcome{match[1], match[2]})
			}
		}
	}
	if standardSafe {
		return append(slices.Clone(standardResults[id]), outcome{"waiting", "codex_usage_limit"}), nil
	}
	literal := outcome{doc.Output["outcome"].Value, doc.Output["code"].Value}
	var options []outcome
	if validOutput(literal) {
		options = append(options, literal)
		evidence = append(evidence, literal)
	}
	for _, check := range m.Results[id] {
		if !validOutput(check) || !slices.Contains(evidence, check) {
			return nil, fmt.Errorf("declared result %s / %s cannot be confirmed in the custom workflow or its scripts", check.Outcome, check.Code)
		}
		options = append(options, check)
	}
	return options, nil
}

func validOutput(item outcome) bool {
	return slices.Contains([]string{"completed", "waiting", "blocked", "noop", "tool_error"}, item.Outcome) && resultName.MatchString(item.Code)
}

func validateContracts(root *os.Root, p proposal, m manifest, c config.Config) error {
	for _, id := range m.Skills {
		if err := validateSkill(id, p.Files[skillPath(id)].Body); err != nil {
			return err
		}
	}
	for _, id := range slices.Sorted(maps.Keys(p.Workflows)) {
		dest := p.Workflows[id]
		results, err := contract(id, p.Files[dest], p, root, m)
		if err != nil {
			return fmt.Errorf("%s: %w", dest, err)
		}
		for _, action := range c.Repositories[0].Workflows[id].OnResult {
			if !slices.Contains(results, outcome{action.Outcome, action.Code}) {
				return fmt.Errorf("%s does not declare the Poller result %s / %s", dest, action.Outcome, action.Code)
			}
		}
	}
	for name, file := range p.Files {
		if path.Ext(name) == ".json" && !json.Valid(file.Body) {
			return fmt.Errorf("%s is not valid JSON", name)
		}
	}
	return nil
}

type projectField struct {
	Owner  string
	Number int
	Name   string
}

func requiredOptions(c config.Config, m manifest) map[projectField][]string {
	fields := make(map[projectField][]string)
	add := func(f projectField, name string) {
		if name != "" && !slices.Contains(fields[f], name) {
			fields[f] = append(fields[f], name)
		}
	}
	for _, r := range c.Repositories {
		var visit func(config.Condition)
		visit = func(w config.Condition) {
			if w.ProjectStatus != nil {
				s := w.ProjectStatus
				add(projectField{s.Owner, s.Number, s.Field}, s.Value)
			}
			for _, child := range w.All {
				visit(child)
			}
			for _, child := range w.Any {
				visit(child)
			}
			if w.Not != nil {
				visit(*w.Not)
			}
		}
		for _, rule := range r.Rules {
			visit(rule.When)
		}
		action := func(s *config.StatusChange) {
			if s == nil {
				return
			}
			f := projectField{s.Owner, s.Number, s.Field}
			add(f, s.Value)
			if s.ExpectedValue != nil {
				add(f, *s.ExpectedValue)
			}
		}
		for _, workflow := range r.Workflows {
			for _, a := range workflow.OnResult {
				action(a.ProjectStatus)
			}
		}
		if r.DesignApproval != nil {
			action(r.DesignApproval.ProjectStatus)
		}
	}
	if p := m.Project; p != nil && slices.Contains(m.Workflows, "check_prerequisites") {
		f := projectField{p.Owner, p.Number, p.Field}
		add(f, p.value("Done"))
		add(f, p.value("Prerequisite Check"))
	}
	return fields
}

func executable(name string) string {
	file, _ := exec.LookPath(name + ".exe")
	return file
}

func externalValidation(ctx context.Context, util, dir string, p proposal, tools map[string]string) ([]string, error) {
	if tools["conductor"] == "" || tools["pwsh"] == "" {
		return nil, errors.New("Conductor v0.1.47 and PowerShell 7 are required for offline validation")
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	env := []string{"PYTHONUTF8=1", "CONDUCTOR_NO_UPDATE_CHECK=1", "CONDUCTOR_HOME=" + filepath.Join(util, "conductor")}
	cmd, err := runner.Tool(ctx, tools["conductor"], util, "", []string{"--version"}, env...)
	if err != nil || cmd.Code != 0 || strings.TrimSpace(string(cmd.Output)) != "Conductor v0.1.47" {
		return nil, errors.New("could not start Conductor v0.1.47 for validation")
	}
	var checked []string
	for _, name := range slices.Sorted(maps.Keys(p.Workflows)) {
		rel := p.Workflows[name]
		result, err := runner.Tool(ctx, tools["conductor"], util, "", []string{"validate", filepath.Join(dir, rel)}, env...)
		if err != nil || result.Code != 0 {
			return checked, fmt.Errorf("conductor validate could not verify %s", rel)
		}
		checked = append(checked, "conductor validate: "+rel)
	}
	parser := filepath.Join(util, "parse-script.ps1")
	const parseScript = `param([string]$InputFile)
$tokens=$null
$errors=$null
[void][System.Management.Automation.Language.Parser]::ParseFile($InputFile,[ref]$tokens,[ref]$errors)
if ($errors.Count) { exit 1 }
exit 0
`
	if err := os.WriteFile(parser, []byte(parseScript), 0o600); err != nil {
		return checked, err
	}
	for _, name := range slices.Sorted(maps.Keys(p.Files)) {
		if path.Ext(name) != ".ps1" {
			continue
		}
		out, err := runner.Tool(ctx, tools["pwsh"], util, "", []string{"-NoLogo", "-NoProfile", "-NonInteractive", "-File", parser, filepath.Join(dir, name)})
		if err != nil || out.Code != 0 {
			return checked, fmt.Errorf("PowerShell syntax check failed for %s", name)
		}
		checked = append(checked, "PowerShell 構文: "+name)
	}
	if err := smokeCheck(ctx, util); err != nil {
		return checked, err
	}
	return append(checked, "Conductor の読み取り専用スモーク: noop / unsupported_target（標準テンプレートの隔離コピー）"), nil
}

func smokeCheck(ctx context.Context, util string) error {
	trusted := filepath.Join(util, "trusted-smoke")
	if err := os.CopyFS(trusted, standard.Files); err != nil {
		return err
	}
	run := filepath.Join(util, "run")
	if err := os.Mkdir(run, 0o700); err != nil {
		return err
	}
	result := runner.Run(ctx, runner.Prepared{Directory: run, Worktree: trusted,
		Workflow: filepath.Join(trusted, workflowPath("design")), LogPath: filepath.Join(run, "workflow.log")},
		runner.Input{Version: 1, RunID: "init-smoke", Repository: runner.Repository{ID: "fixture", FullName: "example/fixture"},
			Target: runner.Target{Kind: "unsupported", Number: 1, NodeID: "fixture"}})
	var body runner.WorkflowResult
	if json.Unmarshal([]byte(result.ResultJSON), &body) != nil || body.Outcome != "noop" || body.Code != "unsupported_target" {
		return errors.New("the trusted Conductor template did not pass the offline smoke test")
	}
	return nil
}
