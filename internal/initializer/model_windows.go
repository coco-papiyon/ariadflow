package initializer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/coco-papiyon/ariadflow/internal/runner"
)

const planSchema = `{
  "type": "object",
  "additionalProperties": false,
  "required": ["summary", "verify", "notes", "skills"],
  "properties": {
    "summary": {"type":"string"},
    "verify": {"type":"array","items":{"type":"string"}},
    "notes": {"type":"array","items":{"type":"string"}},
    "skills": {"type":"array","items":{
      "type":"object","additionalProperties":false,
      "required":["id","review_points","evidence"],
      "properties":{
        "id":{"type":"string"},
        "review_points":{"type":"array","items":{"type":"string"}},
        "evidence":{"type":"array","items":{"type":"string"}}
      }
    }}
  }
}`

type modelSkill struct {
	ID           string   `json:"id"`
	ReviewPoints []string `json:"review_points"`
	Evidence     []string `json:"evidence"`
}

type modelPlan struct {
	Summary string       `json:"summary"`
	Verify  []string     `json:"verify"`
	Notes   []string     `json:"notes"`
	Skills  []modelSkill `json:"skills"`
}

func available(i inventory) []check {
	var checks []check
	for _, known := range knownChecks {
		if len(i.Checks[known.ID]) > 0 && len(i.Blocked[known.ID]) == 0 {
			checks = append(checks, known)
		}
	}
	return checks
}

func selectChecks(i inventory, ids []string) ([]check, error) {
	var chosen []check
	seen := map[string]bool{}
	for _, id := range ids {
		for _, cmd := range available(i) {
			if id == cmd.ID && !seen[id] {
				chosen = append(chosen, cmd)
				seen[id] = true
				break
			}
		}
	}
	if len(chosen) != len(ids) {
		return nil, errors.New("verification list contains a duplicate or a command without repository evidence")
	}
	return chosen, nil
}

func promptFor(i inventory, p proposal, m manifest) string {
	type source struct {
		ID       string `json:"id"`
		Category string `json:"category"`
	}
	var sources []source
	for _, entry := range i.Evidence {
		sources = append(sources, source{entry.ID, entry.Category})
	}
	var skills []string
	for _, id := range m.Skills {
		if !p.Files[skillPath(id)].Custom {
			skills = append(skills, id)
		}
	}
	verified := make(map[string][]string)
	for _, check := range available(i) {
		verified[check.ID] = i.Checks[check.ID]
	}
	data, _ := json.MarshalIndent(struct {
		Sources  []source            `json:"sources"`
		Verified map[string][]string `json:"checks_with_evidence"`
		Skills   []string            `json:"skills_to_suggest"`
		Focus    []string            `json:"local_preferences"`
	}{sources, verified, skills, i.Focus}, "", "  ")
	return "Draft review notes for an Ariadflow repository initialization proposal in Japanese. Use only the supplied inventory facts. " +
		"Select verification IDs only from checks_with_evidence. For each eligible skill suggest short, plain-text review points and source IDs; omitted skills retain the standard instructions. " +
		"Do not propose new executable commands, paths, repository identifiers or unverified claims. List unknowns in notes. Return only the requested structured result.\n" + string(data)
}

func cleanModelText(s string, limit int) bool {
	return strings.TrimSpace(s) != "" && len([]rune(s)) <= limit &&
		strings.IndexFunc(s, func(r rune) bool { return unicode.IsControl(r) || r == '<' || r == '>' || r == '`' }) < 0
}

func decodePlan(data []byte, i inventory, p proposal, m manifest) (modelPlan, error) {
	var plan modelPlan
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&plan); err != nil {
		return plan, errors.New("Codex did not return the requested JSON plan")
	}
	var tail json.RawMessage
	if err := dec.Decode(&tail); !errors.Is(err, io.EOF) {
		return plan, errors.New("Codex returned more than one JSON document")
	}
	if !cleanModelText(plan.Summary, 350) || plan.Verify == nil || plan.Notes == nil || plan.Skills == nil || len(plan.Notes) > 12 || len(plan.Skills) > len(m.Skills) {
		return plan, errors.New("invalid Codex proposal content")
	}
	if _, err := selectChecks(i, plan.Verify); err != nil {
		return plan, err
	}
	for _, note := range plan.Notes {
		if !cleanModelText(note, 220) {
			return plan, errors.New("invalid Codex note")
		}
	}
	seen := map[string]bool{}
	for _, skill := range plan.Skills {
		if !slices.Contains(m.Skills, skill.ID) || p.Files[skillPath(skill.ID)].Custom || seen[skill.ID] ||
			len(skill.ReviewPoints) == 0 || len(skill.ReviewPoints) > 8 {
			return plan, errors.New("Codex referred to an unknown, overridden or duplicate skill")
		}
		seen[skill.ID] = true
		for _, point := range skill.ReviewPoints {
			if !cleanModelText(point, 180) {
				return plan, errors.New("invalid Codex skill note")
			}
		}
		for _, id := range skill.Evidence {
			if !slices.ContainsFunc(i.Evidence, func(e evidence) bool { return e.ID == id }) {
				return plan, errors.New("Codex cited unknown evidence")
			}
		}
	}
	return plan, nil
}

// The working directory contains neither the target checkout nor credentials.
// The CLI uses the existing default login while ignoring user configuration.
func generate(ctx context.Context, exe, dir string, i inventory, p proposal, m manifest) (modelPlan, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	schema := filepath.Join(dir, "plan.schema.json")
	request := filepath.Join(dir, "prompt.txt")
	answer := filepath.Join(dir, "answer.json")
	for path, value := range map[string]string{schema: planSchema, request: promptFor(i, p, m)} {
		if err := os.WriteFile(path, []byte(value), 0o600); err != nil {
			return modelPlan{}, err
		}
	}
	result, err := runner.Tool(ctx, exe, dir, request, []string{
		"exec", "--skip-git-repo-check", "--ignore-user-config", "--ignore-rules", "--ephemeral",
		"--sandbox", "read-only", "--cd", dir, "--disable", "shell_tool", "--disable", "plugins", "--disable", "hooks",
		"--disable", "skill_mcp_dependency_install", "--disable", "multi_agent_v2",
		"-c", `approval_policy="never"`, "-c", `web_search="disabled"`,
		"--output-schema", schema, "--output-last-message", answer, "-",
	})
	if err != nil {
		return modelPlan{}, err
	}
	if result.Code != 0 {
		return modelPlan{}, fmt.Errorf("Codex exec ended with code %d", result.Code)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return modelPlan{}, err
	}
	defer root.Close()
	raw, err := readText(root, "answer.json")
	if err != nil {
		return modelPlan{}, err
	}
	return decodePlan(raw, i, p, m)
}

func enrichSkills(p proposal, plan modelPlan, focus []string) {
	for _, item := range plan.Skills {
		name := skillPath(item.ID)
		file := p.Files[name]
		var b strings.Builder
		b.Write(file.Body)
		b.WriteString("\n## リポジトリ向けの確認項目（提案）\n\n")
		for _, point := range item.ReviewPoints {
			fmt.Fprintf(&b, "- %s\n", point)
		}
		file.Body = []byte(b.String())
		file.Source += " + Codex 提案"
		p.Files[name] = file
	}
	if len(focus) > 0 {
		name := skillPath("review")
		file, ok := p.Files[name]
		if ok && !file.Custom {
			file.Body = append(file.Body, []byte("\nReview preferences: "+strings.Join(focus, ", ")+".\n")...)
			p.Files[name] = file
		}
	}
}
