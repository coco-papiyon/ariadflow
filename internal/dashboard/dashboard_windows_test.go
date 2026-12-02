package dashboard

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coco-papiyon/ariadflow/internal/codex"
	"github.com/coco-papiyon/ariadflow/internal/config"
	"github.com/coco-papiyon/ariadflow/internal/monitor"
	"github.com/coco-papiyon/ariadflow/internal/poller"
	"github.com/coco-papiyon/ariadflow/internal/store"
)

const host = "127.0.0.1:8919"
const fixture = `version: 1
# Global settings
repositories:
  - id: example
    github: owner/repo
    checkout: checkout
    auth_profile: default
    trusted_ref: refs/heads/main
    enabled: true
    design_approval:
      add_labels: [approved]
    workflows:
      develop:
        path: workflow.yaml
        codex_profile: dev
    rules:
      - id: ready
        enabled: true
        target: issue
        when: {label: ready}
        trigger: on_match
        workflow: develop
  # Keep the neighboring repository.
  - id: other
    github: owner/other
    checkout: other
    auth_profile: default
    trusted_ref: refs/heads/main
    enabled: false
    workflows:
      design: {path: workflow.yaml}
`

type appFixture struct {
	session *poller.Session
	handler http.Handler
}

func newFixture(t *testing.T) appFixture {
	t.Helper()
	file := filepath.Join(t.TempDir(), "poller.yaml")
	check(t, os.WriteFile(file, []byte(fixture), 0o600))
	s, err := poller.Open(t.Context(), file, "")
	check(t, err)
	t.Cleanup(func() { _ = s.Close() })
	return appFixture{s, newHandler(s, host)}
}

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func request(h http.Handler, method, path string, form url.Values, origin, hostHeader string, cookie *http.Cookie) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "http://"+host+path, strings.NewReader(form.Encode()))
	r.Host = hostHeader
	r.RemoteAddr = "127.0.0.1:62000"
	if method == http.MethodPost {
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if origin != "" {
		r.Header.Set("Origin", origin)
	}
	if cookie != nil {
		r.AddCookie(cookie)
	}
	res := httptest.NewRecorder()
	h.ServeHTTP(res, r)
	return res
}

func pageAt(t *testing.T, h http.Handler, path string, desired ...string) *httptest.ResponseRecorder {
	t.Helper()
	r := request(h, http.MethodGet, path, nil, "", host, nil)
	if r.Code != 200 {
		t.Fatalf("%s: %d, %s", path, r.Code, r.Body.String())
	}
	for _, part := range desired {
		if !strings.Contains(r.Body.String(), part) {
			t.Fatalf("%s: missing %q", path, part)
		}
	}
	return r
}

func TestDashboardViewsAndStateChanges(t *testing.T) {
	app := newFixture(t)
	ctx := t.Context()
	s := app.session
	db, current := s.DB(), s.Current()
	var now = time.Now()
	issue := monitor.Target{ID: "I_1", Kind: config.Issue, Number: 1, State: "open", Title: "<script>fixture</script>", Labels: []string{"ready"}, Statuses: map[string]string{"owner/1/Status": "Design Ready"}, CreatedAt: now.Add(-time.Hour), UpdatedAt: now}
	pr := monitor.Target{ID: "PR_2", Kind: config.PullRequest, Number: 2, State: "open", Title: "Test review", HasConflicts: new(false), CreatedAt: now, UpdatedAt: now}
	state, err := db.MonitorState(ctx, "example", current.Revision)
	check(t, err)
	_, err = db.CommitPoll(ctx, current.Config.Repositories[0], current.Revision, state.Epoch, monitor.Batch{StartedAt: now, Full: true, Targets: map[string]monitor.Target{issue.ID: issue, pr.ID: pr}}, now)
	check(t, err)
	_, err = db.Enqueue(ctx, "first-request", "example", "develop", current.Revision, issue)
	check(t, err)
	_, err = db.Enqueue(ctx, "cancel-request", "example", "develop", current.Revision, pr)
	check(t, err)
	job, err := db.Pending(ctx, current.Revision)
	check(t, err)
	var first store.Request
	for _, candidate := range job {
		if candidate.ID == "first-request" {
			first = candidate
			break
		}
	}
	run, err := db.Claim(ctx, first, current.Revision, issue.ID, 1)
	check(t, err)
	log := filepath.Join(current.Config.DataDir, "runs", run, "workflow.log")
	check(t, os.MkdirAll(filepath.Dir(log), 0o700))
	check(t, os.WriteFile(log, []byte("<script>log fixture</script>"), 0o600))
	check(t, db.PrepareRun(ctx, run, first.Epoch, "0123456789012345678901234567890123456789", log))
	approval := store.EffectPlan{ID: "ap-test", GitHub: "owner/repo", Profile: "default", Specs: poller.EffectSteps(issue.ID, issue.Kind, config.Changes{AddLabels: []string{"approved"}})}
	check(t, db.SaveApproval(ctx, approval, "example", issue.ID, current.Revision))
	batches, err := db.Effects(ctx, approval.ID)
	check(t, err)
	check(t, db.RecordEffect(ctx, batches[0], batches[0].Steps[0], "failed", "fixture reflection error"))
	usage := codex.Usage{Buckets: map[string]codex.Bucket{"codex": {ID: "codex", Primary: &codex.Window{Used: new(14.5), Minutes: new(300), Reset: new(now.Add(time.Hour).Unix())}}}}
	check(t, db.SaveCodexProbe(ctx, "dev", usage, now, now, nil))
	pageAt(t, app.handler, "/", "owner/repo", "owner/other", "監視中")
	pageAt(t, app.handler, "/targets?repo=example&kind=issue&state=open&label=READY", "&lt;script&gt;fixture&lt;/script&gt;")
	pageAt(t, app.handler, "/targets/example/PR_2", "コンフリクト</dt><dd>なし")
	pageAt(t, app.handler, "/targets/example/I_1", "設計を承認", "設計書を開く", "Design Ready", "ap-test", "first-request", "未反映分を再試行", "fixture reflection error")
	pageAt(t, app.handler, "/runs?repo=example&target=I_1&state=running", "first-request", "実行中")
	pageAt(t, app.handler, "/runs/"+run, "停止を要求", "ログを開く")
	pageAt(t, app.handler, "/codex", "14.5%", "300分", "次回")
	pageAt(t, app.handler, "/settings/example", "設計承認", "起動履歴")
	res := pageAt(t, app.handler, "/runs/"+run+"/log", "<script>log fixture</script>")
	if media := res.Header().Get("Content-Type"); !strings.HasPrefix(media, "text/plain") {
		t.Fatalf("log content type: %s", media)
	}
	browser := pageAt(t, app.handler, "/runs/cancel-request", "キューを取り消す")
	cookie := browser.Result().Cookies()[0]
	form := url.Values{"csrf": {cookie.Value}, "id": {"cancel-request"}, "action": {"cancel"}}
	for _, bad := range []struct {
		origin, hostname string
		cookie           *http.Cookie
	}{
		{"http://example.invalid", host, cookie}, {"http://" + host, "example.invalid", cookie},
		{"", host, cookie}, {"http://" + host, host, nil},
	} {
		res := request(app.handler, http.MethodPost, "/actions", form, bad.origin, bad.hostname, bad.cookie)
		if res.Code != 403 {
			t.Fatalf("forged mutation returned %d", res.Code)
		}
	}
	forged := url.Values{"csrf": {cookie.Value}, "action": {"enqueue"}, "revision": {current.Revision}, "request": {"test-operation"}, "repo": {"example"}, "node": {"unknown"}}
	if res := request(app.handler, http.MethodPost, "/actions", forged, "http://"+host, host, cookie); res.Code != 404 {
		t.Fatalf("unregistered target: %d", res.Code)
	}
	res = request(app.handler, http.MethodPost, "/actions", form, "http://"+host, host, cookie)
	if res.Code != 303 {
		t.Fatalf("cancel: %d %s", res.Code, res.Body.String())
	}
	pageAt(t, app.handler, "/runs/cancel-request", "取消済み")
	form.Set("id", run)
	form.Set("action", "stop")
	res = request(app.handler, http.MethodPost, "/actions", form, "http://"+host, host, cookie)
	if res.Code != 303 {
		t.Fatalf("stop: %d %s", res.Code, res.Body.String())
	}
	pageAt(t, app.handler, "/runs/"+run, "登録済み")
	form.Set("id", approval.ID)
	form.Set("action", "retry-effects")
	res = request(app.handler, http.MethodPost, "/actions", form, "http://"+host, host, cookie)
	if res.Code != 303 {
		t.Fatalf("retry effects: %d %s", res.Code, res.Body.String())
	}
	batches, err = db.Effects(ctx, approval.ID)
	check(t, err)
	if batches[0].State != "pending" {
		t.Fatalf("effect was not queued for retry: %+v", batches[0])
	}
}

var proofPattern = regexp.MustCompile(`name="proof" value="([a-f0-9]{64})"`)

func TestDashboardSettingsPreviewSaveAndConflict(t *testing.T) {
	app := newFixture(t)
	s := app.session
	state, err := s.DB().MonitorState(t.Context(), "example", s.Current().Revision)
	check(t, err)
	now := time.Now()
	_, err = s.DB().CommitPoll(t.Context(), s.Current().Config.Repositories[0], s.Current().Revision, state.Epoch, monitor.Batch{
		StartedAt: now, Full: true, Targets: map[string]monitor.Target{"I_8": {ID: "I_8", Kind: config.Issue, State: "open", Number: 8, Title: "Candidate", Labels: []string{"deploy"}, CreatedAt: now, UpdatedAt: now}},
	}, now)
	check(t, err)
	response := pageAt(t, app.handler, "/settings/example", "監視を切り替え", "設定 YAML")
	cookie := response.Result().Cookies()[0]
	const preview = "/settings/example/preview"
	const save = "/settings/example/save"
	send := func(path string, form url.Values) *httptest.ResponseRecorder {
		return request(app.handler, http.MethodPost, path, form, "http://"+host, host, cookie)
	}
	disk, err := config.Load(s.ConfigPath())
	check(t, err)
	_, nodes, idx, err := loadRepoNode(disk, "example")
	check(t, err)
	draft, err := encodeYAML(detached(nodes.Content[idx]))
	check(t, err)
	changed := strings.Replace(draft, "label: ready", "label: deploy", 1)
	form := url.Values{"csrf": {cookie.Value}, "base": {disk.Revision}, "draft": {changed}}
	form.Set("draft", "id: example\nenabled: [\n")
	if res := send(preview, form); res.Code != 400 {
		t.Fatalf("invalid YAML preview: %d", res.Code)
	}
	form.Set("draft", changed)
	if res := send(save, form); res.Code != 409 {
		t.Fatalf("saved without preview: %d", res.Code)
	}
	res := send(preview, form)
	body := res.Body.String()
	token := proofPattern.FindStringSubmatch(body)
	if res.Code != 200 || !strings.Contains(body, "1 件") || !strings.Contains(body, "作り直し") || !strings.Contains(body, "#8 Candidate") || len(token) != 2 {
		t.Fatalf("preview: %d %s", res.Code, body)
	}
	form.Set("proof", token[1])
	diskAgain, err := config.Load(s.ConfigPath())
	check(t, err)
	if diskAgain.Revision != disk.Revision {
		t.Fatal("preview wrote configuration")
	}
	form.Set("draft", changed+"# edited after preview\n")
	if res := send(save, form); res.Code != 409 {
		t.Fatalf("saved unpreviewed changes: %d", res.Code)
	}
	form.Set("draft", changed)
	check(t, os.WriteFile(s.ConfigPath(), []byte(disk.YAML+"# external edit\n"), 0o600))
	if res := send(save, form); res.Code != 409 {
		t.Fatalf("overwrote an external edit: %d", res.Code)
	}
	if err := s.SaveConfig(disk.Revision, disk.YAML); !errors.Is(err, poller.ErrConfigConflict) {
		t.Fatalf("file CAS: %v", err)
	}
	disk, err = config.Load(s.ConfigPath())
	check(t, err)
	form.Set("base", disk.Revision)
	res = send(preview, form)
	token = proofPattern.FindStringSubmatch(res.Body.String())
	if res.Code != 200 || len(token) != 2 {
		t.Fatalf("fresh preview: %d %s", res.Code, res.Body.String())
	}
	form.Set("proof", token[1])
	var requests sync.WaitGroup
	codes := make(chan int, 2)
	for range 2 {
		requests.Go(func() { codes <- send(save, form).Code })
	}
	requests.Wait()
	first, second := <-codes, <-codes
	if !((first == 303 && second == 409) || (first == 409 && second == 303)) {
		t.Fatalf("concurrent saves: %d %d", first, second)
	}
	disk, err = config.Load(s.ConfigPath())
	check(t, err)
	if *disk.Config.Repositories[0].Rules[0].When.Label != "deploy" || disk.Config.Repositories[1].ID != "other" ||
		!strings.Contains(disk.YAML, "# external edit") || !strings.Contains(disk.YAML, "# Keep the neighboring repository.") {
		t.Fatalf("unexpected saved file: %s", disk.YAML)
	}
	applied, err := s.Reload(t.Context())
	check(t, err)
	if !applied || s.Current().Revision != disk.Revision {
		t.Fatal("saved revision did not activate")
	}
}

func TestRepositoryEditorPreservesSharedYAML(t *testing.T) {
	path := filepath.Join(t.TempDir(), "poller.yaml")
	body := strings.Replace(fixture, "add_labels: [approved]", "add_labels: &shared [approved]", 1)
	body = strings.Replace(body, "    workflows:\n      design:", "    design_approval:\n      add_labels: *shared\n    workflows:\n      design:", 1)
	base, err := config.Parse(path, body)
	check(t, err)
	_, nodes, index, err := loadRepoNode(base, "example")
	check(t, err)
	draft, err := encodeYAML(detached(nodes.Content[index]))
	check(t, err)
	if !strings.Contains(draft, "&shared") {
		t.Fatal("lost local anchor")
	}
	allowed := strings.Replace(draft, "enabled: true", "enabled: false", 1)
	next, err := mergeRepoYAML(path, base, "example", allowed)
	check(t, err)
	if next.Config.Repositories[0].Enabled || next.Config.Repositories[1].DesignApproval.AddLabels[0] != "approved" {
		t.Fatal("incorrect scoped replacement")
	}
	if _, err := mergeRepoYAML(path, base, "example", strings.Replace(draft, "[approved]", "[other-label]", 1)); err == nil {
		t.Fatal("edit modified a second repository through a shared alias")
	}
}
