// Package github reads and updates registered targets on GitHub.com.
package github

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

type Source struct {
	base  *url.URL
	http  *http.Client
	token func(context.Context, string) (string, error)
}

func New() *Source {
	return &Source{
		base: &url.URL{Scheme: "https", Host: "api.github.com"},
		http: &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}},
		token: ghToken,
	}
}

func ghToken(ctx context.Context, profile string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	args := []string{"auth", "token", "--hostname", "github.com"}
	if profile != "default" {
		args = append(args, "--user", profile)
	}
	cmd := exec.CommandContext(ctx, "gh", args...)
	data, err := cmd.Output()
	value := strings.TrimSpace(string(data))
	if err != nil || value == "" || strings.ContainsAny(value, "\r\n") {
		// Neither subprocess diagnostics nor authentication data belong in logs.
		return "", fmt.Errorf("cannot read GitHub credential for gh profile %s", profile)
	}
	return value, nil
}

type APIError struct {
	Status int
	Retry  time.Time
}

func (e *APIError) Error() string {
	if !e.Retry.IsZero() || e.Status == http.StatusTooManyRequests {
		return fmt.Sprintf("GitHub rate limited (HTTP %d)", e.Status)
	}
	return fmt.Sprintf("GitHub HTTP %d", e.Status)
}

type connection struct {
	source *Source
	token  string
}

func (c connection) request(ctx context.Context, endpoint *url.URL, payload any, out any) (http.Header, error) {
	method := http.MethodGet
	if payload != nil {
		method = http.MethodPost
	}
	return c.send(ctx, method, endpoint, payload, out)
}

func (c connection) send(ctx context.Context, method string, endpoint *url.URL, payload any, out any) (http.Header, error) {
	if endpoint.Scheme != c.source.base.Scheme || endpoint.Host != c.source.base.Host || endpoint.User != nil {
		return nil, errors.New("GitHub pagination points outside the API host")
	}
	var body io.Reader
	if payload != nil {
		data, err := json.Marshal(payload)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint.String(), body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	response, err := c.source.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK && !(response.StatusCode == http.StatusNoContent && out == nil) {
		failure := &APIError{Status: response.StatusCode}
		now := time.Now()
		if n, err := strconv.ParseUint(response.Header.Get("Retry-After"), 10, 32); err == nil && n > 0 {
			failure.Retry = now.Add(time.Duration(n) * time.Second)
		} else if date, err := http.ParseTime(response.Header.Get("Retry-After")); err == nil {
			failure.Retry = date
		}
		if response.Header.Get("X-RateLimit-Remaining") == "0" {
			if n, err := strconv.ParseInt(response.Header.Get("X-RateLimit-Reset"), 10, 64); err == nil {
				if reset := time.Unix(n, 0); reset.After(failure.Retry) {
					failure.Retry = reset
				}
			}
		}
		return nil, failure
	}
	if out == nil {
		return response.Header, nil
	}
	decoder := json.NewDecoder(response.Body)
	if err := decoder.Decode(out); err != nil {
		return nil, fmt.Errorf("decode GitHub response: %w", err)
	}
	var extra json.RawMessage
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, errors.New("GitHub response did not end after one JSON value")
	}
	return response.Header, nil
}

type graphFailure string

func (e graphFailure) Error() string { return "GitHub GraphQL: " + string(e) }

func (c connection) graph(ctx context.Context, query string, variables map[string]any, out any) error {
	var reply struct {
		Data   json.RawMessage
		Errors []struct{ Type string }
	}
	_, err := c.request(ctx, c.source.base.JoinPath("graphql"), map[string]any{
		"query": query, "variables": variables,
	}, &reply)
	if err != nil {
		return err
	}
	if len(reply.Errors) != 0 {
		kind := "query failed"
		for _, item := range reply.Errors {
			switch item.Type {
			case "RATE_LIMITED":
				return &APIError{Status: http.StatusTooManyRequests}
			case "NOT_FOUND", "FORBIDDEN":
				kind = "not accessible"
			default:
				return graphFailure("query failed")
			}
		}
		return graphFailure(kind)
	}
	if len(reply.Data) == 0 || bytes.Equal(reply.Data, []byte("null")) {
		return errors.New("GitHub GraphQL response did not include data")
	}
	if err := json.Unmarshal(reply.Data, out); err != nil {
		return fmt.Errorf("decode GitHub GraphQL data: %w", err)
	}
	return nil
}
