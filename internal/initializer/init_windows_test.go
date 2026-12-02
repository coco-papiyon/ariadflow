package initializer

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/coco-papiyon/ariadflow/internal/config"
	"gopkg.in/yaml.v3"
)

func checked(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func writeFixture(t *testing.T, root, path, body string) {
	t.Helper()
	file := filepath.Join(root, path)
	checked(t, os.MkdirAll(filepath.Dir(file), 0o700))
	checked(t, os.WriteFile(file, []byte(body), 0o600))
}

func openFixture(t *testing.T) (string, *os.Root) {
	t.Helper()
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	checked(t, err)
	t.Cleanup(func() { _ = root.Close() })
	return dir, root
}

func testConfig(t *testing.T, folder string, p proposal, m manifest, root *os.Root) (config.Config, error) {
	t.Helper()
	raw, _, err := p.pollerConfig(root, m, identity{
		ID: "test", Name: "example/repo", Checkout: folder, AuthProfile: "default", CodexProfile: "dev", Branch: "release", AutoResume: true,
	})
	checked(t, err)
	body, err := yaml.Marshal(raw)
	checked(t, err)
	s, err := config.Parse(filepath.Join(folder, "proposal", "poller.yaml"), string(body))
	checked(t, err)
	return s.Config, validateContracts(root, p, m, s.Config)
}

func TestStandardDefaultsAndProjectOverrides(t *testing.T) {
	dir, root := openFixture(t)
	for _, settings := range []*project{nil, {Owner: "example", Number: 2, Field: "Progress", Statuses: map[string]string{
		"Design Ready": "Ready for design", "Design Approved": "Approved for development", "Done": "Released",
	}}} {
		m := manifest{Workflows: defaultWorkflows, Skills: defaultSkills, Project: settings}
		p, err := assemble(root, m)
		checked(t, err)
		c, err := testConfig(t, dir, p, m, root)
		checked(t, err)
		r := c.Repositories[0]
		if r.Enabled || len(r.Workflows) != 6 || r.TrustedRef != "refs/heads/release" || !r.Workflows["design"].CodexAutoResume {
			t.Fatalf("invalid defaults: %+v", r)
		}
		checked(t, p.addSettings(m, "release", []check{knownChecks[0]}))
		metadata := p.Files[".conductor/standard.json"].Body
		var runtime struct {
			Verify  []check
			Project *struct{ Done string }
		}
		checked(t, json.Unmarshal(metadata, &runtime))
		if len(runtime.Verify) != 1 || runtime.Verify[0].Program != "go" {
			t.Fatal("confirmed commands were not included")
		}
		if settings == nil {
			if len(r.Rules) != 6 || runtime.Project != nil || !slices.Contains(r.DesignApproval.AddLabels, "design-approved") {
				t.Fatal("missing no-Project defaults")
			}
		} else {
			options := requiredOptions(c, m)[projectField{"example", 2, "Progress"}]
			if len(options) != len(standardStatuses) || !slices.Contains(options, "Ready for design") ||
				!slices.Contains(options, "Approved for development") || r.DesignApproval.ProjectStatus.Value != "Approved for development" ||
				runtime.Project == nil || runtime.Project.Done != "Released" {
				t.Fatalf("status overrides were not applied consistently: %v", options)
			}
		}
	}
}

const customManifest = `version: 1
skills: [review]
reuse_skills: [project-guide]
workflows: [audit]
results:
  audit:
    - {outcome: completed, code: inspected}
`
const customWorkflow = `workflow:
  name: audit
  input:
    context_path: {type: string, required: true}
agents:
  - name: run
    type: script
    command: pwsh.exe
    args: ['-File', './.conductor/scripts/audit.ps1']
output:
  version: 1
  outcome: '{{ run.output.outcome }}'
  code: '{{ run.output.code }}'
  message: '{{ run.output.message }}'
`
const customPoller = `version: 1
repositories:
  - enabled: true
    workflows:
      audit:
        path: .conductor/workflows/audit.yaml
        on_result:
          - outcome: completed
            code: inspected
            add_labels: [audited]
`

func TestCustomizationAndResultValidation(t *testing.T) {
	dir, root := openFixture(t)
	for path, body := range map[string]string{
		customization + "init.yaml": customManifest, customization + "workflows/audit.yaml": customWorkflow,
		customization + "scripts/audit.ps1":      "return New-Outcome 'completed' 'inspected' 'fixture'\n",
		customization + "poller.yaml":            customPoller,
		customization + "skills/review/SKILL.md": "---\nname: review\ndescription: Review template\n---\nLocal draft.\n",
		skillPath("project-guide"):               "---\nname: project-guide\ndescription: Existing guide\n---\nLocal guide.\n",
	} {
		writeFixture(t, dir, path, body)
	}
	m, err := loadManifest(root)
	checked(t, err)
	p, err := assemble(root, m)
	checked(t, err)
	c, err := testConfig(t, dir, p, m, root)
	checked(t, err)
	if !p.Files[skillPath("review")].Custom || len(p.Reused) != 1 || p.Files[skillPath("project-guide")].Body != nil ||
		c.Repositories[0].Enabled || c.Repositories[0].Workflows["audit"].OnResult[0].Code != "inspected" {
		t.Fatal("custom or reused template selection is incorrect")
	}
	c.Repositories[0].Workflows["audit"].OnResult[0].Code = "hallucinated"
	if err := validateContracts(root, p, m, c); err == nil || !strings.Contains(err.Error(), "hallucinated") {
		t.Fatalf("unmatched result accepted: %v", err)
	}
	target := p.Workflows["audit"]
	file := p.Files[target]
	file.Body = []byte(strings.Replace(customWorkflow, "./.conductor/scripts/audit.ps1", "../../private.ps1", 1))
	p.Files[target] = file
	if err := validateContracts(root, p, m, c); err == nil || !strings.Contains(err.Error(), "outside") {
		t.Fatalf("unsafe reference accepted: %v", err)
	}
}

func TestOnlyDerivedEvidenceIsSentAndModelOutputIsChecked(t *testing.T) {
	_, root := openFixture(t)
	i := inventory{Checks: map[string][]string{}}
	i.add("docs/person-name@example.invalid.md", "documentation", []byte("person-name@example.invalid\ngo test ./...\npwsh.exe -File private.ps1\n"))
	i.Focus = scanFocus([]byte("エラー時の失敗を確認する。project-owner@example.invalid"))
	m := manifest{Workflows: defaultWorkflows, Skills: defaultSkills}
	p, err := assemble(root, m)
	checked(t, err)
	prompt := promptFor(i, p, m)
	for _, value := range []string{"person-name", "project-owner", "private.ps1", "docs/"} {
		if strings.Contains(prompt, value) {
			t.Fatalf("raw repository input sent: %q", value)
		}
	}
	if !strings.Contains(prompt, "go-test") || !strings.Contains(prompt, "failure handling") {
		t.Fatal("derived evidence is missing")
	}
	valid := `{"summary":"提案","verify":["go-test"],"notes":[],"skills":[{"id":"review","review_points":["確認する"],"evidence":["E1"]}]}`
	plan, err := decodePlan([]byte(valid), i, p, m)
	checked(t, err)
	enrichSkills(p, plan, i.Focus)
	if !strings.Contains(string(p.Files[skillPath("review")].Body), "確認する") {
		t.Fatal("valid model suggestion was not rendered")
	}
	for _, bad := range []string{
		strings.Replace(valid, "go-test", "unknown-command", 1),
		strings.Replace(valid, "E1", "E2", 1),
		strings.Replace(valid, `"summary":`, `"extra":true,"summary":`, 1),
		valid + " {}",
	} {
		if _, err := decodePlan([]byte(bad), i, p, m); err == nil {
			t.Fatalf("invalid plan accepted: %s", bad)
		}
	}
}

func TestCommandContradictionsAreNotProposed(t *testing.T) {
	_, root := openFixture(t)
	i := inventory{Checks: map[string][]string{}}
	i.add(".github/workflows/checks.yaml", "ci", []byte("run: go test ./...\n"))
	i.add("AGENTS.md", "conventions", []byte("Do not run go test ./... on this checkout.\n"))
	if len(available(i)) != 0 || len(i.Blocked["go-test"]) != 1 {
		t.Fatal("a prohibited command remained eligible")
	}
	m := manifest{Skills: defaultSkills, Workflows: defaultWorkflows}
	p, err := assemble(root, m)
	checked(t, err)
	if strings.Contains(promptFor(i, p, m), "go-test") {
		t.Fatal("a contradictory command reached the model")
	}
}
