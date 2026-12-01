# Conductor Poller Windows 実機検証

検証日 2026-12-01。Windows x64（ビルド 26300）で、Conductor の終了契約、Windows Job Object による停止、SQLite の排他の復旧、Codex App Server の利用枠照会を確認した。 [実装計画](conductor-poller-implementation-plan.md)

## 採用判断

| 項目 | 初期版の方針 |
| --- | --- |
| Conductor | `v0.1.47`、コミット `ac6b1f4abe8023a51045f946f67199b0f9fc47c8` に固定する。導入済みパッケージのインストール元コミットと公式タグが一致した |
| 入力と結果 | `run --no-interactive --input context_path=…` に UTF-8 JSON のパスを渡し、`--silent` の標準出力を結果に使う。プロセスの異常を先に判定し、終了コード `0` のときに結果のスキーマを検証する |
| Codex | App Server の stdio と構造化イベントを使う。`0.171.0-alpha.13.2` を開発・スモーク検証の基準版とし、本番配布に用いる版でも同じ検証を実行する |
| Poller の実装・配布 | Go で実装し、Windows x64 用の実行ファイルとして配布する。SQLite は `database/sql` と `modernc.org/sqlite`、Windows のプロセス制御は `golang.org/x/sys/windows` を使う。Conductor・Codex は外部コマンドとして版を管理する |

下記の既存スモークテストでは、Conductor 側に Python 3.12.13、SQLite 3.50.4、pywin32 312 を、Codex 側に Node.js v20.19.6 を使用した。 [Conductor 公式リリース](https://github.com/microsoft/conductor/releases/tag/v0.1.47) · [CLI 仕様](https://github.com/microsoft/conductor/blob/v0.1.47/docs/cli-reference.md)

## Conductor の入力と終了

| ケース | 結果 |
| --- | --- |
| `conductor validate` | 最小ワークフローの検証に成功 |
| 正常終了 | 空白・日本語を含むワークフローと入力のパスで起動。終了コード `0`、標準出力の JSON から `version: 1`、`completed / ok`、日本語のメッセージを取得 |
| スクリプトの非ゼロ終了を分岐で処理 | スクリプトの終了コード `7` で失敗側へ分岐。CLI は `0`、結果は `tool_error / script_failed` |
| 反復 | 2回失敗して3回目に成功。終了コード `0`、結果は `completed`。反復が続くケースは指定上限の6回で停止し、CLI は `1` |
| ワークフローの出力定義がない | 終了コード `0`、標準出力は `{}`。必須項目欠落として扱う |
| 結果のバージョンが異なる | 終了コード `0`、標準出力は `version: 2` を含む JSON。未対応バージョンとして扱う |
| 生の出力の異常 | 空の出力、ログが混在した JSON、必須項目の欠落、値の型違いを入力として検証。非ゼロ終了と妥当な JSON が同時に渡されたケースは実行異常を優先 |

ワークフローが `output` で明示した JSON をこの版の標準出力から取得できたため、結果ファイル方式は代替案として扱う。

## 停止と SQLite 排他の復旧

Conductor を一時停止状態で生成し、`KILL_ON_JOB_CLOSE` を設定した Job Object に割り当ててから起動する。停止要求とタイムアウトは Job を終了し、強制終了ケースは Job ハンドルを保持する検証プロセスを停止した。3ケースとも Conductor の起動プロセス、ワークフローの子プロセス、その子孫の終了を Windows のプロセスハンドルで確認した。 [Windows Job Objects](https://learn.microsoft.com/en-us/windows/win32/procthread/job-objects)

ワークフローが獲得した `(repository, target)` の排他は別接続から取得できず、別の所有者でも解除できなかった。停止後に SQLite を開き直すと排他は残っていた。プロセス停止とローカルの模擬成果物を照合した後に元の所有実行 ID で解除し、別の実行が取得できた。実際の Issue・PR の副作用との照合は複数リポジトリの試運転で確認する。

### Go での動作確認と実装上の難所

Go 1.27.3、`golang.org/x/sys` v0.36.0、`modernc.org/sqlite` v1.40.1 を使った最小プログラムを `CGO_ENABLED=0` でビルドし、Windows x64 で実行した。起動時に Job Object に割り当てたテスト用の子プロセスとその子が、Job ハンドルを閉じると停止した。日本語と空白を含むファイル名の SQLite DB では、別接続からの重複取得が拒まれ、停止後も排他の所有者を読み取れた。配布用の依存バージョンは工程2で確定する。 [Go 版 SQLite ドライバー](https://pkg.go.dev/modernc.org/sqlite)

工程4では、Windows 固有のランチャーがプロセス生成時の `PROC_THREAD_ATTRIBUTE_JOB_LIST` で Job Object に登録し、標準出力・標準エラーを別々に回収する。子プロセスに継承するハンドルを必要なものに絞り、起動失敗・タイムアウト・Poller の異常終了でもプロセスとハンドルを回収できることを、実際の Conductor で確認する。 [Windows のプロセス生成属性](https://learn.microsoft.com/en-us/windows/win32/api/processthreadsapi/nf-processthreadsapi-updateprocthreadattribute)

## Codex 利用枠と失敗イベント

- 既存の ChatGPT 実行用プロファイルで App Server を起動し、`account/rateLimits/read` から利用枠 ID・使用率・期間・リセット予定を持つ1枠を取得した。検証スクリプトは個別の利用枠情報を出力せず、項目が揃った枠の件数を表示する。 [Codex App Server の利用枠仕様](https://learn.chatgpt.com/docs/app-server#6-rate-limits-chatgpt)
- ループバックの模擬プロバイダーが HTTP 429 と `usage_limit_reached` を返すと、実際の App Server が同じターンの `turn/completed` を `status: failed`、`codexErrorInfo: usageLimitExceeded` で返した。 [Codex App Server のエラー仕様](https://learn.chatgpt.com/docs/app-server) · [Codex の模擬応答を使ったテスト](https://github.com/openai/codex/blob/main/codex-rs/app-server/tests/suite/v2/analytics.rs)
- 保存した模擬応答で、失敗確定後にリセット可能な利用枠を一意に選べるケースと、途中通知、別ターン、複数の候補、期限切れ、クレジット枯渇、汎用 HTTP 429、認証・容量・コンテキストエラーを保留するケースを検証した。実アカウントの上限到達と回復の対応付けは工程6の受入に残す。照会結果だけでは対応する利用枠を一意に特定できない場合は確認待ちにする。 [実装計画](conductor-poller-implementation-plan.md)

## 再現方法

リポジトリルートから実行する。Python 側は `pywin32` を読み込める Windows の Python 3.12 と、PATH にある `conductor.exe` が必要。Codex 側は Node.js と PATH にある `codex.exe` を使う。`--live` は既存の ChatGPT 実行用プロファイルを参照できるセッションで実行する。

```powershell
python -u .\tests\windows-smoke\conductor_smoke.py
node .\tests\windows-smoke\codex_smoke.mjs --mock-failure
node .\tests\windows-smoke\codex_smoke.mjs --live
```

Conductor の検証は既存の uv 環境の Python 実行ファイルでも再現できる。スモークテストは検証ごとの一時領域と模擬データを使う。GitHub への書き込みを伴う工程の確認は試運転で行う。 [最小ワークフロー](../../tests/windows-smoke/conductor.yaml)
