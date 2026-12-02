# Windows での複数リポジトリ試運転

試運転は書き込み検証用の非公開リポジトリ2件と非公開 Project で行う。試験用ブランチと Issue・PR は実行ごとに識別子を付ける。

## 構成

| 項目 | 使用した版または対象 |
| --- | --- |
| Go | 1.27.3、`CGO_ENABLED=0` |
| Conductor | v0.1.47 |
| Codex CLI | 0.171.0 |
| Git | 2.46.1.windows.1 |
| GitHub CLI | 2.83.2 |
| PowerShell | 7.6.10 |
| Node.js | v20.19.6 |
| アプリをビルドしたコミット | `d178969` |
| 試験用リポジトリ | A は `ariadflow-trial-a`、B は `ariadflow-trial-b` |
| 試験用 Project | `Ariadflow Windows trial`。Status は `Todo`、`In Progress`、`Done` |
| 認証 | 両リポジトリと Project に書き込み権限を持つ `gh` の既定アカウント |

## 再現手順

Windows で対象アカウントを `gh auth login` で登録し、認証が Project の読み書きに対応していることを確認する。試運転スクリプトは、現在のアカウントが指定された所有者と一致し、リポジトリ2件と Project が非公開で試験専用であることを確認してから進める。GitHub の試験資産は後から参照できるよう保持する。

別の所有者で初めて試験する場合は、同じ名称と説明で環境を用意し、作成時に返る Project 番号を指定する。

```powershell
$owner = gh api user --jq .login
gh repo create "$owner/ariadflow-trial-a" --private --description 'Isolated Ariadflow Windows acceptance test fixtures'
gh repo create "$owner/ariadflow-trial-b" --private --description 'Isolated Ariadflow Windows acceptance test fixtures'
gh project create --owner $owner --title 'Ariadflow Windows trial' --format json
```

```powershell
$env:CGO_ENABLED = '0'
$owner = gh api user --jq .login
$projectNumber = 1 # 試験用 Project の番号に置き換える
go build -o ariadflow.exe ./cmd/ariadflow
pwsh -NoProfile -File tests/windows-smoke/acceptance.ps1 -AriadflowExe ./ariadflow.exe -Owner $owner -Project $projectNumber
```

スクリプトが表示する一時フォルダーに、チェックアウト、`poller.yaml`、SQLite、Poller の出力、実行別ログと `checks.txt` が残る。完走すると `evidence.json` に Issue・PR の URL、起動要求 ID、実行の結果を保存する。自動起動を無効にした状態で手動実行を先に検証し、その後で監視を有効にする。開発・レビューの起動確認には決まった結果を返す試験用 Conductor ワークフローを使い、依存 Issue の確認には標準ワークフローを使う。各実行後に Poller は停止する。

### ローカル再現

```powershell
$env:ARIADFLOW_CONDUCTOR_SMOKE = '1'
$env:ARIADFLOW_CODEX_SMOKE = '1'
go test -count=1 ./...
go vet ./...
node tests/windows-smoke/codex_smoke.mjs --live --mock-failure
```

GitHub フィクスチャはページング、部分失敗、重複取得、再有効化後の基準、Project Status のみの変更、PR コンフリクトの再発、反映エラーからの復旧を再現する。Codex の上限エラーはローカル HTTP 応答で発生させ、実アカウントでは利用枠を読み取る。

依存 Issue の試験は、専用リポジトリの Issue に先行関係を登録して、実際の GraphQL 取得と Project の反映を確認する。 [GitHub の Issue 依存関係 API](https://docs.github.com/en/rest/issues/issue-dependencies)

### 追加の実機確認

- 競合のない試験用 PR をマージし、設定に標準の `.conductor/workflows/pr-review.yaml` を登録する。`pull_request_issues` に単独 PR として登録して手動起動し、実行結果 `completed / merged` を確認する。
- `hold` の起動要求を登録し、Poller を起動する前に `cancel -id <要求ID>` を実行する。キューが取消済みで、実行 ID が作られないことを確認する。実行開始後に `stop -id <実行ID>` を実行した場合は、停止後の確認待ちを表示する。
- 検証用設定の `run_timeout` を待機スクリプトの180秒より短い36秒に設定する。実行開始後に中断となり、タイムアウトと確認待ちが記録されることを確認する。

## 2026-12-02 の試験結果

### 実 GitHub と実機の結果

| 確認項目 | 結果と記録 |
| --- | --- |
| 手動起動、要求の再送、ラベル反映 | A #11 と B #7 で同じ要求 ID を再送し、1件ずつ実行した。要求は `110650cc-manual-a`、`110650cc-manual-b`。 |
| 設計承認 | A #12 ではダッシュボードからラベルのみを承認し、B #8 では CLI から Status のみを承認した。それぞれ `develop` が1件実行された。 |
| 両方の承認と再試行 | A #13 はラベルの反映まで進み、Project に未登録だったため Status ステップが失敗して後続起動を保留した。Project に追加し、Poller が `Todo` を観測した後の再試行で `In Progress` に進み、`develop` が1件実行された。バッチは `approval-110650cc-combined`。 |
| 障害分離 | A の認証エラーをダッシュボードで確認した。その間に B #7 のラベルを変更し、B のルールから実行が1件起動した。 |
| 新規 PR とベース更新 | A #14 のレビュー要求は1件。タイトル編集・クローズ・再オープンで重複せず、ベースブランチの更新で競合を検知し、競合処理も1件起動した。 |
| マージ済み判定 | マージされた A #10 で標準 PR レビューを手動実行し、`completed / merged` を記録した。要求は `3e4d5d27-merged`。 |
| 依存 Issue | A #17 は A #15 がクローズ済みでも、A #16 の完了までは `prerequisites_pending` で待機した。A #16 を `Done` にしたとき `dependent_prerequisites_satisfied` が記録され、A #17 は `In Progress` に進んだ。待機の確認要求は `110650cc-prerequisite-wait`。 |
| 取消、停止、時間切れ | 取消済み要求に実行 ID が付かず、停止とタイムアウトがそれぞれ確認待ちになった。要求は `3e4d5d27-cancelled`、`3e4d5d27-stop`、`3e4d5d27-timeout`。 |
| 強制終了からの復旧 | B #7 の待機用ワークフローが起動してから Poller を強制終了した。再起動時に `interrupted` と確認待ちを記録し、照合後に解除した。要求は `110650cc-hold`。 |

初回の Project 項目追加には GitHub 側の一時競合があり、試験スクリプトで対象を絞って再試行した。部分反映の試験では、Project の更新が Poller の取得結果に現れてから再試行し、保存済みデータで残りを継続した。主試験の7項目と11実行は `%TEMP%\ariadflow-acceptance-110650cc\evidence.json`、補足の4要求は `%TEMP%\ariadflow-acceptance-3e4d5d27\supplement-evidence.json` に保存した。

### ローカルで再現した障害と残る確認

- `go test` と `go vet` が通過した。ローカルでは、ページング途中のレート制限、再有効化時の基準、競合の再発、同じ Issue に属する PR の排他、反映前の外部編集、再取得要求の集約を固定応答で確認した。
- 実 Conductor と模擬応答を使って、標準ワークフローの結果、前提の対象範囲、自己レビュー工程からの再開、PR HEAD 変更時の停止を確認した。初期化は標準値・明示値、テンプレートの優先、既存ファイルとの衝突、結果コード不一致の拒否を確認した。
- 実 ChatGPT アカウントで利用枠を読み取った。上限エラーからの再投入は、実 App Server にローカルの模擬 HTTP 429 を与える試験と、SQLite を再起動する試験で確認した。実アカウントでの上限到達から回復までの経過は未観測。

## 運用時の照合

1. 設定は初回監視を無効にして登録し、信頼済みブランチ、GitHub 認証、ローカルクローンを確認する。2リポジトリで読み取りと手動起動が確認できたら、対象と起動条件を見直して監視を有効にする。
2. 監視エラーはダッシュボードの最終取得時刻とバックオフで確認する。認証を直したあと、次回の照会結果と新規要求を確認する。
3. ラベル・Status の部分失敗は反映バッチとステップを確認し、未反映分を再試行する。外部編集により確認待ちになった場合は GitHub の現状を照合する。
4. 強制終了後は同じ `data_dir` で起動し、実行が `interrupted` で確認待ちになることを確認する。子プロセス、成果物と GitHub 上の書き込み状況を確認してから解除する。
5. Codex 再開待ちは同じプロファイルと利用枠の新しい取得値を確認する。PR の HEAD や保存した成果物が変わっている場合は、対象を照合してから待機の解除や手動実行を判断する。
