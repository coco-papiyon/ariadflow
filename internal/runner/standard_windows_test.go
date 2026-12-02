package runner

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestStandardConductorWorkflows(t *testing.T) {
	if os.Getenv("ARIADFLOW_CONDUCTOR_SMOKE") != "1" {
		t.Skip("set ARIADFLOW_CONDUCTOR_SMOKE=1 to use the installed CLI")
	}
	exe, err := exec.LookPath("conductor.exe")
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	project := filepath.Join(root, "checkout")
	if err := os.CopyFS(project, os.DirFS(filepath.Join("..", "..", "examples", "standard"))); err != nil {
		t.Fatal(err)
	}
	workflows := filepath.Join(project, ".conductor", "workflows")
	entries, err := os.ReadDir(workflows)
	if err != nil || len(entries) != 6 {
		t.Fatalf("expected six workflow templates: %v %v", entries, err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Second)
	defer cancel()
	for _, entry := range entries {
		result, err := process(ctx, exe, project, []string{"validate", filepath.Join(workflows, entry.Name())},
			environment("PYTHONUTF8=1", "CONDUCTOR_NO_UPDATE_CHECK=1"), logLimit)
		if err != nil || result.exitCode == nil || *result.exitCode != 0 {
			t.Fatalf("validate %s: %s %s %v", entry.Name(), result.stdout, result.stderr, err)
		}
	}
	fixture := filepath.Join(root, "mock tools")
	if err := os.Mkdir(fixture, 0o700); err != nil {
		t.Fatal(err)
	}
	const gh = `
$ErrorActionPreference='Stop'
$request = Get-Content -Raw -LiteralPath $args[3] | ConvertFrom-Json
$nodes = @()
if ($request.query.Contains('repositoryOwner')) {
    foreach ($id in @('I_origin','I_other','I_ready','I_waiting','I_foreign')) {
        $status = if ($id -eq 'I_origin') {'Done'} else {'Prerequisite Check'}
        $nodes += @{isArchived=$false;content=@{id=$id};fieldValueByName=@{name=$status}}
    }
    $data=@{repositoryOwner=@{projectV2=@{field=@{__typename='ProjectV2SingleSelectField'};
        items=@{nodes=$nodes; pageInfo=@{hasNextPage=$false}}}}}
} elseif ($request.query.Contains('blocking(')) {
    foreach ($id in @('I_ready','I_waiting','I_foreign')) {
        $repo=if($id -eq 'I_foreign'){'owner/other'}else{'owner/repo'}
        $nodes+=@{id=$id;state='OPEN';repository=@{nameWithOwner=$repo}}
    }
    $data=@{node=@{id=$request.variables.id;blocking=@{nodes=$nodes;pageInfo=@{hasNextPage=$false}}}}
} else {
    $id=if($request.variables.id -eq 'I_ready'){'I_origin'}else{'I_other'}
    $nodes+=@{id=$id;state='CLOSED';repository=@{nameWithOwner='owner/repo'}}
    $data=@{node=@{id=$request.variables.id;blockedBy=@{nodes=$nodes;pageInfo=@{hasNextPage=$false}}}}
}

@{data=$data} | ConvertTo-Json -Depth 15 -Compress
exit 0
`
	if err := os.WriteFile(filepath.Join(fixture, "gh.ps1"), []byte(gh), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fixture, "codex.ps1"), []byte("throw 'unexpected AI call'"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", fixture+";"+os.Getenv("PATH"))
	runDir := filepath.Join(root, "run")
	if err := os.Mkdir(runDir, 0o700); err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(runDir, "workflow.log")
	result := Run(ctx, Prepared{Directory: runDir, Worktree: project, Workflow: filepath.Join(workflows, "check-prerequisites.yaml"), LogPath: log},
		Input{Version: 1, RunID: "fixture", Repository: Repository{ID: "repo", FullName: "owner/repo"}, Target: Target{NodeID: "I_origin", Kind: "issue", Number: 123}})
	var body WorkflowResult
	if err := json.Unmarshal([]byte(result.ResultJSON), &body); err != nil || body.Code != "dependent_prerequisites_satisfied" ||
		strings.Join(body.IssueNodeIDs, ",") != "I_ready" {
		contents, _ := os.ReadFile(log)
		t.Fatalf("standard workflow result %+v: %v; log=%q", result, err, contents)
	}
}

func TestStandardWorkflowPipeline(t *testing.T) {
	if os.Getenv("ARIADFLOW_CONDUCTOR_SMOKE") != "1" {
		t.Skip("set ARIADFLOW_CONDUCTOR_SMOKE=1 to use the installed CLI")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 180*time.Second)
	defer cancel()
	root := t.TempDir()
	project, remote := filepath.Join(root, "checkout"), filepath.Join(root, "remote.git")
	if err := os.CopyFS(project, os.DirFS(filepath.Join("..", "..", "examples", "standard"))); err != nil {
		t.Fatal(err)
	}
	git := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(ctx, "git.exe", args...)
		cmd.Dir = dir
		output, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("Git %v: %s %v", args, output, err)
		}
		return strings.TrimSpace(string(output))
	}
	git(root, "init", "--bare", remote)
	git(project, "init", "--initial-branch=main")
	git(project, "config", "user.name", "Ariadflow test")
	git(project, "config", "user.email", "fixture@example.invalid")
	git(project, "add", ".")
	git(project, "commit", "-m", "Trusted workflow fixture")
	git(project, "remote", "add", "origin", remote)
	git(project, "push", "origin", "main")
	sha := git(project, "rev-parse", "HEAD")
	fixture := filepath.Join(root, "mock tools")
	if err := os.Mkdir(fixture, 0o700); err != nil {
		t.Fatal(err)
	}
	const gh = `
$ErrorActionPreference='Stop'
if ($args[0] -eq 'pr' -and $args[1] -eq 'list') { '[]' }
elseif ($args[0] -eq 'pr' -and $args[1] -eq 'create') { 'https://github.com/owner/repo/pull/7' }
elseif ($args[0] -eq 'pr' -and $args[1] -eq 'view') {
    $head = ((& git ls-remote origin refs/heads/ariadflow/issue-123) -split '\s+')[0]
    if (Test-Path -LiteralPath (Join-Path $PSScriptRoot 'changed-head')) { $head = 'f' * 40 }
    $base = ((& git ls-remote origin refs/heads/main) -split '\s+')[0]
    @{number=7;state='OPEN';url='https://github.com/owner/repo/pull/7';headRefOid=$head;baseRefOid=$base;
        headRefName='ariadflow/issue-123';baseRefName='main';isCrossRepository=$false;mergeable='MERGEABLE';mergeStateStatus='CLEAN';
        reviewDecision='';statusCheckRollup=@()} | ConvertTo-Json -Depth 8 -Compress
}
elseif ($args[0] -eq 'issue' -and $args[1] -eq 'comment') { 'https://github.com/owner/repo/issues/123#issuecomment-1' }
elseif ($args[0] -eq 'api' -and $args[1] -eq 'user') { '{"login":"fixture"}' }
elseif ($args[0] -eq 'api' -and $args[1] -eq 'repos/owner/repo/issues/123') { '{"node_id":"I_origin","number":123}' }
elseif ($args[0] -eq 'api' -and $args[-1] -like '*issues/123/comments*') { '[]' }
elseif ($args[0] -eq 'api' -and $args[-1] -like '*pulls/7/*') { '[]' }
elseif ($args[0] -eq 'api' -and $args[1] -eq '--method' -and $args[3] -eq 'repos/owner/repo/pulls/7/reviews') {
    $review=Get-Content -LiteralPath $args[-1] -Raw | ConvertFrom-Json
    if (!$review.commit_id -or $review.event -ne 'COMMENT') { throw 'Review was not bound to the PR commit' }
    '{"id":1}'
}
else { throw 'Unexpected fixture API request' }
exit 0
`
	const codex = `
$ErrorActionPreference='Stop'
$arguments = [string[]]$args
$prompt = $input -join ' '
$workspace = $arguments[[Array]::IndexOf($arguments,'--cd')+1]
$answer = $arguments[[Array]::IndexOf($arguments,'--output-last-message')+1]
if ($prompt -like '*Write or revise*') {
    $design = Join-Path $workspace 'docs/design/issue-123.md'
    [void](New-Item -ItemType Directory -Force (Split-Path -Parent $design))
    Set-Content -LiteralPath $design -Value '# Design fixture' -Encoding utf8
} elseif ($prompt -like '*Implement the approved design*') {
    Set-Content -LiteralPath (Join-Path $workspace 'implemented.txt') -Value 'fixture' -Encoding utf8
} elseif ($prompt -like '*Fix the actionable PR review findings*') {
    Set-Content -LiteralPath (Join-Path $workspace 'implemented.txt') -Value 'fixed' -Encoding utf8
} elseif ($prompt -like '*Resolve the merge from base*') {
    Set-Content -LiteralPath (Join-Path $workspace 'implemented.txt') -Value 'resolved' -Encoding utf8
    & git -C $workspace add -- implemented.txt
    if ($LASTEXITCODE -ne 0) { throw 'Could not stage the resolved conflict' }
} elseif ($prompt -notlike '*Independently review*' -and $prompt -notlike '*Review * independently*') {
    throw 'Unexpected fixture Codex request'
}
Set-Content -LiteralPath $answer -Value '{"ok":true,"message":"fixture"}' -Encoding utf8
exit 0
`
	const adapter = `
$ErrorActionPreference='Stop'
$arguments=[string[]]$args
$promptFile=$arguments[[Array]::IndexOf($arguments,'-prompt-file')+1]
$prompt=Get-Content -LiteralPath $promptFile -Raw
$workspace=$arguments[[Array]::IndexOf($arguments,'-cwd')+1]
$run=Split-Path -Leaf (Split-Path -Parent $promptFile)
if ($run -like '*-resumed') {
    if ($prompt -notlike '*Independently review*' -and $prompt -notlike '*Review * independently*') { throw 'Checkpoint repeated completed work' }
    '{"decision":{"ok":true,"message":"resumed from checkpoint"}}'
} elseif ($prompt -like '*Implement the approved design*') {
    Set-Content -LiteralPath (Join-Path $workspace 'implemented.txt') -Value 'fixture' -Encoding utf8
    '{"decision":{"ok":true,"message":"editing finished"}}'
} else {
    '{"limit":{"limit_id":"codex","account_fingerprint":"test-account","reset_at":"2030-01-01T00:00:00Z","windows":1}}'
}
exit 0
`
	for name, body := range map[string]string{"gh.ps1": gh, "codex.ps1": codex, "adapter.ps1": adapter} {
		if err := os.WriteFile(filepath.Join(fixture, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", fixture+";"+os.Getenv("PATH"))
	for _, test := range []struct{ name, code string }{
		{"design", "design_review_requested"}, {"develop", "pr_created"}, {"pr-review", "merge_ready"},
		{"pr-review-fix", "fix_completed"}, {"pr-conflict-fix", "conflict_resolved"},
	} {
		target := Target{NodeID: "I_origin", Kind: "issue", Number: 123}
		if strings.HasPrefix(test.name, "pr-") {
			head := git(root, "--git-dir", remote, "rev-parse", "refs/heads/ariadflow/issue-123")
			git(root, "--git-dir", remote, "update-ref", "refs/pull/7/head", head)
			target = Target{NodeID: "P_7", Kind: "pull_request", Number: 7}
		}
		if test.name == "pr-conflict-fix" {
			if err := os.WriteFile(filepath.Join(project, "implemented.txt"), []byte("base side\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			git(project, "add", "implemented.txt")
			git(project, "commit", "-m", "Introduce overlapping base fixture")
			git(project, "push", "origin", "main")
		}
		input := Input{Version: 1, WorkflowRevision: sha, Repository: Repository{ID: "repo", FullName: "owner/repo"}, Target: target}
		prepared := Prepared{Worktree: project, Workflow: filepath.Join(project, ".conductor", "workflows", test.name+".yaml")}
		check := func(run, expected string) WorkflowResult {
			t.Helper()
			prepared.Directory = filepath.Join(root, "runs", run)
			if err := os.MkdirAll(prepared.Directory, 0o700); err != nil {
				t.Fatal(err)
			}
			prepared.LogPath = filepath.Join(prepared.Directory, "workflow.log")
			input.RunID = run
			result := Run(ctx, prepared, input)
			var response WorkflowResult
			if err := json.Unmarshal([]byte(result.ResultJSON), &response); err != nil || response.Code != expected {
				contents, _ := os.ReadFile(prepared.LogPath)
				t.Fatalf("%s: %+v %v; log=%q", run, result, err, contents)
			}
			return response
		}
		if test.name == "develop" || test.name == "pr-review" {
			prepared.CodexAdapter = filepath.Join(fixture, "adapter.ps1")
			input.CodexAutoResume, input.CodexProfile = true, "default"
			waiting := check(test.name, "codex_usage_limit")
			if waiting.CodexResume == nil || waiting.CodexResume.ID != "codex" {
				t.Fatalf("missing Codex usage limit: %+v", waiting)
			}
			checkpoint, err := Checkpoint(root, test.name, waiting.CodexResume.CheckpointID)
			if err != nil {
				t.Fatal(err)
			}
			input.CheckpointPath = checkpoint
			input.Trigger = Trigger{Kind: "codex_resume", OriginRunID: test.name, CheckpointID: waiting.CodexResume.CheckpointID}
			if test.name == "pr-review" {
				changed := filepath.Join(fixture, "changed-head")
				if err := os.WriteFile(changed, nil, 0o600); err != nil {
					t.Fatal(err)
				}
				check(test.name+"-changed", "checkpoint_changed")
				if err := os.Remove(changed); err != nil {
					t.Fatal(err)
				}
			}
			check(test.name+"-resumed", test.code)
		} else {
			check(test.name, test.code)
		}
	}
	if contents := git(root, "--git-dir", remote, "show", "refs/heads/ariadflow/issue-123:implemented.txt"); contents != "resolved" {
		t.Fatalf("implementation was not pushed to the local fixture: %q", contents)
	}
}
