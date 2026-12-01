# ariadflow

Windows 上で GitHub の Issue・PR を監視し、Conductor を起動する Poller。現在の CLI は、GitHub から読み取った状態をルールに照らし、該当する起動要求を SQLite に保存する。起動要求から Conductor を実行する処理は工程4で追加する。 [実装計画](docs/design/conductor-poller-implementation-plan.md)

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

## 設定の再読込と復旧

- `run` は設定ファイルを1秒ごとに確認する。エラーを表示した場合は直前の有効な設定を使用する。設定を修正すると次の確認で反映される。停止は Ctrl+C。
- ローカルの `data_dir` に `poller.sqlite` と `poller.lock` を置く。同一ディレクトリを使う Poller は1プロセスに限る。`data_dir` を切り替える場合は Poller を停止してから対象データを用意し、再起動する。
- 起動時に YAML を読み込めない場合は、既存データの場所を `-recovery-data-dir` で指定すると、同じ設定ファイルの直前の有効版を SQLite から復元できる。

設定版は YAML の内容の SHA-256 で識別する。SQLite は現在の設定版と履歴を保存し、取得が完了したリポジトリのスナップショット、取得カーソル、一致状態、起動要求を同じトランザクションで確定する。

```powershell
go test ./...
```
