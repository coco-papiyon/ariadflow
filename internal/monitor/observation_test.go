package monitor

import (
	"testing"

	"github.com/coco-papiyon/ariadflow/internal/config"
)

func TestEvaluateUnknownAndIndependentConditions(t *testing.T) {
	field := config.ProjectStatus{Owner: "owner", Number: 2, Field: "Status", Value: "Ready"}
	status := config.Condition{ProjectStatus: &field}
	label := config.Condition{Label: new("Review")}
	owner := config.Condition{Assignee: new("ALICE")}
	caption := config.Condition{Title: new("Exact")}
	conflict := config.Condition{HasConflicts: new(false)}
	target := Target{Title: "Exact", Labels: []string{"review"}, Assignees: []string{"alice"}}
	for _, check := range []struct {
		condition config.Condition
		want      Match
	}{
		{status, Unknown},
		{conflict, Unknown},
		{config.Condition{Not: &status}, Unknown},
		{config.Condition{All: []config.Condition{label, status}}, Unknown},
		{config.Condition{Any: []config.Condition{label, status}}, Matched},
		{config.Condition{All: []config.Condition{label, owner, caption}}, Matched},
	} {
		if got := Evaluate(check.condition, target, nil); got != check.want {
			t.Fatalf("Evaluate(%+v) = %d; want %d", check.condition, got, check.want)
		}
	}
	key := FieldKey(field)
	if got := Evaluate(status, target, map[string]bool{key: true}); got != NoMatch {
		t.Fatal("a known absence was treated as unknown")
	}
	target.Statuses = map[string]string{key: "Ready"}
	if got := Evaluate(status, target, nil); got != Matched {
		t.Fatal("an observed status was ignored when other items were redacted")
	}
}
