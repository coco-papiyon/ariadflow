package github

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/coco-papiyon/ariadflow/internal/config"
	"github.com/coco-papiyon/ariadflow/internal/monitor"
)

func TestProjectAndLabelMutationsUseResolvedIDs(t *testing.T) {
	var mutations atomic.Int32
	source := testSource(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/issues/123/labels"):
			fmt.Fprint(w, `[{"name":"remove/me"}]`)
		case r.Method == "DELETE" && strings.HasSuffix(r.URL.EscapedPath(), "/remove%2Fme"):
			mutations.Add(1)
			w.WriteHeader(http.StatusNoContent)
		case r.Method == "POST" && r.URL.Path == "/graphql":
			var request struct {
				Query     string
				Variables map[string]json.RawMessage
			}
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Error(err)
			}
			if strings.Contains(request.Query, "mutation") {
				if string(request.Variables["input"]) != `{"fieldId":"F","itemId":"I","projectId":"P","value":{"singleSelectOptionId":"next"}}` {
					t.Error("mutation failed to use resolved IDs")
				}
				mutations.Add(1)
				fmt.Fprint(w, `{"data":{"updateProjectV2ItemFieldValue":{"projectV2Item":{"id":"I"}}}}`)
			} else {
				fmt.Fprint(w, `{"data":{"repositoryOwner":{"projectV2":{"id":"P","field":{"id":"F","options":[{"id":"next","name":"Design Approved"}]},"items":{"pageInfo":{"hasNextPage":false},"nodes":[{"id":"I","content":{"id":"node"},"fieldValueByName":{"name":"Design Review"}}]}}}}}`)
			}
		default:
			t.Errorf("unexpected mutation endpoint %s %s", r.Method, r.URL.EscapedPath())
			http.NotFound(w, r)
		}
	})
	repo := config.Repository{GitHub: "owner/repo", AuthProfile: "account"}
	target := monitor.Target{ID: "node", Number: 123}
	if err := source.ChangeLabel(t.Context(), repo, target, "missing", false); err != nil {
		t.Fatal(err)
	}
	if err := source.ChangeLabel(t.Context(), repo, target, "remove/me", false); err != nil {
		t.Fatal(err)
	}
	item, err := source.ReadProjectItem(t.Context(), repo, target.ID, config.StatusChange{Owner: "owner", Number: 3, Field: "Status", Value: "Design Approved"})
	if err != nil || item.Current != "Design Review" {
		t.Fatalf("resolve status: %+v %v", item, err)
	}
	if err := source.WriteProjectItem(t.Context(), repo, item); err != nil {
		t.Fatal(err)
	}
	if got := mutations.Load(); got != 2 {
		t.Fatalf("mutations=%d", got)
	}
}
