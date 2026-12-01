package github

import (
	"context"
	"errors"
	"slices"

	"github.com/coco-papiyon/ariadflow/internal/config"
	"github.com/coco-papiyon/ariadflow/internal/monitor"
)

const projectQuery = `
query($owner: String!, $number: Int!, $field: String!, $after: String) {
  repositoryOwner(login: $owner) {
    ... on User { projectV2(number: $number) { ...ProjectData } }
    ... on Organization { projectV2(number: $number) { ...ProjectData } }
  }
}
fragment ProjectData on ProjectV2 {
  field(name: $field) { __typename }
  items(first: 100, after: $after) {
    pageInfo { hasNextPage endCursor }
    nodes {
      isArchived
      content { ... on Issue { id } ... on PullRequest { id } }
      fieldValueByName(name: $field) { ... on ProjectV2ItemFieldSingleSelectValue { name } }
    }
  }
}`

type projectData struct {
	Owner *struct {
		ProjectV2 *struct {
			Field *struct {
				Type string `json:"__typename"`
			}
			Items *struct {
				PageInfo *struct {
					HasNextPage bool
					EndCursor   string
				}
				Nodes []struct {
					IsArchived       bool
					Content          *struct{ ID string }
					FieldValueByName *struct{ Name string }
				}
			}
		}
	} `json:"repositoryOwner"`
}

func (c connection) loadProject(ctx context.Context, field config.ProjectStatus, key string, targets map[string]monitor.Target) (bool, error) {
	var after any
	seen := make(map[string]bool)
	allIdentifiable := true
	for {
		var reply projectData
		err := c.graph(ctx, projectQuery, map[string]any{
			"owner": field.Owner, "number": field.Number, "field": field.Field, "after": after,
		}, &reply)
		if err != nil {
			if after == nil && errors.Is(err, graphFailure("not accessible")) {
				return false, nil
			}
			return false, err
		}
		if reply.Owner == nil || reply.Owner.ProjectV2 == nil || reply.Owner.ProjectV2.Field == nil ||
			reply.Owner.ProjectV2.Field.Type != "ProjectV2SingleSelectField" {
			if after == nil {
				return false, nil
			}
			return false, errors.New("Project field disappeared during pagination")
		}
		items := reply.Owner.ProjectV2.Items
		if items == nil || items.PageInfo == nil || items.Nodes == nil {
			return false, errors.New("incomplete GitHub Project page")
		}
		for _, item := range items.Nodes {
			if item.IsArchived {
				continue
			}
			if item.Content == nil {
				allIdentifiable = false
				continue
			}
			id := item.Content.ID
			if target, ok := targets[id]; ok {
				if target.Statuses == nil {
					target.Statuses = make(map[string]string)
				}
				if item.FieldValueByName != nil {
					target.Statuses[key] = item.FieldValueByName.Name
				} else {
					target.Statuses[key] = ""
				}
				targets[id] = target
			}
		}
		if !items.PageInfo.HasNextPage {
			return allIdentifiable, nil
		}
		cursor := items.PageInfo.EndCursor
		if cursor == "" || seen[cursor] {
			return false, errors.New("GitHub Project pagination did not advance")
		}
		seen[cursor], after = true, cursor
	}
}

const mergeabilityQuery = `
query($ids: [ID!]!) {
  nodes(ids: $ids) { ... on PullRequest { id mergeable } }
}`

func (c connection) mergeability(ctx context.Context, targets map[string]monitor.Target) error {
	var ids []string
	for id, target := range targets {
		if target.Kind == config.PullRequest && target.State == "open" {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	for chunk := range slices.Chunk(ids, 50) {
		var reply struct {
			Nodes []*struct {
				ID        string
				Mergeable string
			}
		}
		if err := c.graph(ctx, mergeabilityQuery, map[string]any{"ids": chunk}, &reply); err != nil {
			return err
		}
		if len(reply.Nodes) != len(chunk) {
			return errors.New("incomplete GitHub mergeability batch")
		}
		for i, node := range reply.Nodes {
			if node == nil {
				continue
			}
			if node.ID != chunk[i] {
				return errors.New("unexpected GitHub node in mergeability batch")
			}
			if node.Mergeable == "CONFLICTING" || node.Mergeable == "MERGEABLE" {
				target := targets[node.ID]
				value := node.Mergeable == "CONFLICTING"
				target.HasConflicts = &value
				targets[node.ID] = target
			}
		}
	}
	return nil
}
