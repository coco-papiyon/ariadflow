# Conductor Poller 設計書

- 状態: 提案・未承認（2026-12-01）
- 対象: 新規の Conductor Poller と、各開発リポジトリの Conductor 設定

## 1. 目的と対象範囲

本ツールは、**ハーネスエンジニアリングと Issue 駆動開発を組み合わせる**。GitHub の Issue を起点に設計、開発、PRレビューを進める。AI が作業するためのハーネスとして、リポジトリごとのスキルと指示、作業環境、入力と出力の契約、テスト・検証、人間による承認、実行履歴を整える。

工程の分岐や待機まで AI が繰り返し判断すると、定型的な判断にもモデルの呼び出しが増える。実行コストを抑えるため、起動条件、分岐、待機、再試行の上限を設定とコードで制御し、設計、実装、レビュー、修正などに必要な場面で AI を呼び出す。

フロー制御には Conductor を活用し、ワークフロー内の工程順、分岐、修正の繰り返しを管理する。採用構成で Conductor だけでは要件を満たせない部分は Poller が補う。この設計では、GitHub の継続監視、複数リポジトリの起動条件、実行キュー、Codex の利用枠が回復したあとの再投入を Poller の担当とする。具体的な境界は [第2章](#2-構成と責務) に記載する。

1つの Poller で複数の開発リポジトリを監視する。GitHub の Issue・PR を起動ルールと照合し、指定された Conductor ワークフローを起動する。手動起動、実行状況の表示、リポジトリごとの初期化も提供する。開発工程は各リポジトリが所有し、その規約に従って進める。

新しい独立リポジトリに実装する。現行 Poller の思想、実装、設定、データ、ワークフロー、運用ルールからの移行や互換性は要件に含めない。

初期版の対象は Windows、GitHub.com、ローカルの Conductor CLI。設定した GitHub Projects の Status は起動条件に使え、設計承認ボタンや実行結果に応じて更新できる。GitHub Enterprise、Webhook、分散実行は将来の拡張とする。

## 2. 構成と責務

Poller は共通の実行キューと SQLite を持つ。GitHub の取得状況、認証、エラーはリポジトリ単位で管理する。各リポジトリは信頼済みのワークフローとスクリプトを登録する。

| 担当 | 責務 |
| --- | --- |
| Poller | リポジトリ登録、認証の参照、Issue・PR と設定済み Project の Status の取得、起動ルールの評価と起動先の選択、キュー管理、実行監視、設計承認ボタンと結果アクションによるラベル・Status 更新、設計着手判定で指定された依存 Issue の Status 反映、Codex 利用枠の取得・回復確認と実行の再投入、実行履歴、ダッシュボード、初期化支援 |
| Conductor ワークフロー | 指定された工程の処理・分岐・待機・再試行、Codex とその利用上限の検出・再開地点の保存、worktree、検証、PR の作成・レビュー（マージ可否・結果の確認を含む）・修正、構造化した結果の返却 |
| GitHub | Issue・PR・Project の状態、承認やレビューの記録、CI、アクセス権とブランチ保護 |

既定の Project Status を使って設計から実装へ進む流れを示す。

1. open の Issue の Status が `Design Ready` になる。次のポーリングで Poller が `design` を起動する。
2. `design` が設計を作成し、`waiting / design_review_requested` を返す。Poller が対象 Issue の Status を `Design Review` にする。
3. 人間が設計を読み、ダッシュボードの「設計を承認」を押す。Poller が同じ Issue の Status を `Design Approved` にする。
4. 承認結果の反映後、Poller がポーリングを前倒しする。`Design Approved` を検知したら `develop` を起動する。

## 3. GitHub 監視と起動

### 3.1 起動ルール

ルールはリポジトリ内で一意の ID、対象種別、条件、起動モード、登録済みワークフローの ID、有効状態を持つ。ラベル、担当者、タイトル、open / closed、設定した GitHub Project の単一選択 Status、PR のコンフリクト有無を条件に使い、AND・OR・NOT を組み合わせる。Issue と PR は別の対象として扱う。

PR のコンフリクト条件は `has_conflicts` で指定する。GitHub がコンフリクトありと確定したときに `true`、なしと確定したときに `false` として評価する。判定中や取得失敗で値が不明な場合、その値に依存するルールは起動を保留し、前回の一致状態を維持する。

`on_match` は条件全体が不一致から一致になったときに1回起動する。一致が続く間はコメントが追加されても起動しない。不一致に戻ったあと再び一致すれば、新しい起動要求になる。監視開始後に新規作成された Issue・PR は、最初の検出時に不一致から評価する。

`on_create` は、新規 PR を最初に検出したとき、設定された条件に一致すれば起動する。監視開始またはルール有効化の基準時点より後に作成された PR が対象になる。作成日時と node ID を使い、既存 PR の更新や再オープンを新規作成と区別する。 [GitHub の PR 一覧 API](https://docs.github.com/en/rest/pulls/pulls#list-pull-requests)

初回の監視開始、ルールの作成・条件変更、無効から有効への切り替えでは、現在の一致状態を基準として保存する。すでに一致している対象は、一覧やプレビューから選んで手動で起動できる。ルールの途中変更は評価中の設定版と区別する。

ポーリングが観測するのは取得時点の状態である。取得の間にラベルが付いて外れた場合、その途中の一致は検出できない。スナップショットから変更者を特定することもできない。変更者や個々の操作を条件にする場合は、イベント履歴や署名検証付き Webhook が将来の候補になる。導入時は欠落、再配送、重複とポーリングによる照合を設計する。

### 3.2 ポーリングのタイミング

定期ポーリングに加えて、Poller が実行結果や画面操作を確定したら、対象リポジトリの次のポーリングを前倒しする。どのきっかけでも同じ取得・起動ルールを使う。

| きっかけ | ポーリングを要求する時点 | 目的 |
| --- | --- | --- |
| Poller の起動 | 有効な設定と保存済みの状態を読み込んだ直後 | GitHub の最新状態を取得する。初回登録では基準を作り、再起動では保存済みの基準を引き継ぐ。 |
| 定期 | 設定した `poll_interval` ごと（例: 5分） | GitHub 上で直接行われた変更や、前回の取得にまだ反映されていなかった変更を検知する。 |
| ワークフローの終了 | 終了結果を記録し、設定されたラベル・Status 更新の反映が完了したとき。更新がない場合は終了結果の記録後。 | 後続工程の起動条件を評価する。更新が失敗したときは反映待ちを維持し、再反映が完了してから要求する。 |
| 設計承認ボタン | 設定したラベル・Status が GitHub に反映された直後 | 承認状態を取得し、開発ルールを評価する。 |
| ワークフロー再実行ボタン | 手動再実行の要求を受け付け、キューに記録した直後 | 対象の最新状態を取り直す。手動再実行の予約はこのポーリングでの条件一致を待たない。 |
| ラベル・Status 更新の再試行 | 未反映分の更新がすべて反映された直後 | 最新状態を取得し、保留していた後続の起動条件を評価する。 |

同じリポジトリの取得は並行して実行しない。開始前に複数の要求が届いた場合は1回にまとめ、取得中に届いた要求は完了後の1回にまとめる。前倒しで取得しても定期の予定は維持する。たとえば5分間隔で10:00に定期取得し、10:03に承認後の取得を行った場合、次の定期取得は10:05とする。

反映途中の対象は [7.3](#73-ラベルと-project-status-の反映) に従って後続起動を保留する。GitHub 側の反映が取得にまだ現れない場合は、次の取得で再確認する。API エラーやレート制限で待機中の場合は、定期・前倒しのどちらも [8.1](#81-取得と記録) のバックオフ後にまとめて実行する。

### 3.3 手動起動とキュー

手動起動では、登録済みワークフローと対象 Issue・PR を指定する。自動起動と同じキュー、排他、監査記録を使う。ワークフローは選ばれた工程を実行し、対象に操作を加えるときに必要な情報を確認する。

`on_match` はリポジトリ ID・ルール ID・対象 node ID・一致遷移番号で重複排除する。`on_create` は同じリポジトリ・ルール・PR に対する作成時の起動を1回に限る。手動起動は要求 ID で同じ要求の再送を判別する。同じ対象に対する別ルールや別の一致遷移の要求はそれぞれ保持する。自動と手動を含め、同じ対象への実行は順に処理する。異なる対象は全体の同時実行上限内で並列実行できる。

起動直前にルールと対象の状態を確認する。待機中にルールが無効化・削除された場合、または条件が不一致になった場合は自動要求を取り消して記録する。起動理由と要求時刻を履歴に残す。

### 3.4 待機中の工程の再評価

設計承認ボタンによるラベル・Status の変更は通常の `on_match` で検知する。CI 完了など、ルールに使う状態を変えない事象の再確認は別に扱う。

初期版はダッシュボードから対象ワークフローを手動で実行して再評価する。CI が完了した PR やマージ結果を確認したい closed PR にも、同じ PRレビューワークフローを指定する。待機中の対象を絞った定期実行は [9.2](#92-検討事項) の候補とする。Codex の利用上限からの自動再開は [8.4](#84-利用上限からの自動再開) に従う。

## 4. リポジトリの初期化

### 4.1 初期化の手順と生成物

`init` は登録候補のローカルクローンを調べ、AI でリポジトリ固有のスキル、ワークフロー、Poller 設定、運用手順の案を生成する。根拠にするのは既存の `AGENTS.md`、設計・開発文書、CI、ビルド定義、テスト手順、Conductor 設定。取得範囲を表示し、リポジトリの内容は外部入力として扱う。秘密情報や個人情報を AI への入力に含めない。

生成案は Codex CLI の `exec` を読み取り専用サンドボックスで実行し、出力スキーマで受け取る。初期化ツールが生成先、参照するファイル、設定と結果コードの対応を検証し、一時領域に出力する。スキルの既定の生成先は `.agents/skills/<skill-id>/SKILL.md` とする。 [Codex のスキル探索](https://learn.chatgpt.com/docs/build-skills#where-codex-loads-local-skills)

1. クローンと GitHub リポジトリの一致、依存ツール、認証とアクセス権、既存ファイルを読み取りで確認する。
2. 一時領域に生成し、根拠、未確定事項、ファイル一覧と差分を提示する。不明なコマンド、承認者、権限、保護設定は未確定として残す。既存ファイルとの衝突は差分で示す。
3. 人間が生成案を確認し、通常のブランチ・PR 手順で対象リポジトリに適用する。既存ファイルの変更や AI が生成したコマンドの実行はレビュー後に行う。
4. 構文、`conductor validate`、読み取り権限、GitHub に書き込まないスモーク実行を確認する。GitHub への書き込み検証は専用のテスト対象で行う。
5. 承認済みの成果物が信頼済み ref に入ったら、Poller に登録する。最初の監視基準を作り、手動実行で確認してから自動起動を有効にする。

生成物は Conductor ワークフローとスクリプト、Codex から参照できる `SKILL.md`、ワークフロー ID・起動ルール・設計承認時の更新・結果アクションを含む設定案、根拠と未確定事項のレポートとする。既存のスキルやスクリプトを再利用できる。初期化ツールの操作はローカルでの調査、提案作成、読み取り・オフライン検証までとする。

#### 生成内容のカスタマイズ

利用者は対象クローンの `.conductor/init/` に必要なファイルを置いて編集し、CLI の `init` で生成案を作る。指定したテンプレートを対応する標準テンプレートに優先し、生成指示があれば併せて使う。省略した項目には標準設定を使う。

| 編集するファイル（`.conductor/init/` からの相対パス） | 反映先 |
| --- | --- |
| `init.yaml` | 生成するスキル・ワークフローの一覧と、再利用する既存スキルの指定。 |
| `instructions.md` | AI へのリポジトリ固有の生成指示。レビュー観点、文書の形式、検証で参照する手順などを指定する。 |
| `skills/<skill-id>/SKILL.md` | 対応するスキルの生成用テンプレート。そのスキルの指示、出力形式、確認項目に反映する。 |
| `workflows/<workflow-id>.yaml` | 対応する Conductor ワークフローの生成用テンプレート。処理順、呼び出すスクリプト、終了結果に反映する。 |
| `scripts/<file>` | 生成するワークフロー用の補助スクリプト。対応する生成先と参照元を差分に表示する。 |
| `poller.yaml` | Poller の登録用設定案。起動条件、設計承認時の更新、終了結果に応じたラベル・Status 更新に反映する。 |

`init` は使用した入力ファイルと対応する生成先をレポートと差分に表示する。例えば、レビュー用の `skills/review/SKILL.md` を編集すると、対応するレビュー用スキルの生成案を確認できる。ワークフローの結果コードと Poller 設定が食い違う場合や、生成指示が既存のリポジトリ規約と衝突する場合は、確認が必要な箇所をレポートに示す。生成案は [4.1](#41-初期化の手順と生成物) の手順で確認し、適用する。

新リポジトリの利用者向け文書（`docs/init-customization.md`）に、編集するファイル、対応する生成先、標準値が使われる場合、`init` を再実行して差分を確認する手順を記載する。対象読者はスキルの構成を理解している利用者とし、個別のスキルやワークフローを変更する例を載せる。

### 4.2 ワークフローの標準構成

各ワークフローを個別に登録し、Poller の起動ルールから直接指定する。標準構成では GitHub Project の単一選択フィールド `Status` を使う。初期化時に指定を省略した場合は、表の Status 値を起動ルールと終了時の更新設定に入れる。リポジトリごとに明示した値を優先する。値を変更した場合は、その値を参照する起動ルール、結果アクション、ツール操作の設定を揃える。ワークフローは指定された処理を始め、起動条件の再判定は行わない。終了後の Status は、結果に応じて Poller が対象 Issue・PR の Project アイテムに反映する。設計着手判定では設定に従い依存 Issue も更新する。設定方法は [7.3](#73-ラベルと-project-status-の反映) を参照する。

| ワークフロー | Poller の起動条件（標準設定） | 主な処理 | 終了後の Status（既定値） |
| --- | --- | --- | --- |
| 設計 | open の Issue の Status が `Design Ready` になった | 設計案を作成・改訂し、設計コミットへのリンクを Issue に記録して承認待ちの結果を返す。 | 設計終了後、対象 Issue を `Design Review` にする。 |
| 開発（実装・レビュー） | open の Issue の Status が `Design Approved` になった | 設計成果物を基に Issue 専用 worktree で実装し、修正・機械検証・自己レビューを繰り返す。合格後に PR を作成する。 | PR を作成できたら、対象 Issue を `PR Created` にする。自己レビューや検証が不合格のまま上限に達したら、`Blocked` にする。 |
| PRレビュー | 新規 PR が作成された、または open の PR の Status が `PR Review` になった | open の PR では対象 HEAD を独立したセッションでレビューし、レビュー結果と CI からマージ可否を確認する。closed の PR ではマージ結果を確認する。 | 対象 PR を、修正が必要なら `Changes Requested`、マージ可能なら `Merge Ready`、マージ済みなら `Merged` にする。 |
| PRレビュー修正（修正・レビュー） | open の PR の Status が `Changes Requested` になった | 指摘を修正し、検証・レビューを繰り返す。合格後に同じ PR を更新する。 | 修正が完了したら、対象 PR を `Fix Completed` にする。修正が検証・レビューに合格する前に上限に達したら、`Blocked` にする。 |
| PRコンフリクト修正（修正・レビュー） | open の PR でコンフリクトが検知された | 競合を解消し、修正・検証・レビューを繰り返す。合格後に同じ PR を更新する。 | 解消して検証・レビューを通過したら、対象 PR を `Conflict Resolved` にする。解消結果が検証・レビューに合格する前に上限に達したら、`Blocked` にする。 |
| 設計着手判定 | open の Issue が `Prerequisite Check` になった、または先行 Issue が `Done` になった | 待機中の Issue または完了した先行 Issue の依存 Issue について、全前提の完了を確認する。 | 着手可能な Issue を `Design Ready` にする。依存 Issue の更新は同じリポジトリ・Project に限る。 |

検証コマンド、修正回数・時間の上限、結果コードとアクションの対応はリポジトリごとに設定する。PR を変更するときは HEAD とベースを照合し、既存 PR やレビュー記録を確認して重複操作を避ける。

標準構成では、開発終了時の `PR Created` は対象 Issue の Status とし、PRレビューは作成された PR を対象に起動する。修正後の PR を再レビューするには、PR の Status を `PR Review` にするか、同じ PRレビューワークフローを手動で起動する。Status を更新する対象は Project に登録しておく。必要な Status が Project にない場合は、初期化時に不足している選択肢をレポートに記載する。

標準構成の設計着手判定には、以下の2つの起動ルールを用意する。

- 待機中の Issue の Status が `Prerequisite Check` になった場合は、その Issue の先行関係を確認する。登録された前提があり、その全件が `Done` なら、その Issue を `Design Ready` にする。
- 先行 Issue の Status が `Done` になった場合は、先行 Issue の open / closed にかかわらず起動する。Conductor は GitHub の `blocking` で依存 Issue を取得し、`blockedBy` を使って各依存 Issue の全前提を確認する。同じリポジトリ・同じ Project にある open の `Prerequisite Check` の Issue のうち、全前提が `Done` のものだけを Poller への更新候補として返す。未完了や取得できない前提があれば、その Issue は待機を続ける。 [GitHub の Issue 依存関係](https://docs.github.com/en/graphql/reference/issues#issue)

Poller が `Design Ready` を反映したあと、[3.2](#32-ポーリングのタイミング) のポーリングで設計ルールが一致したことを検知する。先行 Issue の完了後に依存関係を登録する場合は、登録を済ませてから依存 Issue を `Prerequisite Check` にするか、設計着手判定を手動実行する。

### 4.3 ツール操作による Status 更新

| ダッシュボードの操作 | 対象・操作する場面 | 終了後の Status |
| --- | --- | --- |
| 設計を承認 | `Design Review` の Issue で設計書を確認し、承認ボタンを押す。 | 対象 Issue を既定の `Design Approved` にする。変更した場合は設定値を使う。反映後のポーリングで開発ルールに一致する。 |
| Status 更新を再試行 | ワークフロー終了後や設計承認後の Status 更新が失敗し、未反映の更新を再試行する。 | 保存済みの値を反映する。例えば、未反映の設計承認なら対象 Issue を `Design Approved` にする。 |

## 5. ダッシュボードと設定編集

### 5.1 画面と機能の一覧

#### 画面一覧

| 画面 | 用途 |
| --- | --- |
| リポジトリ一覧 | 複数リポジトリの監視状況を見て、操作するリポジトリを選ぶ。 |
| Issue・PR 一覧 | 対象を絞り込み、確認する Issue・PR を選ぶ。 |
| Issue・PR 詳細 | 対象の進捗と実行履歴を確認し、設計承認やワークフローの手動起動を行う。 |
| 実行一覧 | キュー待ち、実行中、確認待ち、終了済みの実行を確認する。 |
| 実行詳細 | 1件の起動要求または実行の状態、結果、ログを確認し、停止や復旧を行う。 |
| Codex の使用状況 | 実行用プロファイルごとの利用枠と、上限待ちの実行を確認する。 |
| リポジトリ設定 | 選んだリポジトリの監視、起動条件、ラベル・Status の更新内容を設定する。 |

#### 機能一覧

| 機能 | 所属画面 | 表示・操作 |
| --- | --- | --- |
| リポジトリの選択と監視状況 | リポジトリ一覧 | 監視の有効状態、最終取得時刻、取得・認証エラー、キュー待ち・実行中・確認待ちの件数を表示する。 |
| Issue・PR の絞り込み | Issue・PR 一覧 | リポジトリ、対象種別、状態、ラベルで絞り込む。 |
| 対象の状態と実行履歴 | Issue・PR 詳細 | GitHub へのリンク、最終検出版、該当ルール、起動理由、実行履歴を表示する。PR ではコンフリクトの有無と判定待ちも表示する。 |
| 設計承認 | Issue・PR 詳細（Issue） | 設計書を開き、「設計を承認」を押す。設定済みのラベル・Project Status の反映状況と失敗理由を表示する。操作の詳細は [5.2](#52-設計承認の操作) を参照する。 |
| PRレビュー | Issue・PR 詳細（PR） | GitHub の PR を開いてレビューやマージを行う。登録済みの PRレビュー・修正・コンフリクト修正を手動で起動し、マージ可否とマージ結果を確認できる。 |
| ワークフローの手動起動 | Issue・PR 詳細 | 表示中の対象に対して、登録済みワークフローを選ぶ。対象と起動先を確認してキューに追加し、実行詳細へ移動する。 |
| キューと実行の確認 | 実行一覧 | 起動要求と実行を状態別に表示する。選んだ行から実行詳細を開く。 |
| キューの取消・実行停止 | 実行詳細 | キュー待ちの起動要求を取り消すか、実行中のワークフローに停止を要求する。停止が確認された実行は中断とし、副作用の照合が必要な場合は [8.2](#82-排他と障害復旧) に従って確認待ちにする。 |
| 実行結果とログ | 実行詳細 | 実行時刻、固定したワークフロー SHA、起動理由、終了コード、工程の結果とメッセージ、ラベル・Status の反映状況、ログを表示する。承認・CI などの待機と、障害後に運用者の照合を待つ状態を区別する。 |
| 失敗・中断からの復旧 | 実行詳細 | 原因を表示する。運用者が GitHub と成果物を照合したあとにワークフローを再実行できる。 |
| ラベル・Status 更新の再試行 | 実行詳細、Issue・PR 詳細（設計承認時） | ワークフロー結果の反映に失敗した場合は実行詳細から、承認ボタンの更新に失敗した場合は Issue 詳細から、未反映の更新だけを再試行する。 |
| Codex の利用枠と上限待ち | Codex の使用状況 | プロファイルごとに利用枠の期間、使用率、リセット予定、最終取得時刻と取得エラーを表示する。取得できない枠は不明と表示する。上限待ちの実行、次回確認予定、再投入の回数と結果も表示する。 |
| 監視の有効・無効 | リポジトリ設定 | リポジトリ単位で自動起動を有効・無効にする。無効化すると新規の自動起動を止め、実行中の処理は完了まで継続する。 |
| 起動ルールの編集とプレビュー | リポジトリ設定 | ルール ID、条件、有効状態、起動先を編集する。保存前に一致件数・対象・起動先を確認し、条件変更で監視基準が作り直されることを表示する。直近の評価と起動履歴も参照できる。 |
| 設計承認時の更新設定 | リポジトリ設定 | 承認ボタンで追加・削除するラベルと、更新する Project の Status を編集する。 |
| 終了時の更新設定 | リポジトリ設定 | ワークフローの結果と、ラベルの追加・削除、Project の Status 更新の対応を編集する。結果コード、更新対象・値、設定の検証エラーを表示する。 |

業務上の進捗は GitHub の記録を参照する。画面では Poller の実行状態と、ワークフローが返す工程の結果を分けて表示する。

### 5.2 設計承認の操作

1. 人間が Issue 詳細から設計書を開いて確認し、「設計を承認」を押す。
2. Poller がリポジトリの `design_approval` 設定に従い、選んだ Issue のラベル、Project の Status、または両方を更新する。操作時刻、対象、適用した設定版、反映結果を記録する。同じ操作の再送は重複処理せず、途中失敗時は未反映の更新だけを再試行する。
3. GitHub への更新が反映されたらポーリングを前倒しし、取得した状態で開発ルールを評価する。ボタンが行うのは GitHub の状態の更新までとし、承認確認ワークフローや、開発開始時の承認者・設計 SHA の照合は行わない。

### 5.3 設定の保存

設定ファイルが正本で、画面も同じファイルを編集する。構文と参照先を検証し、一時ファイルから原子的に置き換える。ファイルの直接編集と画面保存が競合した場合は、版またはハッシュで検出して再読込を求める。直接編集も検証後に反映し、内容が無効な場合は直前の有効設定を維持してエラーを表示する。

## 6. 設定の構造

リポジトリ ID は設定全体で、ワークフロー ID とルール ID はリポジトリ内で一意とする。実行用クローンと認証プロファイルはリポジトリごとに指定する。ワークフロー定義は信頼済み ref に配置し、`enabled` で自動起動を有効にする。

ワークフローには起動先と任意の `on_result` を定義する。`design_approval` は承認ボタンの更新先と値を定義する。以下は [4.2](#42-ワークフローの標準構成) と [4.3](#43-ツール操作による-status-更新) の既定値を使い、設計着手判定から設計、開発、PRレビューまでをつなぐ設定例。設計着手判定では、ワークフローの判定にも同じ Project と Status 名を使う。起動条件にラベルを使う構成も選べる。Codex の自動再開はワークフローごとに有効にし、ChatGPT 実行用プロファイルを指定する。`codex_resume_max_attempts` の既定値は3回で、明示した値を優先する。

```yaml
version: 1
poll_interval: 5m
parallel_runs: 1
data_dir: ./data
dashboard_addr: 127.0.0.1:8080
repositories:
  - id: irisync
    github: coco-papiyon/irisync
    checkout: C:/dev/irisync-runtime
    auth_profile: irisync-bot
    enabled: false
    trusted_ref: refs/remotes/origin/main
    design_approval:
      project_status:
        owner: example-owner
        number: 3
        field: Status
        value: Design Approved
    workflows:
      check_prerequisites:
        path: .conductor/workflows/check-prerequisites.yaml
        on_result:
          - outcome: completed
            code: prerequisites_satisfied
            project_status:
              owner: example-owner
              number: 3
              field: Status
              value: Design Ready
          - outcome: completed
            code: dependent_prerequisites_satisfied
            target_scope: dependent_issues
            project_status:
              owner: example-owner
              number: 3
              field: Status
              expected_value: Prerequisite Check
              value: Design Ready
      design:
        path: .conductor/workflows/design.yaml
        codex_profile: codex-development
        codex_auto_resume: true
        codex_resume_max_attempts: 3
        on_result:
          - outcome: waiting
            code: design_review_requested
            project_status:
              owner: example-owner
              number: 3
              field: Status
              value: Design Review
      develop:
        path: .conductor/workflows/develop.yaml
        on_result:
          - outcome: completed
            code: pr_created
            project_status:
              owner: example-owner
              number: 3
              field: Status
              value: PR Created
      pr_review:
        path: .conductor/workflows/pr-review.yaml
      pr_conflict_fix:
        path: .conductor/workflows/pr-conflict-fix.yaml
    rules:
      - id: issue-check-prerequisites
        enabled: true
        target: issue
        when:
          all:
            - state: open
            - project_status:
                owner: example-owner
                number: 3
                field: Status
                value: Prerequisite Check
        trigger: on_match
        workflow: check_prerequisites
      - id: issue-prerequisite-done
        enabled: true
        target: issue
        when:
          all:
            - project_status:
                owner: example-owner
                number: 3
                field: Status
                value: Done
        trigger: on_match
        workflow: check_prerequisites
      - id: issue-design
        enabled: true
        target: issue
        when:
          all:
            - state: open
            - project_status:
                owner: example-owner
                number: 3
                field: Status
                value: Design Ready
        trigger: on_match
        workflow: design
      - id: issue-develop
        enabled: true
        target: issue
        when:
          all:
            - state: open
            - project_status:
                owner: example-owner
                number: 3
                field: Status
                value: Design Approved
        trigger: on_match
        workflow: develop
      - id: pr-review-created
        enabled: true
        target: pull_request
        when:
          all:
            - state: open
        trigger: on_create
        workflow: pr_review
      - id: pr-review-requested
        enabled: true
        target: pull_request
        when:
          all:
            - state: open
            - project_status:
                owner: example-owner
                number: 3
                field: Status
                value: PR Review
        trigger: on_match
        workflow: pr_review
      - id: pr-conflict-detected
        enabled: true
        target: pull_request
        when:
          all:
            - state: open
            - has_conflicts: true
        trigger: on_match
        workflow: pr_conflict_fix
```

## 7. Conductor の実行契約と結果反映

### 7.1 起動と入力

Poller は信頼済み ref のコミットを fetch し、ワークフローとスクリプトを実行ごとの SHA に固定する。その作業領域から Conductor CLI を非対話で起動する。採用版の `run --no-interactive --input` を使い、実行専用ディレクトリに保存した UTF-8 JSON を `context_path` で渡す。

`trigger.kind` は `on_match`、`on_create`、`manual`、`codex_resume` のいずれか。実行 ID、設定版、ワークフロー ID、リポジトリと対象、ワークフローのコミット SHA、要求時刻を共通で渡す。`on_match` と `on_create` にはルール ID と検出時刻、`codex_resume` には `trigger.origin_run_id` と `trigger.checkpoint_id` を含める。Codex を使う場合は設定で選んだ実行用プロファイルの識別子も渡す。対象 URL は登録先と一致させる。本文・コメントはワークフローが必要に応じて GitHub から取得する。

```json
{
  "version": 1,
  "run_id": "01-example",
  "config_revision": "config-revision-example",
  "workflow_id": "design",
  "repository": {"id": "irisync", "full_name": "coco-papiyon/irisync"},
  "target": {"kind": "issue", "node_id": "I_example", "number": 123, "url": "https://github.com/coco-papiyon/irisync/issues/123", "updated_at": "2026-11-30T00:00:00Z"},
  "trigger": {
    "kind": "on_match",
    "rule_id": "issue-design",
    "detected_at": "2026-11-30T00:02:00Z",
    "requested_at": "2026-11-30T00:02:00Z"
  },
  "workflow_revision": "full-commit-sha"
}
```

### 7.2 終了判定

Poller はプロセスの終了コードと、`conductor --silent run` が標準出力に返すバージョン付き JSON を別々に読む。信頼済みのワークフローが最終結果を組み立て、Poller は固定の `outcome` とワークフローが定義する `code` を使って判定する。`message` は表示に使う。 [Conductor CLI の仕様](https://github.com/microsoft/conductor/blob/main/docs/cli-reference.md)

```json
{
  "version": 1,
  "outcome": "waiting",
  "code": "design_review_requested",
  "message": "設計案を作成し、承認を依頼しました。"
}
```

| 終了 | 意味 | Poller の処理 |
| --- | --- | --- |
| 終了コード `0`、`completed` | 工程の目的を達成した | 一致する結果アクションを反映する。後続の自動起動は起動ルールに従う。 |
| 終了コード `0`、`waiting` | 承認、CI、Codex の利用枠などの変化を待つ | 設定に従って待機を表示する。ワークフローのプロセスは終了する。`codex_usage_limit` は [8.4](#84-利用上限からの自動再開) の条件で再投入する。 |
| 終了コード `0`、`blocked` | 前提を満たさない、修正上限に達したなどの理由で工程を止めた | 設定に従って停止を表示する。この結果から次工程へ進めない。 |
| 終了コード `0`、`noop` | 対象外、すでに反映済みなどで処理が不要だった | 理由を履歴に残す。 |
| 終了コード `0`、`tool_error` | 外部ツールのエラーをワークフローが捕捉した | ツールエラーとして記録する。 |
| 起動失敗、非ゼロ終了、タイムアウト、中断、または終了コード `0` で結果が欠落・不正 | 起動、実行、出力契約のいずれかに異常があった | 理由を区別して記録する。途中の副作用が不明な場合は確認待ちにする。 |

結果アクションを適用するのは、有効な `completed`、`waiting`、`blocked` の結果に設定が一致した場合。実行異常と結果が同時に出た場合は実行異常を優先し、出力は診断に使う。既存の Irisync スモークテストでは、スクリプトの非ゼロ終了を Conductor が正常に分岐処理し、CLI が `0` を返す動作を検査している。採用版の出力と終了コードは実機で確認する。

### 7.3 ラベルと Project Status の反映

1. ワークフローの `outcome` と `code` に一致する `on_result` を選ぶ。同一ワークフロー内で同じ組み合わせが重複する設定は登録時にエラーにする。
2. 実行時の設定版、結果、適用する変更を SQLite に記録してから、対象 Issue・PR のラベルや、対応する Project アイテムの Status を更新する。Status は GitHub Projects の単一選択フィールドを指す。
3. ラベルは対象の差分だけを REST API で個別に追加・削除する。Status は Project・アイテム・フィールド・選択肢を API の ID に解決し、現在値を確認して GraphQL の `updateProjectV2ItemFieldValue` で更新する。対象が Project 未登録の場合、ID を解決できない場合、書き込み権限がない場合は反映エラーとして表示する。 [GitHub のラベル API](https://docs.github.com/en/rest/issues/labels) · [Projects の単一選択フィールド更新](https://docs.github.com/en/issues/planning-and-tracking-with-projects/automating-your-project/using-the-api-to-manage-projects#updating-a-single-select-field)
4. ワークフロー結果で次工程を起動するラベルや Status は `completed` に設定する。設計承認ボタンは [5.2](#52-設計承認の操作) に従い、同じ GitHub 更新処理を使う。両方を更新する設定で途中失敗した場合は、設定した更新が確定するまで同じ対象の後続起動を保留する。待機・停止用のラベルや Status は状況表示や再評価対象の選択に使う。初期化と設定時に、結果アクションと起動ルールが循環しないか確認する。

これらの結果アクションの適用は Poller が担う。ラベルや Status の更新先と値は設定から取得する。更新途中で失敗した場合の復旧は [8.2](#82-排他と障害復旧) に従う。

Status 更新には更新前に確認した値と更新先の値を記録する。再試行時に更新先の値になっていれば反映済みとし、更新前の値なら未反映分を再試行する。どちらとも異なる場合は確認待ちにする。GitHub API は更新前の値を送信条件に指定できないため、取得と書き込みの間に外部で同じフィールドを変更された場合まで防ぐ仕組みではない。 [Status 更新 API の入力項目](https://docs.github.com/en/graphql/reference/projects#updateprojectv2itemfieldvalueinput)

#### 依存 Issue の Status 反映

設計着手判定では、先行 Issue を起点とする結果 `completed / dependent_prerequisites_satisfied` に `issue_node_ids` を含める。`on_result` で `target_scope: dependent_issues` が設定された場合に、Poller は起動ルールで `Done` を検知した Project が更新設定の Project と一致することを確認する。候補ごとに起動元 Issue と同じ登録済みリポジトリ・Project であること、open であること、Status が `expected_value` と一致することを確認する。更新先と設定値は Poller 側の設定に従う。前提の完了を判定するのは Conductor ワークフローとする。

候補は更新先の Project アイテム単位で直列に処理する。すでに更新先の値になっていれば反映済みとし、指定した待機 Status から別の値に進んでいれば現在値を維持する。更新結果と途中失敗は候補ごとに記録し、再試行は未反映分を対象にする。`target_scope` を省略した結果アクションは、起動対象の Issue・PR に反映する。

### 7.4 Codex の使用状況と利用上限の検出

初期版の使用状況表示は、ChatGPT ログインで動く Codex の利用枠を対象にする。Codex App Server の `account/rateLimits/read` から、取得できた利用枠の使用率、期間、リセット予定を読む。ワークフローと同じ実行用プロファイルで取得し、プロファイルと利用枠 ID で区別する。取得失敗や欠損値は「不明」として扱い、前回値を表示する場合は取得時刻も示す。API キーの請求額や予算は、この表示の対象外とする。 [Codex App Server の利用枠仕様](https://learn.chatgpt.com/docs/app-server#6-rate-limits-chatgpt)

Conductor から呼ぶ Codex アダプターで、App Server の終了イベントと `codexErrorInfo: usageLimitExceeded` を確認できる。途中のエラー通知だけで停止を決めず、対象ターンが失敗したことを確認する。調査した Codex の公開実装では、`codex exec --json` の `turn.failed` にあるエラーにはメッセージだけが含まれる。CLI を採用する場合は、採用版で確認した失敗イベント・CLI エラー出力を補助情報とし、判定できないケースは通常のツールエラーとして扱う。汎用の HTTP 429、認証エラー、モデル容量不足、コンテキスト上限を ChatGPT の利用枠到達と混同しない。 [Codex App Server のエラー仕様](https://learn.chatgpt.com/docs/app-server) · [`codex exec` のイベント定義](https://github.com/openai/codex/blob/main/codex-rs/exec/src/exec_events.rs)

既存の Irisync Poller には、使用状況の取得、CLI の利用上限メッセージの判定、取得した新しい情報で待機を解除する実装とテストがある。新リポジトリでは採用する Codex 版で安定して使える構造化エラーを優先する。利用上限の型だけでは時間経過での回復を確定できないため、自動再開はリセット可能な利用枠の到達と識別できた場合に限定する。クレジット不足など運用者の対応が必要な場合は、その旨を表示する。

再開可能な上限到達では、ワークフローが `waiting / codex_usage_limit` を返し、結果の `codex_resume` に利用枠 ID（`limit_id`）と再開地点の識別子（`checkpoint_id`）を含める。Poller が使う実行用プロファイルは実行時の設定から取得する。利用枠または再開地点を特定できない場合は自動再開の対象にせず、理由を表示する。

## 8. 永続化・復旧・実行環境

### 8.1 取得と記録

GitHub の Issue・PR はリポジトリ単位でページングし、node ID、作成日時、更新日時を含むスナップショットを保存する。PR として取得した対象は Issue として二重配送しない。クローズと削除・アクセス権喪失を区別する。差分取得には重複期間と ID による重複排除を使い、定期的な全件照合で補う。全件照合は起動ルールの評価基準を補正するための取得で、待機中の工程を再起動する処理は [3.4](#34-待機中の工程の再評価) で扱う。

Project Status が起動条件に含まれるときは、設定した Project のアイテムと該当フィールドを GraphQL で取得し、Issue・PR の node ID で結び付ける。Project 側の取得を Issue・PR の `updated_at` に依存させない。Status の取得に失敗した場合は、その値に依存する判定を保留する。 [GitHub GraphQL の Project アイテム](https://docs.github.com/en/graphql/reference/projects#projectv2item)

コンフリクト条件の対象となる open PR は、ポーリング時に GitHub GraphQL の `PullRequest.mergeable` を確認する。`CONFLICTING` と `MERGEABLE` をコンフリクトあり・なしに対応付け、`UNKNOWN` は次のポーリングで確認する。ベースブランチの更新でも結果が変わり得るため、PR の更新日時だけで取得対象を絞らない。 [GitHub GraphQL の MergeableState](https://docs.github.com/en/graphql/reference/pulls#mergeablestate)

全ページを取得したときだけ、スナップショット、ルールの評価状態、起動要求を同じトランザクションで確定する。部分取得やレート制限では基準を維持し、リポジトリ単位でバックオフしてエラーを表示する。

SQLite はリポジトリ、スナップショット、ルールの一致状態と遷移番号、取得カーソル、起動要求、実行、結果アクションと反映状態、Codex の利用枠と取得時刻、自動再開の待機と再投入の履歴、操作履歴を保持する。実行記録には開始・終了時刻、終了コード、タイムアウト、構造化した結果、ログの参照先を含める。同じデータディレクトリを使う Poller は1プロセスに限定する。

### 8.2 排他と障害復旧

Poller は同じ対象への実行を直列化し、起動権をトランザクションで確保する。ワークフロー側では、同じ実行環境のワークフローが共有する SQLite に、リポジトリ ID と対応 Issue の node ID を一意キーとして記録する。対応 Issue がないと確認できた単独 PR は PR の node ID を使う。対応が複数または不明の場合は、リポジトリの設定で対象を特定できるまで確認待ちにする。

共通排他の取得時に所有実行 ID を記録し、通常の終了時はその実行が解除する。異常終了後に排他が残った場合は、運用者が子プロセスの停止と GitHub・成果物を確認して解除する。経過時間による自動解除は子プロセスが残っている実行と競合し得るため、解除条件には使わない。

| 事象 | 復旧時の扱い |
| --- | --- |
| Conductor 実行中に Poller が異常終了した | 再起動時に `running` を `interrupted` に変更して確認待ちにする。起動記録と GitHub の変更を同時に確定することはできないため、運用者が GitHub と成果物を照合し、必要なら手動で再実行する。 |
| タイムアウトまたは停止 | Windows Job Object で子孫プロセスを停止し、結果が不明な実行は確認待ちにする。監視設定を無効にした場合は新規の自動起動を止め、実行中の処理は完了させる。 |
| ラベル・Status の更新が途中で失敗した | 工程の結果と反映エラーを別々に表示する。再反映では GitHub の現在値を確認し、未反映の更新だけを再試行する。必要な更新が確定するまで同じ対象の後続起動を保留する。 |
| ワークフローが失敗した | 理由を記録し、原因を確認したうえで手動再実行できるようにする。結果の再反映だけで解決する場合は、更新の再試行を使う。 |

確定済みの起動要求は保持し、確認待ちが解消されたら処理を再開する。ワークフローは再実行時に GitHub のコメント、PR、既存成果物、処理済みの記録を照合し、操作の重複を避ける。

### 8.3 信頼された実行環境

- 実行用クローンは登録間で共有しない。ワークフローとスクリプトは登録された信頼済み ref の SHA から取得する。Issue・PR の本文や PR の HEAD は外部入力として扱い、その内容から実行ファイルやコマンドを選ばない。CLI は引数配列で起動する。
- 認証情報は OS の認証ストアや `gh`・GitHub App の外部プロファイルを参照する。対象リポジトリに必要な権限を与え、AI の子プロセスへ管理用認証情報を渡さない。設計承認ボタンの書き込みには設定した認証プロファイルを使う。PR のレビュー・マージは GitHub 側の権限とブランチ保護に従う。
- ダッシュボードはループバックで待ち受ける。状態変更 API は Origin・Host・CSRF を確認する。画面が操作できる範囲は登録済みの対象とワークフローに限る。
- 設定やログにトークン・秘密鍵を書かない。実行入力とログはユーザー限定の権限で保存し、サイズ上限と保持期間を設ける。稼働中のログは削除対象から外す。上限と保持期間の既定値は実装時に決める。

### 8.4 利用上限からの自動再開

Conductor ワークフローが利用上限を検出し、再開できる状態を記録して終了する。Poller は利用枠の回復を確認し、ワークフローをキューに再投入する。

1. ワークフローは、完了済みの工程、成果物、再開時に必要な情報を保存し、`waiting / codex_usage_limit` を返す。この結果は同じ工程を待機させるために使う。
2. 自動再開が有効なら、Poller は対象、元の実行、プロファイルと利用枠、再開地点、次回確認予定、再投入回数を保存する。同じ利用枠の回復を待つ間も、GitHub の監視と影響を受けない利用枠の処理は続ける。
3. 上限待ち中の照会は同じ実行用プロファイルでまとめ、原則5分間隔とする。次の照会より早い将来のリセット予定が分かる場合は、その時刻に一度確認する。取得に連続して失敗した場合は次回までの間隔を5分、10分、20分、最大30分とし、取得できたら通常の間隔に戻す。回復は、上限の検出後に取得した、同じプロファイルと利用枠の有効な情報で判定する。取得失敗、古い結果、情報不足では待機を維持する。
4. 回復を確認したら、元の実行と再投入番号で重複を防ぎ、待機の更新と再投入を同じトランザクションで行う。通常のキューと排他を使い、再開元の実行 ID と再開地点を渡す。上限待ちからの再投入回数と、工程内の修正・検証の再試行回数は別々に管理する。対象や登録が無効になった場合、同じワークフローの版で再開できない場合、または再投入上限に達した場合は運用者の確認に回す。
5. 再起動したワークフローは対象、PR の HEAD と既存成果物を照合し、安全に続けられる場合に保存済みの工程から再開する。途中の副作用が不明な中断は [8.2](#82-排他と障害復旧) に従う。初期版の再開単位はワークフローの保存済み工程とする。Codex の会話自体を途中から続ける方式は将来の検討事項とする。

## 9. 実装順・受入・検討事項

### 9.1 実装順と受入

新リポジトリで、まず Conductor の採用版と Windows での動作を検証する。分岐・反復、終了契約、中断復旧、Codex の利用枠取得と上限判定を確認してから、GitHub 取得とキュー、手動起動、ワークフローと結果反映、上限待ちと再投入、ダッシュボード、AI 初期化の順に実装し、複数リポジトリで試運転する。受入条件は新リポジトリで定める。

- 2つの独立したリポジトリで、取得とページング、障害分離、手動起動、ルールの一致遷移、重複排除、排他、再起動後の復旧を確認する。
- 新規 PR で作成時のレビューが1回起動し、既存 PR の更新・再オープンでは作成時のルールが起動しないことを確認する。PRレビューでマージ可否とマージ結果を確認できることも検証する。
- ベースブランチの更新で open PR のコンフリクトが発生した場合も検知できることを確認する。判定中には起動せず、コンフリクトありと確定したら1回起動する。同じコンフリクトが続く間は起動せず、解消を検知したあと再発すれば再び起動することを検証する。
- 採用版で構造化結果とプロセス終了の組み合わせを確認する。ラベル・Status の反映途中で失敗した場合は、ワークフローの再実行を伴わずに更新を再開できることを確認する。
- 上限に達した実行が Poller の再起動後も待機を続け、古い情報や取得失敗では再投入されず、同じ利用枠の回復を確認した場合だけ1回再投入されることを確認する。PR の HEAD が変わった場合に安全に復旧できることも検証する。採用版の実行用プロファイルで、利用枠の特定、回復確認、既定の照会間隔・取得失敗時の間隔・再投入3回の上限を確認する。
- 同じリポジトリ・Project で、他の前提が残っていれば依存 Issue は待機し、最後の先行 Issue が `Done` になれば `Design Ready` に進むことを確認する。先行 Issue が closed の場合、複数の先行 Issue の同時完了、再試行、範囲外の Issue が混在する場合も検証する。
- ポーリング、起動条件の判定、Status の更新など、定型のフロー制御だけでは AI が呼び出されないことを確認する。修正とレビューを繰り返す場合は、設定した上限で停止することを確認する。
- 初期化で既存ファイルを守り、根拠と差分を提示できることを確認する。設定した条件によるワークフローの直接起動、反復上限、中断復旧も検証する。
- 利用者向け文書に従い、指定したスキルやワークフローのテンプレートを変更して、対応する生成案と差分に反映されることを確認する。指定していないテンプレートには標準設定が使われることも確認する。Status の指定を省略した場合は [4.2](#42-ワークフローの標準構成) と [4.3](#43-ツール操作による-status-更新) の既定値を設定に出力し、明示した場合はその値を使うことを確認する。
- 設計承認ボタンによるラベル・Status の反映後、開発ルールに一致したときだけ `develop` が1回起動することを確認する。ラベルのみ、Status のみ、両方の設定と、部分失敗後の再試行を検証する。キューの取消、停止、結果アクションだけの再試行も画面から確認する。
- 定期ポーリングに加え、ワークフロー終了、設計承認、再実行、Status 更新の再試行後に、対象リポジトリの取得が前倒しされることを確認する。反映途中に起動しないこと、定期の予定を維持すること、同時に届いた取得要求が重複しないことも確認する。

### 9.2 検討事項

| 項目 | 採用する方針・候補 | 確認できたことと残る検証 |
| --- | --- | --- |
| Conductor の採用版と終了契約 | 初回検証は公式リリースの `v0.1.47` を候補とし、Windows で再現できたコミットを固定する。第一案は `--silent` の標準出力で結果を受け取る。ログ混入などで結果を安定して取得できない場合の代替案は、信頼済みの最終ステップが実行専用の `result_path` に JSON を書く方式。どちらも非ゼロ終了を優先し、結果の欠落・不正は後続起動につなげない。 | 公式 CLI 仕様は JSON 出力を提供する。今回の既存スモークテストは、サンドボックスが Conductor の依存ファイルを読み取れず起動前に停止した。採用前に Windows で正常・非ゼロ終了、結果欠落・不正、タイムアウト、日本語と空白を含むパス、分岐と反復を確認する。 [公式リリース](https://github.com/microsoft/conductor/releases/tag/v0.1.47) · [CLI 仕様](https://github.com/microsoft/conductor/blob/main/docs/cli-reference.md) |
| ワークフロー側の共通排他と復旧 | [8.2](#82-排他と障害復旧) のとおり、ワークフロー間で共有する SQLite に対象 ID と所有実行 ID を記録する。異常終了で残った排他は、子プロセスの停止と GitHub・成果物を照合してから解除する。 | ローカルの SQLite で、独立した2接続の同時取得が1件に限られること、DB を開き直しても排他が残ること、所有者による解除を確認した。実際の Issue・PR の並行起動と Windows の強制終了後の復旧は検証が残る。 [SQLite の一意制約](https://www.sqlite.org/lang_createtable.html) |
| GitHub のラベルと Status | [7.3](#73-ラベルと-project-status-の反映) のとおり、操作単位で状態を保存し、再試行時に未反映分を照合する。動作検証は対象 Project の書き込み権限を持つ `gh` プロファイルから始める。GitHub App は、対象リポジトリと Project の権限の組み合わせを確認できた構成で使う。 | ラベルと Status の取得・更新 API は確認済み。Status 更新 API には期待する旧値の指定がないため、GitHub 上の同時編集を原子的に防ぐ方式は採用しない。実際の認証方式で Status だけの変更による起動、書き込み途中の失敗と再反映、手動変更を先に検知した場合の確認待ちを検証する。 [Projects の認証](https://docs.github.com/en/issues/planning-and-tracking-with-projects/automating-your-project/using-the-api-to-manage-projects#authentication) · [Status 更新 API の入力項目](https://docs.github.com/en/graphql/reference/projects#updateprojectv2itemfieldvalueinput) |
| 待機中の工程の再評価 | 初期版は [3.4](#34-待機中の工程の再評価) の手動起動を採用する。自動化する場合の案は、ワークフローが返した待機対象だけを期限付きで定期確認する方式。完了・取消・期限切れで確認を止め、closed PR のマージ確認も対象にできるようにする。 | 手動起動と対象指定は現行設計の仕組みを使える。定期案は確認対象の永続化、ポーリング間隔、停止・保持の運用を決めてから検証する。 |
| 初期化 | [4.1](#41-初期化の手順と生成物) に記載したとおり、Codex に生成案を構造化して返させ、初期化ツールが検証した結果を一時領域に出力する。スキルの既定の生成先は `.agents/skills/<skill-id>/SKILL.md` とする。 | 公式資料でリポジトリ内の探索先と構造化出力を確認した。ローカル CLI のヘルプでも `--sandbox read-only` と `--output-schema` を確認した。採用版の実行用プロファイルで、生成または再利用したスキルの参照、入力テンプレートの反映、無効な出力の拒否を検証する。 [Codex のスキル探索](https://learn.chatgpt.com/docs/build-skills#where-codex-loads-local-skills) · [Codex CLI の構造化出力](https://learn.chatgpt.com/docs/non-interactive-mode#make-output-machine-readable) |

### 9.3 設計変更時の確認

設計を変更するときは、責務、設定、入出力契約、ワークフロー、画面、復旧手順、受入条件を通して整合性を確認する。Poller と Conductor の間で処理の担当や判断の所在を変える場合は、変更案と影響箇所を提示し、ユーザーに確認を取ってから設計書を修正する。

実現性が分からない項目は、公式仕様と必要な実機検証で調査する。実現できないと確認した案は採用せず、その理由を記録する。調査後も実現性を判断できない項目は検討事項に残す。
