package github

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/coco-papiyon/ariadflow/internal/config"
	"github.com/coco-papiyon/ariadflow/internal/monitor"
)

const targetNodeQuery = `
query($id: ID!) {
  node(id: $id) {
    __typename
    ... on Issue { id number state repository { nameWithOwner } }
    ... on PullRequest { id number state repository { nameWithOwner } }
  }
}`

var ErrOutOfScope = errors.New("GitHub target is outside the registered scope")

func (s *Source) TargetNode(ctx context.Context, repo config.Repository, id, kind string) (monitor.Target, error) {
	token, err := s.token(ctx, repo.AuthProfile)
	if err != nil {
		return monitor.Target{}, err
	}
	c := connection{source: s, token: token}
	var data struct {
		Node *struct {
			Type       string `json:"__typename"`
			ID, State  string
			Number     int
			Repository struct{ NameWithOwner string }
		}
	}
	if err := c.graph(ctx, targetNodeQuery, map[string]any{"id": id}, &data); err != nil {
		return monitor.Target{}, err
	}
	node := data.Node
	if node == nil {
		return monitor.Target{}, errors.New("GitHub did not return the target node")
	}
	want := "Issue"
	if kind == config.PullRequest {
		want = "PullRequest"
	}
	if node.ID != id || node.Type != want || node.Number <= 0 ||
		!strings.EqualFold(node.Repository.NameWithOwner, repo.GitHub) {
		return monitor.Target{}, ErrOutOfScope
	}
	return monitor.Target{ID: id, Kind: kind, Number: node.Number, State: strings.ToLower(node.State)}, nil
}

func (s *Source) ChangeLabel(ctx context.Context, repo config.Repository, target monitor.Target, label string, present bool) error {
	token, err := s.token(ctx, repo.AuthProfile)
	if err != nil {
		return err
	}
	c := connection{source: s, token: token}
	endpoint := s.base.JoinPath("repos", repo.GitHub, "issues", strconv.Itoa(target.Number), "labels")
	query := url.Values{"per_page": {"100"}}
	endpoint.RawQuery = query.Encode()
	var found bool
	seen := make(map[string]bool)
	for page := endpoint; page != nil; {
		if seen[page.String()] {
			return errors.New("GitHub repeated a label page")
		}
		seen[page.String()] = true
		var labels []struct{ Name string }
		headers, err := c.request(ctx, page, nil, &labels)
		if err != nil {
			return err
		}
		if labels == nil {
			return errors.New("GitHub label response was not an array")
		}
		for _, current := range labels {
			if strings.EqualFold(current.Name, label) {
				found = true
				label = current.Name
			}
		}
		if found {
			break
		}
		page, err = nextPage(headers, page)
		if err != nil {
			return err
		}
	}
	if found == present {
		return nil
	}
	endpoint.RawQuery = ""
	if present {
		_, err = c.send(ctx, http.MethodPost, endpoint, map[string][]string{"labels": {label}}, nil)
		return err
	}
	// A single escaped name can contain slash characters.
	endpoint.RawPath = endpoint.EscapedPath() + "/" + url.PathEscape(label)
	endpoint.Path += "/" + label
	_, err = c.send(ctx, http.MethodDelete, endpoint, nil, nil)
	return err
}

const projectItemQuery = `
query($owner:String!, $number:Int!, $field:String!, $after:String) {
  repositoryOwner(login:$owner) {
    ... on User { projectV2(number:$number) { ...EffectProject } }
    ... on Organization { projectV2(number:$number) { ...EffectProject } }
  }
}
fragment EffectProject on ProjectV2 {
  id
  field(name:$field) {
    ... on ProjectV2SingleSelectField { id options { id name } }
  }
  items(first:100,after:$after) {
    pageInfo { hasNextPage endCursor }
    nodes {
      id isArchived
      content { ... on Issue { id } ... on PullRequest { id } }
      fieldValueByName(name:$field) { ... on ProjectV2ItemFieldSingleSelectValue { name } }
    }
  }
}`

type ProjectItem struct {
	ProjectID, FieldID, ItemID, OptionID, Current string
}

var ErrProjectItemMissing = errors.New("target is not an active item in the configured Project")

func (s *Source) ReadProjectItem(ctx context.Context, repo config.Repository, targetID string, status config.StatusChange) (ProjectItem, error) {
	token, err := s.token(ctx, repo.AuthProfile)
	if err != nil {
		return ProjectItem{}, err
	}
	c := connection{source: s, token: token}
	args := map[string]any{"owner": status.Owner, "number": status.Number, "field": status.Field, "after": nil}
	seen := make(map[string]bool)
	for {
		var reply struct {
			RepositoryOwner *struct {
				ProjectV2 *struct {
					ID    string
					Field *struct {
						ID      string
						Options []struct{ ID, Name string }
					}
					Items *struct {
						PageInfo *struct {
							HasNextPage bool
							EndCursor   string
						}
						Nodes []struct {
							ID               string
							IsArchived       bool
							Content          *struct{ ID string }
							FieldValueByName *struct{ Name string }
						}
					}
				}
			}
		}
		if err := c.graph(ctx, projectItemQuery, args, &reply); err != nil {
			return ProjectItem{}, err
		}
		if reply.RepositoryOwner == nil || reply.RepositoryOwner.ProjectV2 == nil {
			return ProjectItem{}, errors.New("configured Project could not be accessed")
		}
		project := reply.RepositoryOwner.ProjectV2
		if project.ID == "" || project.Field == nil || project.Field.ID == "" || project.Items == nil ||
			project.Items.PageInfo == nil || project.Items.Nodes == nil {
			return ProjectItem{}, errors.New("configured single-select Project field could not be resolved")
		}
		var option string
		for _, item := range project.Field.Options {
			if item.Name == status.Value {
				option = item.ID
				break
			}
		}
		if option == "" {
			return ProjectItem{}, errors.New("configured Project Status option could not be resolved")
		}
		for _, node := range project.Items.Nodes {
			if node.IsArchived || node.Content == nil || node.Content.ID != targetID {
				continue
			}
			if node.ID == "" {
				return ProjectItem{}, errors.New("missing GitHub Project item ID")
			}
			current := ""
			if node.FieldValueByName != nil {
				current = node.FieldValueByName.Name
			}
			return ProjectItem{project.ID, project.Field.ID, node.ID, option, current}, nil
		}
		page := project.Items.PageInfo
		if !page.HasNextPage {
			return ProjectItem{}, ErrProjectItemMissing
		}
		if page.EndCursor == "" || seen[page.EndCursor] {
			return ProjectItem{}, errors.New("Project pagination did not advance")
		}
		seen[page.EndCursor] = true
		args["after"] = page.EndCursor
	}
}

func (s *Source) WriteProjectItem(ctx context.Context, repo config.Repository, item ProjectItem) error {
	token, err := s.token(ctx, repo.AuthProfile)
	if err != nil {
		return err
	}
	const mutation = `mutation($input:UpdateProjectV2ItemFieldValueInput!) {
	  updateProjectV2ItemFieldValue(input:$input) { projectV2Item { id } }
	}`
	var reply struct {
		UpdateProjectV2ItemFieldValue struct{ ProjectV2Item struct{ ID string } }
	}
	err = (connection{source: s, token: token}).graph(ctx, mutation, map[string]any{"input": map[string]any{
		"projectId": item.ProjectID, "itemId": item.ItemID, "fieldId": item.FieldID,
		"value": map[string]string{"singleSelectOptionId": item.OptionID},
	}}, &reply)
	if err != nil {
		return err
	}
	if reply.UpdateProjectV2ItemFieldValue.ProjectV2Item.ID != item.ItemID {
		return errors.New("GitHub did not confirm the updated Project item")
	}
	return nil
}
