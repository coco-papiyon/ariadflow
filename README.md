# ariadflow

Windows 上で GitHub の Issue・PR を監視し、Conductor を起動する Poller。現在の CLI は設定の検証・再読込と SQLite の初期化を提供する。 [実装計画](docs/design/conductor-poller-implementation-plan.md)

## 設定と起動

Windows x64 と Go 1.27.3 を使用する。SQLite は `modernc.org/sqlite` v1.40.1 を使用し、cgo を無効にした実行ファイルをビルドできる。

```powershell
$env:CGO_ENABLED = '0'
go build -o ariadflow.exe ./cmd/ariadflow
.\ariadflow.exe check-config -config poller.example.yaml
.\ariadflow.exe run -config poller.example.yaml -once
```

運用時は `poller.example.yaml` をコピーし、登録内容を書き換える。認証情報は外部プロファイルで管理し、YAML の `auth_profile` にはプロファイル名を書く。相対パスは YAML のディレクトリを基準にする。ワークフローの `path` は、信頼済み ref 上のリポジトリルートからの相対パスで指定する。

条件は `all`、`any`、`not` で組み合わせる。各条件には `label`、`assignee`、`title`、`state`、`project_status`、`has_conflicts` のいずれかを指定する。ラベルの変更は `add_labels` と `remove_labels` で指定する。設定から起動の循環が起き得る場合は警告を表示する。

## 設定の再読込と復旧

- `run` は設定ファイルを1秒ごとに確認する。エラーを表示した場合は直前の有効な設定を使用する。設定を修正すると次の確認で反映される。停止は Ctrl+C。
- ローカルの `data_dir` に `poller.sqlite` と `poller.lock` を置く。同一ディレクトリを使う Poller は1プロセスに限る。`data_dir` を切り替える場合は Poller を停止してから対象データを用意し、再起動する。
- 起動時に YAML を読み込めない場合は、既存データの場所を `-recovery-data-dir` で指定すると、同じ設定ファイルの直前の有効版を SQLite から復元できる。

設定版は YAML の内容の SHA-256 で識別する。SQLite は現在の設定版と履歴を保存し、監視・キュー工程で使うスナップショット、取得カーソル、ルールの基準、起動要求、実行、操作履歴のテーブルを用意する。

```powershell
go test ./...
```
