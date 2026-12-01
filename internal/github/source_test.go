package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coco-papiyon/ariadflow/internal/config"
	"github.com/coco-papiyon/ariadflow/internal/monitor"
)

func testSource(t *testing.T, handler http.HandlerFunc) *Source {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	base, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	source := New()
	source.base = base
	source.token = func(_ context.Context, profile string) (string, error) {
		if profile != "account" {
			t.Errorf("wrong credential profile: %s", profile)
		}
		return "fixture-token", nil
	}
	return source
}

func TestFetchPaginationAndIndependentAuxiliaryFields(t *testing.T) {
	updated := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	started := updated.Add(2 * time.Hour)
	var delta atomic.Bool
	item := func(id string, number int, extra string) string {
		return fmt.Sprintf(`{"node_id":%q,"number":%d,"state":"open","title":"Example","created_at":%q,"updated_at":%q%s}`,
			id, number, updated.Format(time.RFC3339), updated.Format(time.RFC3339), extra)
	}
	source := testSource(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer fixture-token" {
			t.Error("missing credential")
		}
		switch r.URL.Path {
		case "/repos/owner/repo/issues":
			if delta.Load() {
				if r.URL.Query().Get("since") != started.Add(-overlap).Format(time.RFC3339) {
					t.Error("incorrect delta overlap")
				}
				fmt.Fprint(w, "[]")
			} else if r.URL.Query().Get("page") == "2" {
				fmt.Fprintf(w, "[%s]", item("I2", 3, ""))
			} else {
				w.Header().Set("Link", `</repos/owner/repo/issues?page=2>; rel="next"`)
				fmt.Fprintf(w, "[%s,%s]", item("I", 1, ""), item("not-the-pr-id", 2, `,"pull_request":{}`))
			}
		case "/repos/owner/repo/pulls":
			if delta.Load() {
				fmt.Fprint(w, "[]")
			} else {
				fmt.Fprintf(w, "[%s]", item("P", 2, `,"labels":[{"name":"Review"}],"assignees":[{"login":"alice"}]`))
			}
		case "/graphql":
			var data struct {
				Query     string
				Variables map[string]json.RawMessage
			}
			if err := json.NewDecoder(r.Body).Decode(&data); err != nil {
				t.Error(err)
			}
			if strings.Contains(data.Query, "mergeable") {
				value := "UNKNOWN"
				if delta.Load() {
					value = "CONFLICTING"
				}
				fmt.Fprintf(w, `{"data":{"nodes":[{"id":"P","mergeable":%q}]}}`, value)
			} else {
				status, cursor, id := "In Progress", true, "I2"
				if string(data.Variables["after"]) == `"second"` {
					status, cursor, id = "Ready", false, "I"
					if delta.Load() {
						status = "Review"
					}
				}
				fmt.Fprintf(w, `{"data":{"repositoryOwner":{"projectV2":{"field":{"__typename":"ProjectV2SingleSelectField"},
					"items":{"pageInfo":{"hasNextPage":%t,"endCursor":"second"},"nodes":[
						{"content":{"id":%q},"fieldValueByName":{"name":%q}}]}}}}}`, cursor, id, status)
			}
		default:
			t.Errorf("unexpected request: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	})
	status := config.ProjectStatus{Owner: "owner", Number: 1, Field: "Status", Value: "Ready"}
	repo := config.Repository{GitHub: "owner/repo", AuthProfile: "account", Rules: []config.Rule{
		{Enabled: true, When: config.Condition{ProjectStatus: &status}},
		{Enabled: true, When: config.Condition{HasConflicts: new(true)}},
	}}
	first, err := source.Fetch(t.Context(), repo, monitor.State{}, started)
	if err != nil {
		t.Fatal(err)
	}
	key := monitor.FieldKey(status)
	if !first.Full || len(first.Targets) != 3 || first.Targets["I"].Statuses[key] != "Ready" ||
		first.Targets["P"].HasConflicts != nil || !slices.Contains(first.Targets["P"].Labels, "Review") {
		t.Fatalf("wrong initial observation: %+v", first)
	}
	delta.Store(true)
	next, err := source.Fetch(t.Context(), repo, monitor.State{
		Targets: first.Targets, Watermark: started, LastFull: started,
	}, started.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if next.Full || len(next.Targets) != 3 || next.Targets["I"].Statuses[key] != "Review" ||
		next.Targets["P"].HasConflicts == nil || !*next.Targets["P"].HasConflicts ||
		first.Targets["I"].Statuses[key] != "Ready" {
		t.Fatalf("wrong incremental observation: %+v", next)
	}
}

func TestPartialPageDoesNotProduceAnObservation(t *testing.T) {
	source := testSource(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("page") == "2" {
			w.Header().Set("Retry-After", "120")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.Header().Set("Link", `</repos/owner/repo/issues?page=2>; rel="next"`)
		fmt.Fprint(w, "[]")
	})
	batch, err := source.Fetch(t.Context(), config.Repository{GitHub: "owner/repo", AuthProfile: "account"}, monitor.State{}, time.Now())
	var api *APIError
	if !errors.As(err, &api) || api.Retry.Before(time.Now().Add(time.Minute)) || batch.Targets != nil {
		t.Fatalf("partial observations or lost rate limit: %+v, %v", batch, err)
	}
}
