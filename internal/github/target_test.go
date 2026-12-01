package github

import (
	"errors"
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/coco-papiyon/ariadflow/internal/config"
	"github.com/coco-papiyon/ariadflow/internal/monitor"
)

func TestPullRequestLockRequiresUnambiguousIssue(t *testing.T) {
	var otherRepository atomic.Bool
	source := testSource(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/graphql" {
			t.Errorf("unexpected association endpoint %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		repo := "owner/repo"
		if otherRepository.Load() {
			repo = "owner/other"
		}
		fmt.Fprintf(w, `{"data":{"node":{"id":"P_42","closingIssuesReferences":{"pageInfo":{"hasNextPage":false},"nodes":[{"id":"I_123","repository":{"nameWithOwner":%q}}]}}}}`, repo)
	})
	repo := config.Repository{GitHub: "owner/repo", AuthProfile: "account"}
	target := monitor.Target{ID: "P_42", Kind: config.PullRequest, Number: 42}
	if scope, err := source.LockTarget(t.Context(), repo, target); err != nil || scope != "I_123" {
		t.Fatalf("related Issue lock = %s, %v", scope, err)
	}
	otherRepository.Store(true)
	if _, err := source.LockTarget(t.Context(), repo, target); !errors.Is(err, ErrIssueAssociation) {
		t.Fatalf("cross-repository association was accepted: %v", err)
	}
	repo.PullRequestIssues = map[int]int{42: 0}
	if scope, err := source.LockTarget(t.Context(), repo, target); err != nil || scope != target.ID {
		t.Fatalf("explicit standalone lock = %s, %v", scope, err)
	}
}
