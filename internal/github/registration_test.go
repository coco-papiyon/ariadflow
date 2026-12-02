package github

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
)

func TestRegistrationChecksReadOnlyScope(t *testing.T) {
	client := testSource(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/owner/repo":
			if r.Method != http.MethodGet {
				t.Error("repository inspection must use GET")
			}
			fmt.Fprint(w, `{"full_name":"Owner/Repo","default_branch":"stable","permissions":{"pull":true,"push":false}}`)
		case "/graphql":
			var payload struct {
				Query     string
				Variables map[string]any
			}
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Error(err)
			}
			if !strings.HasPrefix(strings.TrimSpace(payload.Query), "query(") || payload.Variables["field"] != "Status" {
				t.Error("expected a single-select read query")
			}
			fmt.Fprint(w, `{"data":{"repositoryOwner":{"projectV2":{"field":{"options":[{"name":"Draft"},{"name":"Done"}]}}}}}`)
		default:
			t.Errorf("unexpected inspection endpoint: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})
	info, err := client.InspectRepository(t.Context(), "owner/repo", "account")
	if err != nil || info.DefaultBranch != "stable" || info.Permissions == nil || !info.Permissions.Pull || info.Permissions.Push {
		t.Fatalf("repository info: %+v %v", info, err)
	}
	options, err := client.ProjectOptions(t.Context(), "account", "owner", 2, "Status")
	if err != nil || !slices.Equal(options, []string{"Draft", "Done"}) {
		t.Fatalf("status options: %v %v", options, err)
	}
	for _, raw := range []string{"https://github.com/owner/repo.git", "git@github.com:owner/repo", "ssh://git@github.com/owner/repo"} {
		if got := OriginRepository(raw); got != "owner/repo" {
			t.Fatalf("valid origin: %q", got)
		}
	}
	for _, raw := range []string{"https://user@github.com/owner/repo", "https://github.com/owner/repo?secret=hidden", "https://example.invalid/owner/repo", "git@github.com:owner/.."} {
		if got := OriginRepository(raw); got != "" {
			t.Fatalf("invalid origin: %q", got)
		}
	}
}
