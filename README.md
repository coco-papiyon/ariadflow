# ariadflow

Windows 上で GitHub の Issue・PR を監視し、Conductor を起動する Poller。GitHub から読み取った状態をルールに照らし、該当する起動要求を SQLite に保存して実行する。 [実装計画](docs/design/conductor-poller-implementation-plan.md)

## 設定と起動

Windows x64 と Go 1.27.3 を使用する。SQLite は `modernc.org/sqlite` v1.40.1 を使用し、cgo を無効にした実行ファイルをビルドできる。

```powershell
$env:CGO_ENABLED = '0'
go build -o ariadflow.exe ./cmd/ariadflow
.\ariadflow.exe check-config -config poller.example.yaml
.\ariadflow.exe run -config poller.example.yaml -once
```

運用時は `poller.example.yaml` を `poller.yaml` にコピーし、登録内容を書き換える。GitHub CLI の `gh auth login --hostname github.com` で使用するアカウントを登録する。`auth_profile` に GitHub のログイン名を指定すると、その `gh` アカウントを使う。`default` は `gh` の現在のアカウントを使う。Project の条件を使用する場合は、対象 Project の読み取り権限が必要。 [GitHub CLI の認証情報](https://cli.github.com/manual/gh_auth_token)

相対パスは YAML のディレクトリを基準にする。ワークフローの `path` は、信頼済み ref 上のリポジトリルートからの相対パスで指定する。対象リポジトリの `enabled` を `true` にして、`.\ariadflow.exe run -config poller.yaml` で監視を開始する。終了は Ctrl+C。`-once` は設定と SQLite を確認する。

条件は `all`、`any`、`not` で組み合わせる。各条件には `label`、`assignee`、`title`、`state`、`project_status`、`has_conflicts` のいずれかを指定する。タイトルは完全一致で判定する。ラベルの変更は `add_labels` と `remove_labels` で指定する。設定から起動の循環が起き得る場合は警告を表示する。

初回取得と1時間ごとの全件照合の間は、直前の取得開始時刻から2分さかのぼって差分を確認する。Project Status と open PR のコンフリクトは更新時刻と独立に照会する。起動条件の判定に必要な値が不明なら、判定を保留する。途中のページが失敗した場合は、そのリポジトリのスナップショット、カーソル、一致状態を維持する。取得の再試行間隔はリポジトリごとに1分から最大30分まで延ばし、GitHub がそれより遅い再試行時刻を示した場合はその時刻まで待つ。

`on_create` は有効化後に作成された PR の最初の確定判定を使う。初回の判定が不明なら次回の取得で再確認する。不一致が確定した PR は、更新や再オープンで作成時の起動要求を追加しない。

## 手動起動と実行の確認

実行には PATH 上の Git と [Conductor v0.1.47](https://github.com/microsoft/conductor/releases/tag/v0.1.47) が必要。リポジトリ専用のクローンを `checkout` に指定し、GitHub 上の登録先を `origin` に設定する。`trusted_ref` には origin のブランチまたはタグを指定する。

以下は `poller.yaml` で `example` リポジトリに登録した `develop` を Issue 123 に手動で起動する例。監視が無効な登録先も手動起動できる。

```powershell
.\ariadflow.exe run -config poller.yaml -once
.\ariadflow.exe enqueue -config poller.yaml -repo example -kind issue -number 123 -workflow develop -request-id develop-123-first
.\ariadflow.exe run -config poller.yaml
```

別の PowerShell から `queue` で履歴を表示し、`queue -id <ID>` で1件を確認する。`cancel -id <要求ID>` は待機中の要求を取り消す。`stop -id <実行ID>` は実行中のプロセスの停止を要求する。停止や異常終了後に確認待ちになった場合は、子プロセスの停止と GitHub・成果物を照合したうえで `resolve -id <実行ID>` を実行する。`rerun -id <実行ID>` は新しい手動要求を登録する。`enqueue` と `rerun` は同じ `-request-id` で再送できる。

PR の実行では、GitHub のクローズ参照から同じリポジトリ内の Issue を1件だけ確認できれば、その Issue と排他する。対応が不明なときは、リポジトリ設定の `pull_request_issues` に PR 番号と Issue 番号を書いて明示する。単独 PR と確認した場合は値を `0` にする。例として `pull_request_issues: {42: 123, 43: 0}` は、PR 42 を Issue 123 と排他し、PR 43 を単独として扱う。

実行ごとに固定した SHA の worktree、`context.json`、`workflow.log` を `data_dir/runs/<実行ID>/` に置く。同じ対象や対応 Issue は直列化し、全体の並列実行数は `parallel_runs`、制限時間は `run_timeout`（既定60分）で設定する。ログは10 MiBまで保存し、終了済みの古いログを30日で削除する。作業用 worktree は成果物を確認できるよう残す。

結果を組み立てるスクリプトの出力は UTF-8 にする。PowerShell のスクリプトでは `[Console]::OutputEncoding = [System.Text.UTF8Encoding]::new($false)` を設定する。

## ダッシュボード

`run` が出力する `dashboard` の URL を同じ PC のブラウザーで開く。既定は `http://127.0.0.1:8080`。ポートは `dashboard_addr` にループバック IP とポートを指定し、Poller の再起動時に切り替える。`run -once` は設定とデータベースの確認に使う。

「Issue・PR」では検出済みの対象をリポジトリ・種別・状態・ラベルで絞り込める。対象詳細から設計承認や登録済みワークフローの手動起動を行い、「実行履歴」で結果・ログ・GitHub への反映を確認する。停止・取消・復旧や、未反映のラベル・Status の再試行は該当する詳細画面から行える。「Codex 使用状況」ではプロファイルごとの利用枠と、待機・再投入を確認できる。

「リポジトリ設定」で対象リポジトリの YAML を編集する。プレビューでは最新の取得済みデータから一致する対象、起動先、監視基準の作り直しを表示する。Project Status などが未取得の対象は「不明」に含める。保存前に直接編集や別の画面からの保存を検知した場合は、「ファイルから再読み込み」で最新の内容を取り込み、再度プレビューする。

## 標準ワークフロー

登録対象リポジトリの信頼済みブランチに [標準 Conductor 定義](examples/standard/.conductor) を取り込み、[設定例](examples/standard/poller.yaml) を Poller の YAML に反映する。設計着手判定、設計、開発、PRレビュー、レビュー指摘修正、競合解消が登録される。GitHub Project と Status の値は Poller の YAML と対象リポジトリの `.conductor/standard.json` で揃える。

`.conductor/standard.json` の `base_branch`、`max_attempts`、`verify` は対象リポジトリに合わせて設定する。`verify` は `{"program":"go","args":["test","./..."]}` のような信頼済みコマンドの配列で、空の場合も Git の差分検査と独立レビューを実行する。実行環境には Git、GitHub CLI、PowerShell 7 と Codex CLI が必要。Git と `gh` のワークフロー用アカウントには対象操作の権限を与え、`codex_profile` は既存の Codex プロファイル名を指定するか省略する。

設計は `ariadflow/design-<Issue番号>` に公開し、Issue に設計コミットのリンクを記録する。開発は `ariadflow/issue-<Issue番号>` を使い、同じブランチの PR があれば再利用する。PRレビューは HEAD とベースに対応する記録を再利用し、CI と GitHub のマージ判定を確認する。修正の push は同じリポジトリに属する PR の HEAD ブランチを対象とする。

## リポジトリ初期化

`init` は対象クローンを調べ、ワークフロー、スキル、Poller 設定と運用手順の案を生成する。出力先の `proposal/`、`report.md`、`changes.diff` を確認してから、採用する変更を通常のブランチ・PR で反映する。 [テンプレートのカスタマイズと再生成](docs/init-customization.md)

```powershell
.\ariadflow.exe init -checkout C:\dev\example -repo owner/example
.\ariadflow.exe init -checkout C:\dev\example -offline
```

## Codex の利用枠と再開

ChatGPT ログインを使うワークフローで `codex_profile` と `codex_auto_resume: true` を設定する。Codex の通常の設定を使う場合は `codex_profile: default` を指定する。標準ワークフローは Poller 経由で Codex App Server を使い、リセット可能な利用枠を特定するとチェックポイントを `data_dir/runs/<実行ID>/checkpoints/` に保存する。

Poller はプロファイル単位で利用枠を取得する。通常は5分間隔で、より早いリセット予定があればその時刻にも確認する。照会失敗時は5・10・20・最大30分の間隔で再試行する。待機は再起動後も残り、上限検出より新しい照会で同じ利用枠の回復を確認すると再投入する。自動再投入の上限は `codex_resume_max_attempts`（既定3回）。再開時は保存したワークフローの SHA と作業用 worktree を使い、PR の HEAD・ベースや検証済みの差分を照合する。

```powershell
.\ariadflow.exe codex-usage -config poller.yaml
.\ariadflow.exe resolve-codex -config poller.yaml -id <待機した実行ID>
```

`codex-usage` は利用枠の取得時刻・次回照会予定と、待機・再投入・確認待ちの履歴を表示する。取得エラーがある場合は前回値とその時刻を表示する。`resolve-codex` は、チェックポイントと GitHub 上の成果物を運用者が確認した後に待機を解除する。現在の信頼済みワークフローから実行し直す場合は `rerun` を使う。

## 設計承認と結果反映

設計を確認した Issue の承認を、稼働中の Poller に登録する。結果アクションは `outcome` と `code` の一致で選ばれ、承認と同じ更新処理を使う。Project を更新する認証には書き込み権限が必要。承認で別の認証を使う場合は `design_approval.auth_profile` を指定する。 [GitHub Projects の認証](https://docs.github.com/en/issues/planning-and-tracking-with-projects/automating-your-project/using-the-api-to-manage-projects#authentication)

```powershell
.\ariadflow.exe approve -config poller.yaml -repo example -number 123 -request-id design-123
.\ariadflow.exe effects -config poller.yaml -id approval-design-123
.\ariadflow.exe retry-effects -config poller.yaml -id approval-design-123
```

`effects` はバッチ ID または実行 ID で更新状況を表示する。`retry-effects` は失敗した変更だけを再試行する。外部編集を検知した場合は確認待ちを表示する。GitHub 上の現在値を維持すると運用者が判断したら、`resolve-effects -id <バッチID>` で確認を記録する。設定した更新がすべて確定した時点でポーリングを前倒しし、取得した状態で後続ルールを評価する。

## 設定の再読込と復旧

- `run` は設定ファイルを1秒ごとに確認する。エラーを表示した場合は直前の有効な設定を使用する。設定を修正すると次の確認で反映される。停止は Ctrl+C。
- ローカルの `data_dir` に `poller.sqlite` と `poller.lock` を置く。同一ディレクトリを使う Poller は1プロセスに限る。`data_dir` を切り替える場合は Poller を停止してから対象データを用意し、再起動する。
- 起動時に YAML を読み込めない場合は、既存データの場所を `-recovery-data-dir` で指定すると、同じ設定ファイルの直前の有効版を SQLite から復元できる。

設定版は YAML の内容の SHA-256 で識別する。SQLite は現在の設定版と履歴を保存し、取得が完了したリポジトリのスナップショット、取得カーソル、一致状態、起動要求を同じトランザクションで確定する。

```powershell
go test ./...
```

Windows 実機での受入手順と、非公開の2リポジトリ・Project での試運転結果を記録している。 [Windows 試運転記録](docs/windows-trial.md)
