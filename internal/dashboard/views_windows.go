package dashboard

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/coco-papiyon/ariadflow/internal/codex"
	"github.com/coco-papiyon/ariadflow/internal/config"
	"github.com/coco-papiyon/ariadflow/internal/poller"
	"github.com/coco-papiyon/ariadflow/internal/runner"
	"github.com/coco-papiyon/ariadflow/internal/store"
)

var labels = map[string]string{
	"issue": "Issue", "pull_request": "PR", "open": "オープン", "closed": "クローズ",
	"available": "取得済み", "missing": "未検出", "deleted": "削除済み", "inaccessible": "アクセス不可",
	"attention": "確認待ち", "queued": "キュー待ち", "running": "実行中", "finished": "終了", "interrupted": "中断", "cancelled": "取消済み",
	"completed": "完了", "waiting": "待機", "blocked": "停止", "noop": "対応不要", "tool_error": "ツールエラー",
	"pending": "反映待ち", "done": "反映済み", "failed": "反映失敗", "skipped": "確認済み",
	"approval": "設計承認", "result": "工程結果", "dismissed": "解除済み", "resumed": "再投入済み",
	"manual": "手動", "on_match": "条件一致", "on_create": "新規作成", "codex_resume": "Codex 再開",
}

func stateLabel(state string) string {
	if label, ok := labels[state]; ok {
		return label
	}
	if state == "" {
		return "—"
	}
	return state
}

func runState(e store.QueueEntry) string {
	switch {
	case e.NeedsConfirmation || e.CodexState == "attention" || e.EffectsAttention:
		return "attention"
	case e.CodexState == "waiting":
		return "waiting"
	case e.RunState != "":
		return e.RunState
	default:
		return e.RequestState
	}
}

type repoRow struct {
	Config config.Repository
	Status store.RepositoryStatus
}

type homeData struct {
	Rows                                  []repoRow
	Monitored, Running, Queued, Attention int
	Revision                              string
	ConfigError                           string
}

func (d *dashboard) repositories(w http.ResponseWriter, r *http.Request) {
	snapshot := d.session.Current()
	statuses, err := d.db.RepositoryStatuses(r.Context())
	if err != nil {
		d.fail(w, r, 500, err)
		return
	}
	data := homeData{Revision: snapshot.Revision}
	if _, err := config.Load(d.session.ConfigPath()); err != nil {
		data.ConfigError = err.Error()
	}
	for _, repo := range snapshot.Config.Repositories {
		stats := statuses[repo.ID]
		data.Rows = append(data.Rows, repoRow{repo, stats})
		if repo.Enabled {
			data.Monitored++
		}
		data.Running += stats.Running
		data.Queued += stats.Queued
		data.Attention += stats.Attention
	}
	d.render(w, r, 200, page{Section: "home", Title: "リポジトリ", Subtitle: "GitHub の監視状況と、ワークフローの実行状態を確認できます。", Data: data})
}

type pagination struct {
	Previous, Next string
	Number         int
}

func offset(r *http.Request) int {
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	return (max(1, min(page, 10000)) - 1) * 100
}

func paging(r *http.Request, offset, count int) pagination {
	page := offset/100 + 1
	link := func(n int) string {
		query := r.URL.Query()
		query.Set("page", strconv.Itoa(n))
		return r.URL.Path + "?" + query.Encode()
	}
	p := pagination{Number: page}
	if page > 1 {
		p.Previous = link(page - 1)
	}
	if count == 100 && page < 10000 {
		p.Next = link(page + 1)
	}
	return p
}

type targetsData struct {
	List   []store.TargetSnapshot
	Filter store.TargetFilter
	Pages  pagination
}

func (d *dashboard) targets(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	filter := store.TargetFilter{Repository: q.Get("repo"), Kind: q.Get("kind"), State: q.Get("state"), Label: q.Get("label"), Offset: offset(r)}
	list, err := d.db.TargetSnapshots(r.Context(), registered(d.session.Current()), filter)
	if err != nil {
		d.fail(w, r, 500, err)
		return
	}
	d.render(w, r, 200, page{Section: "targets", Title: "Issue・PR", Subtitle: "リポジトリの最新の検出情報を絞り込みます。", Data: targetsData{list, filter, paging(r, filter.Offset, len(list))}})
}

func (d *dashboard) findTarget(r *http.Request, repoID, node string) (config.Repository, store.TargetSnapshot, error) {
	repo, ok := repository(d.session.Current(), repoID)
	if !ok {
		return repo, store.TargetSnapshot{}, errNotFound
	}
	list, err := d.db.TargetSnapshots(r.Context(), []string{repoID}, store.TargetFilter{Repository: repoID, Node: node})
	if err != nil {
		return repo, store.TargetSnapshot{}, err
	}
	if len(list) != 1 {
		return repo, store.TargetSnapshot{}, errNotFound
	}
	return repo, list[0], nil
}

type targetData struct {
	Row            store.TargetSnapshot
	Repo           config.Repository
	GitHub, Design string
	History        []store.QueueEntry
	Approvals      []store.EffectBatch
	Rules          []store.RuleEvaluation
}

func (d *dashboard) target(w http.ResponseWriter, r *http.Request) {
	repo, row, err := d.findTarget(r, r.PathValue("repo"), r.PathValue("node"))
	if err != nil {
		d.lookupError(w, r, err)
		return
	}
	ctx := r.Context()
	data := targetData{Row: row, Repo: repo, GitHub: githubURL(repo.GitHub, row.Kind, row.Number)}
	data.History, err = d.db.QueueHistory(ctx, store.QueueFilter{Repository: repo.ID, Target: row.ID})
	if err != nil {
		d.fail(w, r, 500, err)
		return
	}
	if row.Kind == config.Issue {
		data.Approvals, err = d.db.ApprovalEffects(ctx, repo.ID, row.ID)
		if err != nil {
			d.fail(w, r, 500, err)
			return
		}
		if repo.DesignApproval != nil {
			ref := "ariadflow/design-" + strconv.Itoa(row.Number)
			for _, item := range data.History {
				var result runner.WorkflowResult
				if json.Unmarshal([]byte(item.Result), &result) == nil && result.Code == "design_review_requested" && result.Message != nil {
					if _, tail, found := strings.Cut(*result.Message, "Design commit "); found {
						sha, _, _ := strings.Cut(tail, " ")
						if (len(sha) == 40 || len(sha) == 64) && strings.Trim(sha, "0123456789abcdef") == "" {
							ref = sha
							break
						}
					}
				}
			}
			data.Design = fmt.Sprintf("https://github.com/%s/blob/%s/docs/design/issue-%d.md", repo.GitHub, ref, row.Number)
		}
	}
	data.Rules, err = d.db.RecentRuleEvaluations(ctx, repo.ID, row.ID)
	if err != nil {
		d.fail(w, r, 500, err)
		return
	}
	p := page{Section: "target", Title: row.Title, Subtitle: fmt.Sprintf("%s  /  %s #%d", repo.GitHub, stateLabel(row.Kind), row.Number), Data: data}
	if r.URL.Query().Get("notice") == "approved" {
		p.Message = "設計承認の更新を登録しました。"
	}
	d.render(w, r, 200, p)
}

type runsData struct {
	List   []store.QueueEntry
	Filter store.QueueFilter
	Pages  pagination
}

func (d *dashboard) runs(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	filter := store.QueueFilter{Repository: q.Get("repo"), Target: q.Get("target"), Status: q.Get("state"), Offset: offset(r)}
	list, err := d.db.QueueHistory(r.Context(), filter)
	if err != nil {
		d.fail(w, r, 500, err)
		return
	}
	d.render(w, r, 200, page{Section: "runs", Title: "実行履歴", Subtitle: "起動要求、実行結果、確認待ちを表示します。", Data: runsData{list, filter, paging(r, filter.Offset, len(list))}})
}

var errNotFound = errors.New("対象が見つかりません")

func (d *dashboard) lookupError(w http.ResponseWriter, r *http.Request, err error) {
	status := http.StatusInternalServerError
	if errors.Is(err, errNotFound) {
		status = http.StatusNotFound
	}
	d.fail(w, r, status, err)
}

func (d *dashboard) findRun(r *http.Request, id string) (store.QueueEntry, error) {
	if !poller.ValidRequestID(id) {
		return store.QueueEntry{}, errNotFound
	}
	list, err := d.db.QueueEntries(r.Context(), id)
	if err != nil {
		return store.QueueEntry{}, err
	}
	if len(list) != 1 {
		return store.QueueEntry{}, errNotFound
	}
	return list[0], nil
}

type runData struct {
	Entry      store.QueueEntry
	Result     runner.WorkflowResult
	Effects    []store.EffectBatch
	GitHub     string
	CanOperate bool
}

func (d *dashboard) run(w http.ResponseWriter, r *http.Request) {
	entry, err := d.findRun(r, r.PathValue("id"))
	if err != nil {
		d.lookupError(w, r, err)
		return
	}
	data := runData{Entry: entry}
	if entry.Result != "" {
		if err := json.Unmarshal([]byte(entry.Result), &data.Result); err != nil {
			d.fail(w, r, 500, err)
			return
		}
	}
	if repo, ok := repository(d.session.Current(), entry.Repository); ok {
		data.GitHub = githubURL(repo.GitHub, entry.TargetKind, entry.TargetNumber)
		data.CanOperate = true
	}
	if entry.RunID != "" {
		data.Effects, err = d.db.Effects(r.Context(), entry.RunID)
		if err != nil {
			d.fail(w, r, 500, err)
			return
		}
	}
	p := page{Section: "run", Title: entry.Workflow, Subtitle: fmt.Sprintf("%s  /  %s #%d", entry.Repository, stateLabel(entry.TargetKind), entry.TargetNumber), Data: data}
	switch r.URL.Query().Get("notice") {
	case "enqueued":
		p.Message = "キューに追加しました。"
	case "saved":
		p.Message = "操作を受け付けました。"
	}
	d.render(w, r, 200, p)
}

func (d *dashboard) log(w http.ResponseWriter, r *http.Request) {
	entry, err := d.findRun(r, r.PathValue("id"))
	if err != nil {
		d.lookupError(w, r, err)
		return
	}
	dataDir := d.session.Current().Config.DataDir
	relative := filepath.Join("runs", entry.RunID, "workflow.log")
	if !poller.ValidRequestID(entry.RunID) || !strings.EqualFold(filepath.Join(dataDir, relative), entry.LogPath) {
		d.lookupError(w, r, errNotFound)
		return
	}
	root, err := os.OpenRoot(dataDir)
	if err != nil {
		d.lookupError(w, r, errNotFound)
		return
	}
	defer root.Close()
	file, err := root.Open(relative)
	if err != nil {
		d.lookupError(w, r, errNotFound)
		return
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		d.lookupError(w, r, errNotFound)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = io.Copy(w, io.LimitReader(file, 10<<20))
}

type profileRow struct {
	Name     string
	Schedule store.CodexSchedule
	Usage    []store.CodexUsage
}
type codexData struct {
	Profiles []profileRow
	Waits    []store.CodexWait
}

type effectView struct {
	CSRF    string
	Batches []store.EffectBatch
}

func effectSection(csrf string, batches []store.EffectBatch) effectView {
	return effectView{csrf, batches}
}

func failedSteps(steps []store.EffectStep) bool {
	return slices.ContainsFunc(steps, func(step store.EffectStep) bool { return step.State == "failed" })
}

type usageView struct {
	Item   store.CodexUsage
	Window *codex.Window
	Old    bool
}

func usageInfo(item store.CodexUsage, window *codex.Window, observed, failure string) usageView {
	return usageView{item, window, failure != "" || observed != item.ObservedAt}
}

func (d *dashboard) codex(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	schedules, err := d.db.CodexSchedules(ctx)
	if err != nil {
		d.fail(w, r, 500, err)
		return
	}
	usage, err := d.db.CodexUsage(ctx)
	if err != nil {
		d.fail(w, r, 500, err)
		return
	}
	profiles := make(map[string][]store.CodexUsage)
	for _, repo := range d.session.Current().Config.Repositories {
		for _, workflow := range repo.Workflows {
			if workflow.CodexProfile != "" {
				profiles[workflow.CodexProfile] = nil
			}
		}
	}
	for name := range schedules {
		profiles[name] = nil
	}
	for _, row := range usage {
		profiles[row.Profile] = append(profiles[row.Profile], row)
	}
	var data codexData
	for name, rows := range profiles {
		data.Profiles = append(data.Profiles, profileRow{name, schedules[name], rows})
	}
	slices.SortFunc(data.Profiles, func(a, b profileRow) int { return strings.Compare(a.Name, b.Name) })
	data.Waits, err = d.db.CodexWaits(ctx)
	if err != nil {
		d.fail(w, r, 500, err)
		return
	}
	d.render(w, r, 200, page{Section: "codex", Title: "Codex 使用状況", Subtitle: "プロファイル別の利用枠と自動再開の履歴を確認します。", Data: data})
}

func percent(window *codex.Window) string {
	if window == nil || window.Used == nil {
		return "不明"
	}
	return fmt.Sprintf("%g%%", *window.Used)
}
func resetTime(window *codex.Window) string {
	if window == nil || window.Reset == nil {
		return "不明"
	}
	return timestamp(time.Unix(*window.Reset, 0).Format(time.RFC3339))
}

func withNotice(path, notice string) string {
	return path + "?" + url.Values{"notice": {notice}}.Encode()
}
