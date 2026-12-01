package config

import (
	"fmt"
	"maps"
	"slices"
	"strings"
)

// Static checks flag possible automatic transitions. GitHub state and actual
// workflow outcomes are unavailable during validation, so these are warnings.
func (repo Repository) resultWarnings() []string {
	edges := make([][]int, len(repo.Rules))
	var warnings []string
	sources := make(map[string][]int)
	for index, rule := range repo.Rules {
		if rule.Enabled {
			sources[rule.Workflow] = append(sources[rule.Workflow], index)
		}
	}
	for _, workflow := range slices.Sorted(maps.Keys(repo.Workflows)) {
		for _, action := range repo.Workflows[workflow].OnResult {
			dependents := action.TargetScope == "dependent_issues"
			warned := false
			for j, next := range repo.Rules {
				if !next.Enabled || next.Trigger != OnMatch || (dependents && next.Target != Issue) {
					continue
				}
				if _, touched := possibleMatch(next.When, action.Changes, false); !touched {
					continue
				}
				for _, i := range sources[workflow] {
					if dependents || (i != j && repo.Rules[i].Target == next.Target) {
						edges[i] = append(edges[i], j)
					}
				}
				if !warned && action.Outcome != "completed" && workflow != next.Workflow {
					warned = true
					warnings = append(warnings, fmt.Sprintf(
						"%s: %s / %s result from %s can activate rule %s; use completed for next-stage actions",
						repo.ID, action.Outcome, action.Code, workflow, next.ID))
				}
			}
		}
	}

	visited := make([]bool, len(edges))
	active := make([]bool, len(edges))
	var visit func(int) bool
	visit = func(index int) bool {
		if active[index] {
			warnings = append(warnings, fmt.Sprintf(
				"%s: possible cycle in result actions and trigger rules involving %s", repo.ID, repo.Rules[index].ID))
			return true
		}
		if visited[index] {
			return false
		}
		visited[index], active[index] = true, true
		for _, next := range edges[index] {
			if visit(next) {
				return true
			}
		}
		active[index] = false
		return false
	}
	for i := range edges {
		if visit(i) {
			break
		}
	}
	return warnings
}

// Returns whether a rule could match after a change, and whether a changed
// condition in a matching branch could contribute to that match.
func possibleMatch(c Condition, changes Changes, negated bool) (possible, touched bool) {
	switch {
	case c.Not != nil:
		return possibleMatch(*c.Not, changes, !negated)
	case c.All != nil || c.Any != nil:
		children, requireAll := c.All, !negated
		if c.Any != nil {
			children, requireAll = c.Any, negated
		}
		possible = requireAll
		for _, child := range children {
			canMatch, affected := possibleMatch(child, changes, negated)
			if requireAll && !canMatch {
				return false, false
			}
			possible = possible || canMatch
			touched = touched || affected
		}
		return possible, touched
	case c.Label != nil:
		for _, label := range changes.AddLabels {
			if strings.EqualFold(label, *c.Label) {
				return !negated, !negated
			}
		}
		for _, label := range changes.RemoveLabels {
			if strings.EqualFold(label, *c.Label) {
				return negated, negated
			}
		}
	case c.ProjectStatus != nil && changes.ProjectStatus != nil:
		condition, change := c.ProjectStatus, changes.ProjectStatus
		if strings.EqualFold(condition.Owner, change.Owner) && condition.Number == change.Number &&
			condition.Field == change.Field {
			matches := (condition.Value == change.Value) != negated
			changesValue := change.ExpectedValue == nil || *change.ExpectedValue != change.Value
			return matches, matches && changesValue
		}
	}
	return true, false
}
