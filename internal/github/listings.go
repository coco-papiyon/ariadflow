package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/coco-papiyon/ariadflow/internal/config"
	"github.com/coco-papiyon/ariadflow/internal/monitor"
)

const (
	fullInterval = time.Hour
	overlap      = 2 * time.Minute
)

type listingItem struct {
	NodeID    string          `json:"node_id"`
	Number    int             `json:"number"`
	State     string          `json:"state"`
	Title     string          `json:"title"`
	Created   time.Time       `json:"created_at"`
	Updated   time.Time       `json:"updated_at"`
	Pull      json.RawMessage `json:"pull_request"`
	Labels    []struct{ Name string }
	Assignees []struct{ Login string }
}

func (s *Source) Fetch(ctx context.Context, repo config.Repository, old monitor.State, started time.Time) (monitor.Batch, error) {
	token, err := s.token(ctx, repo.AuthProfile)
	if err != nil {
		return monitor.Batch{}, err
	}
	c := connection{source: s, token: token}
	full := old.Watermark.IsZero() || old.LastFull.IsZero() || started.Before(old.Watermark) ||
		started.Sub(old.LastFull) >= fullInterval
	batch := monitor.Batch{
		Targets: make(map[string]monitor.Target, len(old.Targets)), KnownFields: make(map[string]bool),
		StartedAt: started, Full: full,
	}
	var until time.Time
	if !full {
		until = old.Watermark.Add(-overlap)
		maps.Copy(batch.Targets, old.Targets)
	}
	for _, item := range []struct{ resource, kind string }{{"issues", config.Issue}, {"pulls", config.PullRequest}} {
		if err := c.list(ctx, repo.GitHub, item.resource, item.kind, until, batch.Targets); err != nil {
			return monitor.Batch{}, fmt.Errorf("fetch %s: %w", item.resource, err)
		}
	}
	// These fields are only usable when independently observed in this poll.
	for id, target := range batch.Targets {
		target.Statuses, target.HasConflicts = nil, nil
		batch.Targets[id] = target
	}
	fields, conflicts := monitor.Fields(repo)
	for _, key := range slices.Sorted(maps.Keys(fields)) {
		available, err := c.loadProject(ctx, fields[key], key, batch.Targets)
		if err != nil {
			return monitor.Batch{}, fmt.Errorf("fetch Project %s: %w", key, err)
		}
		batch.KnownFields[key] = available
		if !available {
			batch.Warnings = append(batch.Warnings, "some Project Status values could not be determined: "+key)
		}
	}
	if conflicts {
		if err := c.mergeability(ctx, batch.Targets); err != nil {
			return monitor.Batch{}, fmt.Errorf("fetch PR mergeability: %w", err)
		}
	}
	return batch, nil
}

func (c connection) list(ctx context.Context, repository, resource, kind string, cutoff time.Time, targets map[string]monitor.Target) error {
	next := c.source.base.JoinPath("repos", repository, resource)
	params := url.Values{"state": {"all"}, "sort": {"updated"}, "direction": {"desc"}, "per_page": {"100"}}
	if !cutoff.IsZero() && kind == config.Issue {
		params.Set("since", cutoff.UTC().Format(time.RFC3339))
	}
	next.RawQuery = params.Encode()
	seen := make(map[string]bool)
	for next != nil {
		if seen[next.String()] {
			return errors.New("GitHub repeated a listing page")
		}
		seen[next.String()] = true
		var page []listingItem
		headers, err := c.request(ctx, next, nil, &page)
		if err != nil {
			return err
		}
		if page == nil {
			return errors.New("GitHub listing was not an array")
		}
		for _, input := range page {
			if kind == config.Issue && len(input.Pull) > 0 && string(input.Pull) != "null" {
				continue
			}
			target, err := input.target(repository, resource, kind)
			if err != nil {
				return err
			}
			if previous, ok := targets[target.ID]; !ok || !target.UpdatedAt.Before(previous.UpdatedAt) {
				targets[target.ID] = target
			}
		}
		if kind == config.PullRequest && !cutoff.IsZero() && len(page) > 0 &&
			page[len(page)-1].Updated.Before(cutoff) {
			break
		}
		next, err = nextPage(headers, next)
		if err != nil {
			return err
		}
	}
	return nil
}

func (input listingItem) target(repository, resource, kind string) (monitor.Target, error) {
	if input.NodeID == "" || input.Number <= 0 || input.Created.IsZero() || input.Updated.IsZero() ||
		(input.State != "open" && input.State != "closed") {
		return monitor.Target{}, errors.New("GitHub listing contained an invalid target")
	}
	if resource == "pulls" {
		resource = "pull"
	}
	target := monitor.Target{
		ID: input.NodeID, Kind: kind, State: input.State, Title: input.Title, Number: input.Number,
		URL:       "https://github.com/" + repository + "/" + resource + "/" + strconv.Itoa(input.Number),
		CreatedAt: input.Created, UpdatedAt: input.Updated,
	}
	for _, label := range input.Labels {
		target.Labels = append(target.Labels, label.Name)
	}
	for _, assignee := range input.Assignees {
		target.Assignees = append(target.Assignees, assignee.Login)
	}
	return target, nil
}

func nextPage(headers http.Header, current *url.URL) (*url.URL, error) {
	for _, link := range headers.Values("Link") {
		for _, entry := range strings.Split(link, ",") {
			target, attributes, _ := strings.Cut(strings.TrimSpace(entry), ";")
			for _, attribute := range strings.Split(attributes, ";") {
				if strings.TrimSpace(attribute) != `rel="next"` {
					continue
				}
				if !strings.HasPrefix(target, "<") || !strings.HasSuffix(target, ">") {
					return nil, errors.New("invalid GitHub pagination URL")
				}
				return current.Parse(target[1 : len(target)-1])
			}
		}
	}
	return nil, nil
}
