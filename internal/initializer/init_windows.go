// Package initializer prepares a reviewable Ariadflow proposal outside the checkout.
package initializer

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/coco-papiyon/ariadflow/internal/config"
	"github.com/coco-papiyon/ariadflow/internal/github"
	"github.com/coco-papiyon/ariadflow/internal/runner"
	"gopkg.in/yaml.v3"
)

type Options struct {
	Checkout, Repository, ID, AuthProfile, CodexProfile string
	Offline, AutoResume                                 bool
}

var runtimeName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

type runReport struct {
	Repository, Checkout, Branch, BranchSource string
	Evidence                                   inventory
	Files                                      map[string]proposedFile
	Reused, Conflicts, Notes, Checked          []string
	Plan                                       modelPlan
	Tools                                      map[string]string
	Failure                                    string
}

func Run(ctx context.Context, opt Options, output io.Writer) (directory string, runErr error) {
	tools := make(map[string]string)
	for _, name := range []string{"git", "gh", "codex", "conductor", "pwsh"} {
		tools[name] = executable(name)
	}
	if tools["git"] == "" {
		return "", errors.New("Git is required to inspect the checkout")
	}
	if !runtimeName.MatchString(opt.AuthProfile) || !runtimeName.MatchString(opt.CodexProfile) || (opt.ID != "" && !runtimeName.MatchString(opt.ID)) {
		return "", errors.New("invalid repository ID or execution profile")
	}
	rootPath, name, err := locateCheckout(ctx, tools["git"], opt.Checkout, opt.Repository)
	if err != nil {
		return "", err
	}
	root, err := os.OpenRoot(rootPath)
	if err != nil {
		return "", err
	}
	defer root.Close()
	m, err := loadManifest(root)
	if err != nil {
		return "", err
	}
	if m.Project != nil && m.Project.Owner == "" {
		m.Project.Owner, _, _ = strings.Cut(name, "/")
	}
	p, err := assemble(root, m)
	if err != nil {
		return "", err
	}
	directory, err = runner.PrivateScratch(os.TempDir(), "ariadflow-init-")
	if err != nil {
		return "", err
	}
	if rel, e := filepath.Rel(rootPath, directory); e == nil && filepath.IsLocal(rel) {
		_ = os.Remove(directory)
		return "", errors.New("the proposal directory must be outside the checkout")
	}
	report := runReport{Repository: name, Checkout: rootPath, Files: p.Files, Reused: p.Reused, Tools: tools}
	defer func() {
		if runErr != nil {
			report.Failure = runErr.Error()
		}
		runErr = errors.Join(runErr, os.WriteFile(filepath.Join(directory, "report.md"), report.markdown(), 0o600))
	}()
	util := filepath.Join(directory, "scratch")
	if err := os.Mkdir(util, 0o700); err != nil {
		return directory, err
	}
	defer os.RemoveAll(util)
	report.Evidence, report.Notes, err = inspect(ctx, tools["git"], rootPath, root)
	if err != nil {
		return directory, err
	}
	if m.Present {
		report.Evidence.add(customization+"init.yaml", "selection and overrides", nil)
	}
	fmt.Fprintf(output, "対象 %s\n調査したファイル %d 件（追跡済み文書・CI・ビルド定義・Conductor 設定と初期化用指示）\n", name, len(report.Evidence.Evidence))
	for _, e := range report.Evidence.Evidence {
		fmt.Fprintf(output, "  %s %s\n", e.ID, e.Path)
	}
	if opt.ID == "" {
		_, short, _ := strings.Cut(name, "/")
		opt.ID = strings.ToLower(short)
		if !runtimeName.MatchString(opt.ID) {
			opt.ID = "repo-" + opt.ID
		}
	}
	api := github.New()
	readCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	var remote github.RepositoryInfo
	if opt.Offline {
		report.Notes = append(report.Notes, "オフライン指定により GitHub の認証・読み取り権限と Codex の生成を保留。")
	} else {
		remote, err = api.InspectRepository(readCtx, name, opt.AuthProfile)
		if errors.Is(err, github.ErrOutOfScope) {
			cancel()
			return directory, err
		}
		if err != nil {
			report.Notes = append(report.Notes, "GitHub の読み取りと認証を確認できなかった。")
		}
		if err == nil {
			report.Checked = append(report.Checked, "選択した gh プロファイルで対象リポジトリを読み取った。")
			if remote.Permissions != nil {
				report.Checked = append(report.Checked, fmt.Sprintf("GitHub が返したリポジトリ権限 Pull=%t / Push=%t。", remote.Permissions.Pull, remote.Permissions.Push))
			}
		}
	}
	cancel()
	branch, source := chooseBranch(ctx, tools["git"], rootPath, m.BaseBranch, remote.DefaultBranch)
	if _, err := git(ctx, tools["git"], rootPath, "check-ref-format", "refs/heads/"+branch); err != nil {
		return directory, errors.New("invalid base branch")
	}
	report.Branch, report.BranchSource = branch, source
	if source == "標準値（未確認）" {
		report.Notes = append(report.Notes, "ベースブランチは標準値 main を使用。実際の既定ブランチを確認する。")
	}
	id := identity{opt.ID, name, rootPath, opt.AuthProfile, opt.CodexProfile, branch, opt.AutoResume}
	c, from, err := p.pollerConfig(root, m, id)
	if err != nil {
		return directory, err
	}
	report.verifyProject(ctx, api, opt, c, m)
	if m.Project == nil {
		report.Notes = append(report.Notes, "設計着手判定に使う Project は未設定。標準の Poller 案では Project を使う前提判定ルールを保留し、他の進捗にはラベルを使う。")
	}
	checks := available(report.Evidence)
	if !opt.Offline && tools["codex"] != "" {
		fmt.Fprintln(output, "Codex で根拠に沿った確認項目を作成しています。")
		modelDir := filepath.Join(util, "codex")
		if err := os.Mkdir(modelDir, 0o700); err != nil {
			return directory, err
		}
		plan, err := generate(ctx, tools["codex"], modelDir, report.Evidence, p, m)
		if ctx.Err() != nil {
			return directory, ctx.Err()
		}
		if err != nil {
			report.Notes = append(report.Notes, "Codex 提案を採用できなかった。標準のスキルと検出済み手順を使用。理由: "+err.Error())
		} else {
			report.Plan = plan
			checks, err = selectChecks(report.Evidence, plan.Verify)
			if err != nil {
				return directory, err
			}
		}
	} else if !opt.Offline {
		report.Notes = append(report.Notes, "Codex CLI を検出できなかったため、標準の確認項目を使用。")
	}
	if m.Verify != nil {
		checks, err = selectChecks(report.Evidence, m.Verify)
		if err != nil {
			return directory, err
		}
	}
	if len(checks) == 0 {
		report.Notes = append(report.Notes, "採用できる検証コマンドは未確定。CI や運用手順を確認してから verify を設定する。")
	}
	for _, check := range checks {
		report.Checked = append(report.Checked, fmt.Sprintf("検証コマンド候補 %s · 根拠 %s（未実行）", check.ID, strings.Join(report.Evidence.Checks[check.ID], ", ")))
	}
	enrichSkills(p, report.Plan, report.Evidence.Focus)
	if err := p.addSettings(m, branch, checks); err != nil {
		return directory, err
	}
	configBytes, err := yaml.Marshal(c)
	if err != nil {
		return directory, err
	}
	proposed := filepath.Join(directory, "proposal")
	snapshot, err := config.Parse(filepath.Join(proposed, "poller.yaml"), string(configBytes))
	if err != nil {
		return directory, err
	}
	if err := validateContracts(root, p, m, snapshot.Config); err != nil {
		return directory, err
	}
	report.Notes = append(report.Notes, snapshot.Warnings...)
	p.Files["poller.yaml"] = proposedFile{configBytes, from, false}
	p.Files["docs/ariadflow-operations.md"] = proposedFile{runbook(id, m), "標準の適用・確認手順", false}
	if err := writeProposal(proposed, p.Files); err != nil {
		return directory, err
	}
	report.Conflicts, err = makeDiff(ctx, tools["git"], directory, root, p)
	if err != nil {
		return directory, err
	}
	fmt.Fprintln(output, "生成したワークフローの構文と、標準テンプレートのオフライン実行を確認しています。")
	checked, err := externalValidation(ctx, util, proposed, p, tools)
	report.Checked = append(report.Checked, checked...)
	return directory, err
}

func chooseBranch(ctx context.Context, gitExe, root, explicit, remote string) (string, string) {
	if explicit != "" {
		return explicit, "init.yaml"
	}
	if remote != "" {
		return remote, "GitHub の既定ブランチ"
	}
	if data, err := git(ctx, gitExe, root, "symbolic-ref", "--quiet", "refs/remotes/origin/HEAD"); err == nil {
		if value, ok := strings.CutPrefix(strings.TrimSpace(string(data)), "refs/remotes/origin/"); ok && value != "" {
			return value, "ローカルの origin/HEAD"
		}
	}
	return "main", "標準値（未確認）"
}

func (r *runReport) verifyProject(ctx context.Context, api *github.Source, opt Options, c config.Config, m manifest) {
	fields := requiredOptions(c, m)
	keys := slices.SortedFunc(maps.Keys(fields), func(a, b projectField) int {
		return strings.Compare(fmt.Sprintf("%s/%d/%s", a.Owner, a.Number, a.Name), fmt.Sprintf("%s/%d/%s", b.Owner, b.Number, b.Name))
	})
	ctx, cancel := context.WithTimeout(ctx, 40*time.Second)
	defer cancel()
	for _, f := range keys {
		names := slices.Clone(fields[f])
		slices.Sort(names)
		label := fmt.Sprintf("%s / Project #%d / %s", f.Owner, f.Number, f.Name)
		if opt.Offline {
			r.Notes = append(r.Notes, "未照会の Project 選択肢 "+label+" · "+strings.Join(names, ", "))
			continue
		}
		actual, err := api.ProjectOptions(ctx, opt.AuthProfile, f.Owner, f.Number, f.Name)
		if err != nil {
			r.Notes = append(r.Notes, "Project を照会できなかった "+label+" · 検証が必要な値 "+strings.Join(names, ", "))
			continue
		}
		missing := slices.DeleteFunc(names, func(s string) bool { return slices.Contains(actual, s) })
		if len(missing) > 0 {
			r.Notes = append(r.Notes, "Project に不足する選択肢 "+label+" · "+strings.Join(missing, ", "))
			continue
		}
		r.Checked = append(r.Checked, "必要な Project 選択肢を読み取った "+label)
	}
}

func makeDiff(ctx context.Context, exe, dir string, root *os.Root, p proposal) ([]string, error) {
	var output bytes.Buffer
	var collisions []string
	for _, name := range slices.Sorted(maps.Keys(p.Files)) {
		data, err := readText(root, name)
		before := "/dev/null"
		if err == nil {
			if bytes.Equal(data, p.Files[name].Body) {
				continue
			}
			collisions = append(collisions, name+"（既存ファイルとの差分あり）")
			before = filepath.Join("scratch", "before", filepath.FromSlash(name))
			dest := filepath.Join(dir, before)
			if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
				return collisions, err
			}
			if err := os.WriteFile(dest, data, 0o600); err != nil {
				return collisions, err
			}
		} else if !errors.Is(err, fs.ErrNotExist) {
			collisions = append(collisions, name+"（既存パスを比較できないため手動確認）")
			continue
		}
		after := filepath.Join("proposal", filepath.FromSlash(name))
		result, err := runner.Tool(ctx, exe, dir, "", []string{"-c", "core.quotePath=false", "diff", "--no-index", "--no-ext-diff", "--no-textconv", "--no-color", "--", before, after})
		if err != nil || result.Code > 1 {
			return collisions, fmt.Errorf("cannot build the diff for %s", name)
		}
		output.Write(result.Output)
	}
	return collisions, os.WriteFile(filepath.Join(dir, "changes.diff"), output.Bytes(), 0o600)
}

func runbook(id identity, m manifest) []byte {
	data := fmt.Sprintf(`# Ariadflow の運用手順案

対象は %s。信頼済みの基準ブランチ案は %s。

1. 初期化レポート、changes.diff、ワークフローとスクリプトの内容を確認する。検証コマンド、設計承認者、GitHub の認証と保護ルールを決める。
2. 採用する .conductor、.agents と文書を通常のブランチ・PR で反映する。Poller 用 YAML は運用先に配置する。
3. 信頼済み ref にマージしてから check-config と run -once で確認する。ダッシュボードで対象を確認し、手動起動は書き込みが許された検証用リポジトリで試す。
4. Status やラベルの対応、設計承認、終了時の反映を確認してから enabled を true にする。
`, id.Name, id.Branch)
	if m.Project != nil {
		data += fmt.Sprintf("\nProject の確認先は %s の Project #%d、フィールドは %s。\n", m.Project.Owner, m.Project.Number, m.Project.Field)
	}
	return []byte(data)
}

func (r runReport) markdown() []byte {
	var b strings.Builder
	fmt.Fprintf(&b, "# Ariadflow 初期化レポート\n\n- リポジトリ: %s\n- ローカルクローン: %s\n- ベースブランチ: %s（%s）\n", r.Repository, r.Checkout, r.Branch, r.BranchSource)
	if r.Failure != "" {
		fmt.Fprintf(&b, "\n検証が完了していません。%s\n", r.Failure)
	}
	if r.Plan.Summary != "" {
		fmt.Fprintf(&b, "\n## Codex の提案\n\n%s\n", r.Plan.Summary)
	}
	b.WriteString("\n## 調査範囲と根拠\n\n調査元のファイル本文やアカウント情報は Codex に渡さず、分類、検証コマンド ID、レビュー観点を渡す。\n\n")
	for _, e := range r.Evidence.Evidence {
		fmt.Fprintf(&b, "- %s · %s · %s\n", e.ID, e.Category, e.Path)
	}
	b.WriteString("\n## 生成先と参照元\n\n")
	for _, name := range slices.Sorted(maps.Keys(r.Files)) {
		fmt.Fprintf(&b, "- %s ← %s\n", name, r.Files[name].Source)
	}
	for _, item := range r.Plan.Skills {
		if len(item.Evidence) > 0 {
			fmt.Fprintf(&b, "- %s の Codex 提案の根拠 · %s\n", skillPath(item.ID), strings.Join(item.Evidence, ", "))
		}
	}
	for _, path := range r.Reused {
		fmt.Fprintf(&b, "- %s · 既存ファイルを再利用\n", path)
	}
	b.WriteString("\n## 既存ファイルとの衝突\n\n")
	if len(r.Conflicts) == 0 {
		b.WriteString("比較できた範囲で衝突なし。\n")
	}
	for _, c := range r.Conflicts {
		fmt.Fprintf(&b, "- %s\n", c)
	}
	b.WriteString("\n## 検証結果\n\n")
	for _, name := range slices.Sorted(maps.Keys(r.Tools)) {
		state := "検出済み"
		if r.Tools[name] == "" {
			state = "未検出"
		}
		fmt.Fprintf(&b, "- %s · %s\n", name, state)
	}
	for _, note := range r.Checked {
		fmt.Fprintf(&b, "- %s\n", note)
	}
	b.WriteString("\n## 未確定事項\n\n- 設計承認者とブランチ保護、実行用アカウントの実際の書き込み権限を運用者が確認する。\n")
	b.WriteString("- カスタムテンプレートと検証コマンドは、採用前に人間が内容と実行手順を確認する。\n")
	for _, note := range append(slices.Clone(r.Notes), r.Plan.Notes...) {
		fmt.Fprintf(&b, "- %s\n", note)
	}
	return []byte(b.String())
}
