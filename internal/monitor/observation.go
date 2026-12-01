// Package monitor defines GitHub observations and evaluates trigger rules.
package monitor

import (
	"strconv"
	"strings"
	"time"

	"github.com/coco-papiyon/ariadflow/internal/config"
)

type Target struct {
	ID, Kind, State, Title, URL string
	Number                      int
	CreatedAt, UpdatedAt        time.Time
	Labels, Assignees           []string
	Statuses                    map[string]string
	HasConflicts                *bool
}

type State struct {
	Epoch               int64
	Targets             map[string]Target
	Watermark, LastFull time.Time
	NextRetry           time.Time
	Failures            int
}

type Batch struct {
	Targets     map[string]Target
	KnownFields map[string]bool
	StartedAt   time.Time
	Full        bool
	Warnings    []string
}

func FieldKey(field config.ProjectStatus) string {
	return strings.ToLower(field.Owner) + "/" + strconv.Itoa(field.Number) + "/" + field.Field
}

// Fields extracts deduplicated Project lookups and says whether open PR
// mergeability must be refreshed, including PRs omitted from a delta.
func Fields(repo config.Repository) (map[string]config.ProjectStatus, bool) {
	fields := make(map[string]config.ProjectStatus)
	conflicts := false
	var visit func(config.Condition)
	visit = func(c config.Condition) {
		if c.ProjectStatus != nil {
			fields[FieldKey(*c.ProjectStatus)] = *c.ProjectStatus
		}
		conflicts = conflicts || c.HasConflicts != nil
		if c.Not != nil {
			visit(*c.Not)
		}
		for _, group := range [][]config.Condition{c.All, c.Any} {
			for _, child := range group {
				visit(child)
			}
		}
	}
	for _, rule := range repo.Rules {
		if rule.Enabled {
			visit(rule.When)
		}
	}
	return fields, conflicts
}

type Match uint8

const (
	Unknown Match = iota
	NoMatch
	Matched
)

func Evaluate(c config.Condition, target Target, knownFields map[string]bool) Match {
	switch {
	case c.All != nil:
		result := Matched
		for _, child := range c.All {
			value := Evaluate(child, target, knownFields)
			if value == NoMatch {
				return NoMatch
			}
			if value == Unknown {
				result = Unknown
			}
		}
		return result
	case c.Any != nil:
		result := NoMatch
		for _, child := range c.Any {
			value := Evaluate(child, target, knownFields)
			if value == Matched {
				return Matched
			}
			if value == Unknown {
				result = Unknown
			}
		}
		return result
	case c.Not != nil:
		switch Evaluate(*c.Not, target, knownFields) {
		case Matched:
			return NoMatch
		case NoMatch:
			return Matched
		}
	case c.Label != nil:
		return known(contains(target.Labels, *c.Label))
	case c.Assignee != nil:
		return known(contains(target.Assignees, *c.Assignee))
	case c.Title != nil:
		return known(target.Title == *c.Title)
	case c.State != nil:
		return known(target.State == *c.State)
	case c.HasConflicts != nil && target.HasConflicts != nil:
		return known(*target.HasConflicts == *c.HasConflicts)
	case c.ProjectStatus != nil:
		key := FieldKey(*c.ProjectStatus)
		if value, ok := target.Statuses[key]; ok {
			return known(value == c.ProjectStatus.Value)
		}
		if knownFields[key] {
			return NoMatch
		}
	}
	return Unknown
}

func contains(list []string, value string) bool {
	for _, item := range list {
		if strings.EqualFold(item, value) {
			return true
		}
	}
	return false
}

func known(value bool) Match {
	if value {
		return Matched
	}
	return NoMatch
}
