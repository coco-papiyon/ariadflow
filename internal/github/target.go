package github

import (
	"context"
	"errors"
	"strconv"
	"strings"

	"github.com/coco-papiyon/ariadflow/internal/config"
	"github.com/coco-papiyon/ariadflow/internal/monitor"
)

func (s *Source) Lookup(ctx context.Context, repo config.Repository, kind string, number int, rule *config.Rule) (monitor.Target, monitor.Match, error) {
	token, err := s.token(ctx, repo.AuthProfile)
	if err != nil {
		return monitor.Target{}, monitor.Unknown, err
	}
	c := connection{source: s, token: token}
	target, err := c.lookup(ctx, repo, kind, number)
	if err != nil || rule == nil {
		return target, monitor.Unknown, err
	}
	// Inspect only the fields used by the current rule.
	fields, conflicts := monitor.Fields(config.Repository{Rules: []config.Rule{*rule}})
	targets := map[string]monitor.Target{target.ID: target}
	known := make(map[string]bool)
	for key, field := range fields {
		known[key], err = c.loadProject(ctx, field, key, targets)
		if err != nil {
			return target, monitor.Unknown, err
		}
	}
	if conflicts {
		if err := c.mergeability(ctx, targets); err != nil {
			return target, monitor.Unknown, err
		}
	}
	target = targets[target.ID]
	return target, monitor.Evaluate(rule.When, target, known), nil
}

func (c connection) lookup(ctx context.Context, repo config.Repository, kind string, number int) (monitor.Target, error) {
	resource := "issues"
	switch kind {
	case config.Issue:
	case config.PullRequest:
		resource = "pulls"
	default:
		return monitor.Target{}, errors.New("invalid target kind")
	}
	if number <= 0 {
		return monitor.Target{}, errors.New("target number must be positive")
	}
	var item listingItem
	_, err := c.request(ctx, c.source.base.JoinPath("repos", repo.GitHub, resource, strconv.Itoa(number)), nil, &item)
	if err != nil {
		return monitor.Target{}, err
	}
	if item.Number != number || (kind == config.Issue && len(item.Pull) != 0 && string(item.Pull) != "null") {
		return monitor.Target{}, errors.New("GitHub target does not match the requested kind or number")
	}
	return item.target(repo.GitHub, resource, kind)
}

var ErrIssueAssociation = errors.New("PR requires an explicit corresponding Issue or standalone declaration")

const closingIssuesQuery = `
query($id: ID!) {
  node(id: $id) {
    ... on PullRequest {
      id
      closingIssuesReferences(first: 2) {
        pageInfo { hasNextPage }
        nodes { id repository { nameWithOwner } }
      }
    }
  }
}`

func (s *Source) LockTarget(ctx context.Context, repo config.Repository, target monitor.Target) (string, error) {
	if target.Kind == config.Issue {
		return target.ID, nil
	}
	if issue, ok := repo.PullRequestIssues[target.Number]; ok {
		if issue == 0 {
			return target.ID, nil
		}
		resolved, _, err := s.Lookup(ctx, repo, config.Issue, issue, nil)
		return resolved.ID, err
	}
	token, err := s.token(ctx, repo.AuthProfile)
	if err != nil {
		return "", err
	}
	c := connection{source: s, token: token}
	var reply struct {
		Node *struct {
			ID                      string
			ClosingIssuesReferences *struct {
				PageInfo *struct{ HasNextPage bool }
				Nodes    []*struct {
					ID         string
					Repository struct{ NameWithOwner string }
				}
			}
		}
	}
	if err := c.graph(ctx, closingIssuesQuery, map[string]any{"id": target.ID}, &reply); err != nil {
		return "", err
	}
	if reply.Node == nil || reply.Node.ID != target.ID || reply.Node.ClosingIssuesReferences == nil {
		return "", ErrIssueAssociation
	}
	linked := reply.Node.ClosingIssuesReferences
	if linked.PageInfo == nil || linked.PageInfo.HasNextPage || len(linked.Nodes) != 1 ||
		linked.Nodes[0] == nil || !strings.EqualFold(linked.Nodes[0].Repository.NameWithOwner, repo.GitHub) ||
		linked.Nodes[0].ID == "" {
		return "", ErrIssueAssociation
	}
	return linked.Nodes[0].ID, nil
}
