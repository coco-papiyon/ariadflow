package initializer

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/coco-papiyon/ariadflow/examples/standard"
	"github.com/coco-papiyon/ariadflow/internal/config"
	"gopkg.in/yaml.v3"
)

type project struct {
	Owner    string            `yaml:"owner"`
	Number   int               `yaml:"number"`
	Field    string            `yaml:"field"`
	Statuses map[string]string `yaml:"statuses"`
}

type outcome struct {
	Outcome string `yaml:"outcome"`
	Code    string `yaml:"code"`
}

type manifest struct {
	Present     bool                 `yaml:"-"`
	Version     int                  `yaml:"version"`
	Skills      []string             `yaml:"skills"`
	Workflows   []string             `yaml:"workflows"`
	ReuseSkills []string             `yaml:"reuse_skills"`
	BaseBranch  string               `yaml:"base_branch"`
	Verify      []string             `yaml:"verify"`
	Project     *project             `yaml:"project"`
	Results     map[string][]outcome `yaml:"results"`
}

var defaultSkills = []string{"design", "develop", "review"}
var defaultWorkflows = []string{"check_prerequisites", "design", "develop", "pr_review", "pr_review_fix", "pr_conflict_fix"}
var idPattern = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,62}$`)
var reserved = regexp.MustCompile(`^(con|prn|aux|nul|com[0-9]|lpt[0-9])$`)
var standardStatuses = []string{"Prerequisite Check", "Done", "Design Ready", "Design Review", "Design Approved", "PR Created", "Blocked", "PR Review", "Changes Requested", "Merge Ready", "Merged", "Fix Completed", "Conflict Resolved"}

func validID(s string) bool { return idPattern.MatchString(s) && !reserved.MatchString(s) }

func decodeYAML(data []byte, out any) error {
	d := yaml.NewDecoder(bytes.NewReader(data))
	d.KnownFields(true)
	if err := d.Decode(out); err != nil {
		return err
	}
	var extra yaml.Node
	if err := d.Decode(&extra); !errors.Is(err, io.EOF) {
		return errors.New("expected one YAML document")
	}
	return nil
}

func loadManifest(root *os.Root) (manifest, error) {
	m := manifest{Version: 1, Skills: defaultSkills, Workflows: defaultWorkflows}
	data, err := readText(root, customization+"init.yaml")
	if errors.Is(err, fs.ErrNotExist) {
		return m, nil
	}
	if err != nil {
		return m, err
	}
	if err := decodeYAML(data, &m); err != nil {
		return m, errors.New("invalid .conductor/init/init.yaml")
	}
	m.Present = true
	if m.Version != 1 || len(m.Workflows) == 0 || len(m.Workflows) > 24 || len(m.Skills)+len(m.ReuseSkills) > 32 {
		return m, errors.New("init.yaml requires version 1 and a bounded list with at least one workflow")
	}
	for _, list := range [][]string{append(slices.Clone(m.Skills), m.ReuseSkills...), m.Workflows, m.Verify} {
		seen := make(map[string]bool)
		for _, id := range list {
			if !validID(id) || seen[id] {
				return m, fmt.Errorf("invalid or duplicated init identifier: %q", id)
			}
			seen[id] = true
		}
	}
	for _, id := range append(slices.Clone(m.Skills), m.ReuseSkills...) {
		if strings.ContainsRune(id, '_') {
			return m, errors.New("skill names must use lowercase letters, digits and hyphens")
		}
	}
	if p := m.Project; p != nil {
		if p.Number < 1 || p.Number > 2147483647 {
			return m, errors.New("project requires a positive Project number")
		}
		if p.Owner != "" && !regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]*$`).MatchString(p.Owner) {
			return m, errors.New("invalid project owner")
		}
		if p.Field == "" {
			p.Field = "Status"
		}
		for key, value := range p.Statuses {
			if !slices.Contains(standardStatuses, key) || strings.TrimSpace(value) == "" {
				return m, fmt.Errorf("unknown status or empty replacement: %q", key)
			}
		}
	}
	for key := range m.Results {
		if !slices.Contains(m.Workflows, key) {
			return m, fmt.Errorf("results refers to an unselected workflow: %q", key)
		}
	}
	return m, nil
}

type proposedFile struct {
	Body   []byte
	Source string
	Custom bool
}

type proposal struct {
	Files     map[string]proposedFile
	Workflows map[string]string
	Reused    []string
}

func workflowPath(id string) string {
	return ".conductor/workflows/" + strings.ReplaceAll(id, "_", "-") + ".yaml"
}
func skillPath(id string) string { return ".agents/skills/" + id + "/SKILL.md" }

func (p proposal) choose(root *os.Root, source, dest string) error {
	data, err := readText(root, customization+source)
	if err == nil {
		p.Files[dest] = proposedFile{data, customization + source, true}
		return nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	data, err = standard.Files.ReadFile(dest)
	if err != nil {
		return fmt.Errorf("no standard or custom template for %s", dest)
	}
	p.Files[dest] = proposedFile{data, "標準テンプレート", false}
	return nil
}

func assemble(root *os.Root, m manifest) (proposal, error) {
	p := proposal{Files: make(map[string]proposedFile), Workflows: make(map[string]string)}
	for _, id := range m.Skills {
		if err := p.choose(root, "skills/"+id+"/SKILL.md", skillPath(id)); err != nil {
			return p, err
		}
	}
	for _, id := range m.ReuseSkills {
		file := skillPath(id)
		data, err := readText(root, file)
		if err != nil {
			return p, fmt.Errorf("reused skill %s: %w", file, err)
		}
		if err := validateSkill(id, data); err != nil {
			return p, err
		}
		p.Reused = append(p.Reused, file)
	}
	for _, id := range m.Workflows {
		file := workflowPath(id)
		if _, exists := p.Files[file]; exists {
			return p, fmt.Errorf("workflow IDs share the destination %s", file)
		}
		if err := p.choose(root, "workflows/"+id+".yaml", file); err != nil {
			return p, err
		}
		p.Workflows[id] = file
	}
	for _, name := range []string{"standard.ps1", "tools.ps1", "dependencies.ps1"} {
		if err := p.choose(root, "scripts/"+name, ".conductor/scripts/"+name); err != nil {
			return p, err
		}
	}
	dir := customization + "scripts"
	if stat, err := root.Lstat(dir); err == nil && stat.IsDir() {
		list, err := root.Open(dir)
		if err != nil {
			return p, err
		}
		entries, err := list.ReadDir(33)
		_ = list.Close()
		if err != nil && !errors.Is(err, io.EOF) {
			return p, err
		}
		if len(entries) > 32 {
			return p, errors.New("too many custom scripts")
		}
		for _, entry := range entries {
			name := entry.Name()
			ext := path.Ext(name)
			if !validID(strings.TrimSuffix(name, ext)) || !slices.Contains([]string{".ps1", ".py", ".js", ".mjs", ".json", ".md", ".sh"}, ext) {
				return p, fmt.Errorf("unsupported script path: %q", name)
			}
			if err := p.choose(root, "scripts/"+name, ".conductor/scripts/"+name); err != nil {
				return p, err
			}
		}
	} else if err == nil || !errors.Is(err, fs.ErrNotExist) {
		return p, errors.New("custom scripts must be in a regular directory")
	}
	data, err := standard.Files.ReadFile(".conductor/decision.schema.json")
	if err != nil {
		return p, err
	}
	p.Files[".conductor/decision.schema.json"] = proposedFile{data, "標準テンプレート", false}
	return p, nil
}

func (p *project) value(name string) string {
	if p != nil && p.Statuses[name] != "" {
		return p.Statuses[name]
	}
	return name
}

func configureCondition(c *config.Condition, p *project) {
	for i := range c.All {
		configureCondition(&c.All[i], p)
	}
	for i := range c.Any {
		configureCondition(&c.Any[i], p)
	}
	if c.Not != nil {
		configureCondition(c.Not, p)
	}
	if c.ProjectStatus != nil {
		if p == nil {
			c.Label = new(statusLabel(c.ProjectStatus.Value))
			c.ProjectStatus = nil
		} else {
			c.ProjectStatus.Owner, c.ProjectStatus.Number, c.ProjectStatus.Field = p.Owner, p.Number, p.Field
			c.ProjectStatus.Value = p.value(c.ProjectStatus.Value)
		}
	}
}

func statusLabel(name string) string { return strings.ReplaceAll(strings.ToLower(name), " ", "-") }

func configureChanges(c *config.Changes, p *project) {
	s := c.ProjectStatus
	if s == nil {
		return
	}
	if p == nil {
		c.AddLabels = append(c.AddLabels, statusLabel(s.Value))
		if s.ExpectedValue != nil {
			c.RemoveLabels = append(c.RemoveLabels, statusLabel(*s.ExpectedValue))
		}
		c.ProjectStatus = nil
		return
	}
	s.Owner, s.Number, s.Field = p.Owner, p.Number, p.Field
	s.Value = p.value(s.Value)
	if s.ExpectedValue != nil {
		s.ExpectedValue = new(p.value(*s.ExpectedValue))
	}
}

type identity struct {
	ID, Name, Checkout, AuthProfile, CodexProfile, Branch string
	AutoResume                                            bool
}

func (p proposal) pollerConfig(root *os.Root, m manifest, id identity) (config.Config, string, error) {
	c := config.Config{PollInterval: 5 * time.Minute, ParallelRuns: 1, RunTimeout: 60 * time.Minute, DataDir: "./data", DashboardAddr: "127.0.0.1:8080"}
	var from string
	data, err := readText(root, customization+"poller.yaml")
	if err == nil {
		from = customization + "poller.yaml"
	} else if errors.Is(err, fs.ErrNotExist) {
		data, err = standard.Files.ReadFile("poller.yaml")
		from = "標準テンプレート"
	}
	if err != nil {
		return c, from, err
	}
	if err := decodeYAML(data, &c); err != nil || c.Version != 1 || len(c.Repositories) != 1 {
		return c, from, errors.New("poller template requires version 1 and exactly one repository")
	}
	r := &c.Repositories[0]
	r.ID, r.GitHub, r.Checkout, r.AuthProfile, r.Enabled = id.ID, id.Name, id.Checkout, id.AuthProfile, false
	if from == "標準テンプレート" {
		r.TrustedRef = "refs/heads/" + id.Branch
		workflows := make(map[string]config.Workflow, len(p.Workflows))
		for name, file := range p.Workflows {
			w := r.Workflows[name]
			w.Path = file
			if name != "check_prerequisites" {
				w.CodexProfile, w.CodexAutoResume = id.CodexProfile, id.AutoResume
			}
			w.OnResult = slices.DeleteFunc(w.OnResult, func(a config.ResultAction) bool { return m.Project == nil && name == "check_prerequisites" })
			for i := range w.OnResult {
				configureChanges(&w.OnResult[i].Changes, m.Project)
			}
			workflows[name] = w
		}
		r.Workflows = workflows
		r.Rules = slices.DeleteFunc(r.Rules, func(rule config.Rule) bool {
			return !slices.Contains(m.Workflows, rule.Workflow) || (m.Project == nil && rule.Workflow == "check_prerequisites")
		})
		for i := range r.Rules {
			configureCondition(&r.Rules[i].When, m.Project)
		}
		if !slices.Contains(m.Workflows, "design") && !slices.Contains(m.Workflows, "develop") {
			r.DesignApproval = nil
		}
		if r.DesignApproval != nil {
			configureChanges(&r.DesignApproval.Changes, m.Project)
		}
	} else if r.TrustedRef == "" {
		r.TrustedRef = "refs/heads/" + id.Branch
	}
	for name, w := range r.Workflows {
		if p.Workflows[name] == "" || w.Path != p.Workflows[name] {
			return c, from, fmt.Errorf("Poller workflow %s must use its generated path %s", name, p.Workflows[name])
		}
	}
	return c, from, nil
}

func (p proposal) addSettings(m manifest, branch string, checks []check) error {
	data, err := standard.Files.ReadFile(".conductor/standard.json")
	if err != nil {
		return err
	}
	var settings map[string]any
	if err := json.Unmarshal(data, &settings); err != nil {
		return err
	}
	settings["base_branch"] = branch
	settings["verify"] = append([]check{}, checks...)
	if m.Project == nil {
		delete(settings, "project")
	} else {
		settings["project"] = map[string]any{"owner": m.Project.Owner, "number": m.Project.Number, "field": m.Project.Field,
			"done": m.Project.value("Done"), "waiting": m.Project.value("Prerequisite Check")}
	}
	body, err := json.MarshalIndent(settings, "", "  ")
	if err != nil {
		return err
	}
	p.Files[".conductor/standard.json"] = proposedFile{append(body, '\n'), "標準値 + 確認したブランチ・検証手順・Project 設定", false}
	return nil
}

func validateSkill(id string, data []byte) error {
	_, rest, ok := strings.Cut(strings.ReplaceAll(string(data), "\r\n", "\n"), "---\n")
	if !ok || !strings.HasPrefix(string(data), "---") {
		return fmt.Errorf("skill %s needs YAML frontmatter", id)
	}
	header, body, ok := strings.Cut(rest, "\n---\n")
	var front struct{ Name, Description string }
	if !ok || yaml.Unmarshal([]byte(header), &front) != nil || front.Name != id || strings.TrimSpace(front.Description) == "" || strings.TrimSpace(body) == "" {
		return fmt.Errorf("invalid skill frontmatter or body for %s", id)
	}
	return nil
}

func writeProposal(dir string, files map[string]proposedFile) error {
	for _, name := range slices.Sorted(maps.Keys(files)) {
		full := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			return err
		}
		if err := os.WriteFile(full, files[name].Body, 0o600); err != nil {
			return err
		}
	}
	return nil
}
