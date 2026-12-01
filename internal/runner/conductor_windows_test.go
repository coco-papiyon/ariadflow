package runner

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coco-papiyon/ariadflow/internal/config"
)

func TestInstalledConductor(t *testing.T) {
	if os.Getenv("ARIADFLOW_CONDUCTOR_SMOKE") != "1" {
		t.Skip("set ARIADFLOW_CONDUCTOR_SMOKE=1 to use the installed CLI")
	}
	dir := filepath.Join(t.TempDir(), "日本語 and spaces")
	if err := privateDirectory(dir); err != nil {
		t.Fatal(err)
	}
	workflow := filepath.Join(dir, "workflow.yaml")
	const yaml = `workflow:
  name: ariadflow-runner-test
  entry_point: probe
  input:
    context_path:
      type: string
      required: true
agents:
  - name: probe
    type: script
    command: pwsh.exe
    args: ['-NoLogo', '-NoProfile', '-File', './probe.ps1', '{{ workflow.input.context_path }}']
    routes:
      - to: $end
output:
  version: '{{ probe.output.version }}'
  outcome: '{{ probe.output.outcome }}'
  code: '{{ probe.output.code }}'
  message: '{{ probe.output.message }}'
`
	const script = `param([string]$ContextPath)
[Console]::OutputEncoding = [System.Text.UTF8Encoding]::new($false)
$inputData = Get-Content -LiteralPath $ContextPath -Raw -Encoding UTF8 | ConvertFrom-Json
if ($inputData.version -ne 1 -or $inputData.target.number -ne 123 -or $inputData.trigger.kind -ne 'manual') { exit 7 }
[Console]::Error.WriteLine('diagnostic from workflow')
@{version=1; outcome='completed'; code='verified'; message='日本語'} | ConvertTo-Json -Compress
`
	if err := os.WriteFile(workflow, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "probe.ps1"), []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	log := filepath.Join(dir, "workflow.log")
	result := Run(ctx, Prepared{Directory: dir, Worktree: dir, Workflow: workflow, LogPath: log}, Input{
		Version: 1, RunID: "fixture", Target: Target{Number: 123}, Trigger: Trigger{Kind: "manual"},
	})
	body, err := os.ReadFile(log)
	if result.Failure != "" || !strings.Contains(result.ResultJSON, "日本語") || !strings.Contains(result.ResultJSON, "verified") ||
		err != nil || !strings.Contains(string(body), "[stderr]") {
		t.Fatalf("Conductor result=%+v log=%q: %v", result, body, err)
	}
}

func TestTrustedGitFetch(t *testing.T) {
	checkout := os.Getenv("ARIADFLOW_GIT_SMOKE_CHECKOUT")
	if checkout == "" {
		t.Skip("set ARIADFLOW_GIT_SMOKE_CHECKOUT to a disposable ariadflow clone")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	repo := config.Repository{Checkout: checkout, GitHub: "coco-papiyon/ariadflow", TrustedRef: "refs/remotes/origin/main"}
	p, err := Prepare(ctx, t.TempDir(), "smoke", repo, config.Workflow{Path: "tests/windows-smoke/conductor.yaml"})
	if err != nil {
		t.Fatal(err)
	}
	defer DiscardWorktree(p, repo)
	if !validSHA.MatchString(p.Revision) || filepath.Base(p.Workflow) != "conductor.yaml" {
		t.Fatalf("Git fetch did not pin the workflow: %+v", p)
	}
}
