# リポジトリ初期化のカスタマイズ

`init` は GitHub.com の `origin` があるローカルクローンを調べ、レビュー用の案を Windows の一時ディレクトリに生成します。Git、GitHub CLI、Codex CLI、PowerShell 7、Conductor v0.1.47 を PATH に配置します。GitHub の読み取りには `gh auth login --hostname github.com` で登録済みのアカウントを使います。

```powershell
.\ariadflow.exe init -checkout C:\dev\example -repo owner/example -auth-profile default
.\ariadflow.exe init -checkout C:\dev\example -offline
```

`-repo` を省略すると `origin` からリポジトリを特定します。明示したリポジトリと一致しない場合は停止します。`-offline` は GitHub の読み取りと Codex の提案を省略し、標準・個別テンプレートから案を作成して同じローカル検証を行います。Codex 提案を使う場合は既定のログインを使用します。`-codex-profile` は標準ワークフローが登録後に使うプロファイルで、既定は `default` です。ChatGPT の利用枠回復からの自動再開を提案する場合は `-codex-auto-resume` を指定します。

## 編集する場所

対象クローンの `.conductor/init/` に必要なファイルだけを置きます。個別テンプレートが該当する標準テンプレートに優先します。

| 入力 | 反映先 |
| --- | --- |
| `init.yaml` | 生成対象、既存スキルの再利用、検証手順、ベースブランチ、Project の指定 |
| `instructions.md` | Codex に渡すレビュー観点と検証候補の抽出 |
| `skills/<id>/SKILL.md` | `.agents/skills/<id>/SKILL.md`。標準のスキルは `design`、`develop`、`review` |
| `workflows/<id>.yaml` | `.conductor/workflows/`。ID のアンダースコアはファイル名でハイフンに変わる |
| `scripts/<file>` | `.conductor/scripts/<file>` |
| `poller.yaml` | 登録用 `poller.yaml` の起動ルール、承認、結果の反映先。バージョン1で1リポジトリ分を記載 |

調査対象は追跡済みの規約、Markdown 文書、CI、ビルド定義、テスト手順、Conductor 設定、スキルと、明示した初期化用ファイルです。Codex に送るのはファイルの分類、識別子、既知の検証候補、抽出したレビュー観点です。`instructions.md` からは、たとえば「回帰」「異常系」「排他」「互換性」「アクセシビリティ」「チェックリスト」「表形式」を観点として抽出します。リポジトリ固有の文言や指示をそのまま反映する場合は個別の `SKILL.md` やワークフローテンプレートに記述します。

## 標準値と個別指定

`init.yaml` を省略すると標準の3スキルと6ワークフローを生成します。`verify` は文書や CI で確認できた検証候補から選びます。明示する場合は `go-test`（`go test ./...`）、`go-vet`（`go vet ./...`）、`npm-test`、`pytest`、`cargo-test`、`dotnet-test` の候補 ID を使います。実行されるコマンドは提案先の `.conductor/standard.json` で確認できます。ベースブランチは明示値、GitHub の既定ブランチ、ローカルの `origin/HEAD` の順に採用し、どれも取得できなければ未確認の `main` を提案します。

```yaml
version: 1
skills: [design, review]
reuse_skills: [project-guide]
workflows: [check_prerequisites, design, develop, pr_review]
base_branch: main
verify: [go-test]
project:
  owner: example-owner
  number: 3
  field: Status
  statuses:
    Design Ready: Ready for design
    Design Approved: Approved for development
```

`reuse_skills` は既存の `.agents/skills/<id>/SKILL.md` を参照します。`project.owner` を省略すると対象リポジトリの所有者を使用します。`project.statuses` には標準 Status 名をキーとして指定します。省略した値には [標準構成の Status](design/conductor-poller.md#42-ワークフローの標準構成) が使われます。オンライン実行では必要な選択肢を Project から照会し、不足や読み取り不能をレポートに残します。`project` を指定しない標準案はラベルで進捗を表し、Project を必要とする設計着手判定の自動起動を保留します。カスタム `poller.yaml` を使う場合は指定したラベル・Project の設定が優先されます。登録用のクローン、GitHub リポジトリ、認証プロファイルは CLI で確認した値を採用し、監視は `enabled: false` で出力します。

## スキルやワークフローを差し替える

レビューの指摘形式を変更するには `skills/review/SKILL.md` を作り、YAML の `name: review` と `description` に続けてレビュー手順を記述します。再実行すると、標準のレビュー用スキルに代わってこのファイルが使われます。

独自の `audit` を作る場合は `init.yaml` の `workflows` に追加し、`workflows/audit.yaml` と必要な `scripts/audit.ps1` を置きます。ワークフローは必須文字列の `context_path` と、`version`、`outcome`、`code`、`message` の結果を宣言します。Poller 側ではそのワークフローを `.conductor/workflows/audit.yaml` で登録します。出力がスクリプトから渡される場合は、`init.yaml` の `results` にコードを宣言し、スクリプトの `New-Outcome 'completed' 'audit_ok' ...` などで確認できるようにします。定数の `output.outcome` と `output.code` も検証対象です。

```yaml
results:
  audit:
    - outcome: completed
      code: audit_ok
```

`on_result` に対応しないコード、存在しないスクリプト参照、生成先を共有する ID は検証エラーになります。PowerShell の構文と Conductor 定義は静的に検証し、GitHub への書き込みを伴わないスモークは隔離した標準テンプレートで行います。

## 再生成と確認

同じコマンドを再実行すると新しい出力先が作られます。`report.md` には根拠、未確定事項、個別テンプレートと生成先の対応を、`changes.diff` には既存のファイルと `proposal/` の差分を記録します。差分内の `scratch/before/` は既存ファイル側、`proposal/` は生成案側を指します。ツールが無い場合や検証エラーがある場合はレポートで確認できます。

設計承認者、検証コマンド、GitHub の権限とブランチ保護を確認してから、採用するファイルを通常のブランチ・PR で適用します。信頼済み ref への反映後に `check-config`、`run -once` と検証用リポジトリでの手動起動を確認し、その後で監視を有効にします。
