package github

import (
	"context"
	"errors"
	"net/url"
	"regexp"
	"strings"
)

var repoName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]*/[A-Za-z0-9_.-]+$`)

// OriginRepository accepts the GitHub.com origin forms that Poller can fetch.
func OriginRepository(remote string) string {
	var name string
	if strings.HasPrefix(remote, "git@github.com:") {
		name = strings.TrimPrefix(remote, "git@github.com:")
	} else {
		addr, err := url.Parse(remote)
		if err != nil || !strings.EqualFold(addr.Host, "github.com") || addr.RawQuery != "" || addr.ForceQuery || addr.Fragment != "" {
			return ""
		}
		switch {
		case addr.Scheme == "https" && addr.User == nil:
		case addr.Scheme == "ssh" && addr.User != nil && addr.User.String() == "git":
		default:
			return ""
		}
		name = strings.TrimPrefix(addr.Path, "/")
	}
	name = strings.TrimSuffix(name, ".git")
	if !repoName.MatchString(name) || strings.HasSuffix(name, "/.") || strings.HasSuffix(name, "/..") {
		return ""
	}
	return name
}

type RepositoryInfo struct {
	DefaultBranch string `json:"default_branch"`
	Permissions   *struct{ Pull, Push bool }
}

func (s *Source) InspectRepository(ctx context.Context, name, profile string) (RepositoryInfo, error) {
	var info RepositoryInfo
	if !repoName.MatchString(name) {
		return info, errors.New("invalid GitHub repository")
	}
	token, err := s.token(ctx, profile)
	if err != nil {
		return info, err
	}
	c := connection{source: s, token: token}
	var reply struct {
		RepositoryInfo
		FullName string `json:"full_name"`
	}
	_, err = c.request(ctx, s.base.JoinPath("repos", name), nil, &reply)
	if err != nil {
		return info, err
	}
	if !strings.EqualFold(name, reply.FullName) {
		return info, ErrOutOfScope
	}
	return reply.RepositoryInfo, nil
}

const projectOptionsQuery = `
query($owner:String!, $number:Int!, $field:String!) {
  repositoryOwner(login:$owner) {
    ... on User { projectV2(number:$number) { ...Options } }
    ... on Organization { projectV2(number:$number) { ...Options } }
  }
}
fragment Options on ProjectV2 {
  field(name:$field) { ... on ProjectV2SingleSelectField { options { name } } }
}`

func (s *Source) ProjectOptions(ctx context.Context, profile, owner string, number int, field string) ([]string, error) {
	token, err := s.token(ctx, profile)
	if err != nil {
		return nil, err
	}
	c := connection{source: s, token: token}
	var data struct {
		RepositoryOwner *struct {
			ProjectV2 *struct {
				Field *struct{ Options []struct{ Name string } }
			}
		}
	}
	if err := c.graph(ctx, projectOptionsQuery, map[string]any{"owner": owner, "number": number, "field": field}, &data); err != nil {
		return nil, err
	}
	if data.RepositoryOwner == nil || data.RepositoryOwner.ProjectV2 == nil || data.RepositoryOwner.ProjectV2.Field == nil ||
		data.RepositoryOwner.ProjectV2.Field.Options == nil {
		return nil, errors.New("project or single-select field is inaccessible")
	}
	var names []string
	for _, option := range data.RepositoryOwner.ProjectV2.Field.Options {
		names = append(names, option.Name)
	}
	return names, nil
}
