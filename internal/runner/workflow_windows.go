package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/coco-papiyon/ariadflow/internal/codex"
	"github.com/coco-papiyon/ariadflow/internal/config"
	"github.com/coco-papiyon/ariadflow/internal/monitor"
)

const (
	logLimit     = 10 * 1024 * 1024
	logRetention = 30 * 24 * time.Hour
)

var (
	validSHA   = regexp.MustCompile(`^(?:[a-f0-9]{40}|[a-f0-9]{64})$`)
	validRunID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,100}$`)
	resultCode = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
	secrets    = regexp.MustCompile(`(?i)(?:github_pat_[a-z0-9_]{20,}|gh[pousr]_[a-z0-9]{20,}|sk-(?:proj-)?[a-z0-9_-]{24,}|bearer[ \t]+[a-z0-9._~-]{12,})`)
)

type Prepared struct {
	Directory, Worktree, Workflow, Revision, LogPath string
	CodexAdapter                                     string
}

type Input struct {
	Version          int        `json:"version"`
	RunID            string     `json:"run_id"`
	ConfigRevision   string     `json:"config_revision"`
	WorkflowID       string     `json:"workflow_id"`
	WorkflowRevision string     `json:"workflow_revision"`
	CodexProfile     string     `json:"codex_profile,omitempty"`
	CodexAutoResume  bool       `json:"codex_auto_resume,omitempty"`
	CheckpointPath   string     `json:"checkpoint_path,omitempty"`
	Repository       Repository `json:"repository"`
	Target           Target     `json:"target"`
	Trigger          Trigger    `json:"trigger"`
}

type Repository struct {
	ID       string `json:"id"`
	FullName string `json:"full_name"`
}

type Target struct {
	Kind      string    `json:"kind"`
	NodeID    string    `json:"node_id"`
	Number    int       `json:"number"`
	URL       string    `json:"url"`
	UpdatedAt time.Time `json:"updated_at"`
}

func TargetFrom(target monitor.Target) Target {
	return Target{target.Kind, target.ID, target.Number, target.URL, target.UpdatedAt}
}

type Trigger struct {
	Kind         string     `json:"kind"`
	RuleID       string     `json:"rule_id,omitempty"`
	DetectedAt   *time.Time `json:"detected_at,omitempty"`
	RequestedAt  time.Time  `json:"requested_at"`
	OriginRunID  string     `json:"origin_run_id,omitempty"`
	CheckpointID string     `json:"checkpoint_id,omitempty"`
}

type WorkflowResult struct {
	Version      int          `json:"version"`
	Outcome      string       `json:"outcome"`
	Code         string       `json:"code"`
	Message      *string      `json:"message"`
	IssueNodeIDs []string     `json:"issue_node_ids,omitempty"`
	CodexResume  *CodexResume `json:"codex_resume,omitempty"`
}

type CodexResume struct {
	codex.Limit
	CheckpointID string `json:"checkpoint_id"`
}

type Result struct {
	ExitCode                                 *int
	ResultJSON                               string
	Failure                                  string
	Interrupted, TimedOut, NeedsConfirmation bool
	WorkflowRevision                         string
	ResumeAttention                          string
}

func Prepare(ctx context.Context, dataDir, runID string, repo config.Repository, workflow config.Workflow) (Prepared, error) {
	return prepareAt(ctx, dataDir, runID, repo, workflow, "")
}

func PrepareResume(ctx context.Context, dataDir, runID string, repo config.Repository, workflow config.Workflow, revision string) (Prepared, error) {
	if !validSHA.MatchString(revision) {
		return Prepared{}, errors.New("saved workflow SHA is invalid")
	}
	return prepareAt(ctx, dataDir, runID, repo, workflow, revision)
}

func prepareAt(ctx context.Context, dataDir, runID string, repo config.Repository, workflow config.Workflow, pinned string) (Prepared, error) {
	if !validRunID.MatchString(runID) {
		return Prepared{}, errors.New("invalid generated run ID")
	}
	git, err := exec.LookPath("git.exe")
	if err != nil {
		return Prepared{}, errors.New("Git executable is unavailable")
	}
	root, err := gitCommand(ctx, git, repo.Checkout, "rev-parse", "--show-toplevel")
	if err != nil || !strings.EqualFold(filepath.Clean(root), filepath.Clean(repo.Checkout)) {
		return Prepared{}, errors.New("checkout is not the registered Git worktree root")
	}
	origin, err := gitCommand(ctx, git, repo.Checkout, "remote", "get-url", "origin")
	if err != nil || !matchesOrigin(origin, repo.GitHub) {
		return Prepared{}, errors.New("checkout origin does not match the registered GitHub repository")
	}
	ref, err := remoteRef(repo.TrustedRef)
	if err != nil {
		return Prepared{}, err
	}
	runs := filepath.Join(dataDir, "runs")
	if err := privateDirectory(runs); err != nil && !os.IsExist(err) {
		return Prepared{}, err
	}
	stat, err := os.Lstat(runs)
	if err != nil || !stat.IsDir() {
		return Prepared{}, errors.New("runs path must be a directory")
	}
	directory := filepath.Join(runs, runID)
	if err := privateDirectory(directory); err != nil {
		return Prepared{}, err
	}
	p := Prepared{Directory: directory, Worktree: filepath.Join(directory, "checkout"),
		LogPath: filepath.Join(directory, "workflow.log")}
	refDest := "refs/ariadflow/" + runID
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = gitCommand(cleanup, git, repo.Checkout, "update-ref", "-d", refDest)
	}()
	if _, err := gitCommand(ctx, git, repo.Checkout, "fetch", "--no-tags", "--no-recurse-submodules",
		"--no-write-fetch-head", "origin", "+"+ref+":"+refDest); err != nil {
		return p, fmt.Errorf("fetch trusted ref: %w", err)
	}
	p.Revision, err = gitCommand(ctx, git, repo.Checkout, "rev-parse", "--verify", refDest+"^{commit}")
	if err != nil || !validSHA.MatchString(p.Revision) {
		return p, errors.New("trusted ref did not resolve to a commit")
	}
	if pinned != "" {
		resolved, err := gitCommand(ctx, git, repo.Checkout, "rev-parse", "--verify", pinned+"^{commit}")
		if err != nil || resolved != pinned {
			return p, errors.New("saved workflow commit is unavailable")
		}
		p.Revision = pinned
	}
	if _, err := gitCommand(ctx, git, repo.Checkout, "worktree", "add", "--detach", p.Worktree, p.Revision); err != nil {
		return p, fmt.Errorf("create trusted worktree: %w", err)
	}
	p.Workflow, err = workflowFile(p.Worktree, workflow.Path)
	return p, err
}

func matchesOrigin(remote, github string) bool {
	if strings.HasPrefix(remote, "git@github.com:") {
		return strings.EqualFold(strings.TrimSuffix(strings.TrimPrefix(remote, "git@github.com:"), ".git"), github)
	}
	address, err := url.Parse(remote)
	if err != nil || !strings.EqualFold(address.Host, "github.com") || address.RawQuery != "" || address.Fragment != "" {
		return false
	}
	supported := (address.Scheme == "https" && address.User == nil) ||
		(address.Scheme == "ssh" && address.User != nil && address.User.String() == "git")
	return supported && strings.EqualFold(strings.TrimSuffix(strings.TrimPrefix(address.Path, "/"), ".git"), github)
}

func remoteRef(ref string) (string, error) {
	switch {
	case strings.HasPrefix(ref, "refs/remotes/origin/"):
		return "refs/heads/" + strings.TrimPrefix(ref, "refs/remotes/origin/"), nil
	case strings.HasPrefix(ref, "refs/heads/"), strings.HasPrefix(ref, "refs/tags/"):
		return ref, nil
	default:
		return "", errors.New("trusted_ref must name an origin branch or tag")
	}
}

func gitCommand(ctx context.Context, git, dir string, args ...string) (string, error) {
	result, err := process(ctx, git, dir, append([]string{"-c", "core.hooksPath=NUL", "-C", dir}, args...),
		environment("GIT_TERMINAL_PROMPT=0", "GCM_INTERACTIVE=Never"), 64*1024)
	if err != nil {
		return "", err
	}
	if result.exitCode == nil || *result.exitCode != 0 {
		return "", errors.New("Git command failed; verify the checkout, origin and Git authentication")
	}
	if result.truncated {
		return "", errors.New("Git command output exceeded the limit")
	}
	return strings.TrimSpace(string(result.stdout)), nil
}

func DiscardWorktree(p Prepared, repo config.Repository) {
	if p.Worktree == "" || filepath.Clean(p.Worktree) != filepath.Join(p.Directory, "checkout") {
		return
	}
	parent, err := filepath.EvalSymlinks(p.Directory)
	path, resolveErr := filepath.EvalSymlinks(p.Worktree)
	if err != nil || resolveErr != nil || !strings.EqualFold(path, filepath.Join(parent, "checkout")) {
		return
	}
	git, err := exec.LookPath("git.exe")
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// Git refuses to remove a dirty worktree without --force.
	_, _ = gitCommand(ctx, git, repo.Checkout, "worktree", "remove", "--", p.Worktree)
}

func workflowFile(worktree, path string) (string, error) {
	resolved, err := filepath.EvalSymlinks(filepath.Join(worktree, filepath.FromSlash(path)))
	if err != nil {
		return "", errors.New("workflow file was not found in the trusted commit")
	}
	relative, err := filepath.Rel(worktree, resolved)
	if err != nil || !filepath.IsLocal(relative) {
		return "", errors.New("workflow path escapes the trusted worktree")
	}
	info, err := os.Stat(resolved)
	if err != nil || !info.Mode().IsRegular() {
		return "", errors.New("workflow path must point to a regular file")
	}
	return resolved, nil
}

func Run(ctx context.Context, prepared Prepared, input Input) Result {
	exe, err := exec.LookPath("conductor.exe")
	if err != nil {
		return Result{Failure: "Conductor executable is unavailable"}
	}
	extra := []string{"PYTHONUTF8=1", "CONDUCTOR_NO_UPDATE_CHECK=1", "CONDUCTOR_HOME=" + filepath.Join(prepared.Directory, "conductor")}
	if prepared.CodexAdapter != "" {
		extra = append(extra, "ARIADFLOW_EXECUTABLE="+prepared.CodexAdapter)
	}
	env := environment(extra...)
	version, err := process(ctx, exe, prepared.Worktree, []string{"--version"}, env, 4096)
	if ctx.Err() != nil {
		return Result{Failure: ctx.Err().Error(), Interrupted: true, TimedOut: errors.Is(ctx.Err(), context.DeadlineExceeded)}
	}
	if err != nil || version.exitCode == nil || *version.exitCode != 0 || strings.TrimSpace(string(version.stdout)) != "Conductor v0.1.47" {
		return Result{Failure: "Conductor v0.1.47 is required"}
	}
	path := filepath.Join(prepared.Directory, "context.json")
	data, err := json.MarshalIndent(input, "", "  ")
	if err == nil {
		err = os.WriteFile(path, data, 0o600)
	}
	if err != nil {
		return Result{Failure: "could not write the run context"}
	}
	log, err := os.OpenFile(prepared.LogPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return Result{Failure: "could not open the run log"}
	}
	output, processErr := process(ctx, exe, prepared.Worktree,
		[]string{"--silent", "run", prepared.Workflow, "--no-interactive", "--input", "context_path=" + path},
		env, logLimit)
	result := classify(output, processErr)
	buffer := &limitedBuffer{limit: logLimit}
	_, _ = fmt.Fprintln(buffer, "[stdout]")
	_, _ = buffer.Write(secrets.ReplaceAll(output.stdout, []byte("[redacted]")))
	_, _ = fmt.Fprintln(buffer, "\n[stderr]")
	_, _ = buffer.Write(secrets.ReplaceAll(output.stderr, []byte("[redacted]")))
	_, writeErr := log.Write(buffer.Bytes())
	if errors.Join(writeErr, log.Close()) != nil && result.Failure == "" {
		result.Failure = "could not save the run log"
	}
	return result
}

func classify(output processResult, runErr error) Result {
	result := Result{ExitCode: output.exitCode}
	switch {
	case errors.Is(runErr, context.DeadlineExceeded):
		result.Failure, result.Interrupted, result.TimedOut = "timeout", true, true
	case errors.Is(runErr, context.Canceled):
		result.Failure, result.Interrupted = "stopped", true
	case runErr != nil || output.exitCode == nil:
		result.Failure = "process failure"
	case *output.exitCode != 0:
		result.Failure = "nonzero Conductor exit"
	case len(bytes.TrimSpace(output.stdout)) == 0:
		result.Failure = "missing workflow result"
	default:
		body, decodeErr := decodeWorkflowResult(output.stdout)
		if output.truncated || !utf8.Valid(output.stdout) || decodeErr != nil ||
			body.Version != 1 || !resultCode.MatchString(body.Code) || body.Message == nil {
			result.Failure = "invalid workflow result"
		} else {
			switch body.Outcome {
			case "completed", "waiting", "blocked", "noop", "tool_error":
				*body.Message = secrets.ReplaceAllString(*body.Message, "[redacted]")
				data, _ := json.Marshal(body)
				result.ResultJSON = string(data)
			default:
				result.Failure = "invalid workflow outcome"
			}
		}
	}
	result.NeedsConfirmation = output.started && result.ResultJSON == ""
	return result
}

func decodeWorkflowResult(data []byte) (WorkflowResult, error) {
	// Conductor v0.1.47 renders templates as text for composite values.
	// Accept structured fields directly or as JSON-encoded strings.
	var wire struct {
		WorkflowResult
		IssueIDs json.RawMessage `json:"issue_node_ids"`
		Resume   json.RawMessage `json:"codex_resume"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return WorkflowResult{}, err
	}
	if err := decodeStructuredValue(wire.IssueIDs, &wire.WorkflowResult.IssueNodeIDs); err != nil {
		return WorkflowResult{}, err
	}
	if err := decodeStructuredValue(wire.Resume, &wire.WorkflowResult.CodexResume); err != nil {
		return WorkflowResult{}, err
	}
	return wire.WorkflowResult, nil
}

func decodeStructuredValue(body json.RawMessage, out any) error {
	if len(body) == 0 {
		return nil
	}
	if body[0] == '"' {
		var encoded string
		if err := json.Unmarshal(body, &encoded); err != nil {
			return err
		}
		body = []byte(encoded)
	}
	return json.Unmarshal(body, out)
}

func Checkpoint(dataDir, runID, checkpoint string) (string, error) {
	if !validRunID.MatchString(runID) || !validRunID.MatchString(checkpoint) {
		return "", errors.New("invalid Codex checkpoint ID")
	}
	root, err := os.OpenRoot(dataDir)
	if err != nil {
		return "", err
	}
	defer root.Close()
	relative := filepath.Join("runs", runID, "checkpoints", checkpoint+".json")
	f, err := root.Open(relative)
	if err != nil {
		return "", errors.New("saved Codex checkpoint is unavailable")
	}
	defer f.Close()
	stat, err := f.Stat()
	if err != nil || !stat.Mode().IsRegular() || stat.Size() == 0 || stat.Size() > logLimit {
		return "", errors.New("saved Codex checkpoint is invalid")
	}
	data, err := io.ReadAll(io.LimitReader(f, logLimit+1))
	if err != nil || len(data) > logLimit || !json.Valid(data) || !bytes.HasPrefix(bytes.TrimSpace(data), []byte("{")) {
		return "", errors.New("saved Codex checkpoint is invalid")
	}
	return filepath.Join(dataDir, relative), nil
}

func PruneLogs(dataDir string, now time.Time, keep map[string]bool) {
	runs := filepath.Join(dataDir, "runs")
	root, err := os.OpenRoot(dataDir)
	if err != nil {
		return
	}
	defer root.Close()
	entries, err := os.ReadDir(runs)
	if err != nil {
		return
	}
	for _, entry := range entries {
		_, active := keep[entry.Name()]
		if !entry.IsDir() || !validRunID.MatchString(entry.Name()) || active {
			continue
		}
		path := filepath.Join("runs", entry.Name(), "workflow.log")
		if stat, err := root.Lstat(path); err == nil && stat.Mode().IsRegular() && now.Sub(stat.ModTime()) >= logRetention {
			_ = root.Remove(path)
		}
	}
}
