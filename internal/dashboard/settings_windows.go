package dashboard

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"slices"
	"strings"

	"github.com/coco-papiyon/ariadflow/internal/config"
	"github.com/coco-papiyon/ariadflow/internal/monitor"
	"github.com/coco-papiyon/ariadflow/internal/poller"
	"github.com/coco-papiyon/ariadflow/internal/store"
	"gopkg.in/yaml.v3"
)

type settingsData struct {
	Repo               config.Repository
	Base, Draft, Proof string
	DiskError          string
	Warnings           []string
	Rules              []rulePreview
	Evaluations        []store.RuleEvaluation
	History            []store.QueueEntry
}

type rulePreview struct {
	Rule           config.Rule
	Enabled, Reset bool
	Count, Unknown int
	Matches        []monitor.Target
}

func yamlRepos(doc *yaml.Node) (*yaml.Node, error) {
	if doc.Kind == yaml.DocumentNode && len(doc.Content) == 1 && doc.Content[0].Kind == yaml.MappingNode {
		node := doc.Content[0]
		for i := 0; i < len(node.Content); i += 2 {
			if node.Content[i].Value != "repositories" {
				continue
			}
			repos := node.Content[i+1]
			if repos.Kind == yaml.AliasNode {
				repos = repos.Alias
			}
			if repos != nil && repos.Kind == yaml.SequenceNode {
				return repos, nil
			}
		}
	}
	return nil, errors.New("リポジトリの YAML を編集できません")
}

func detached(node *yaml.Node) *yaml.Node {
	local := make(map[*yaml.Node]bool)
	var locate func(*yaml.Node)
	locate = func(current *yaml.Node) {
		if current.Anchor != "" {
			local[current] = true
		}
		for _, child := range current.Content {
			locate(child)
		}
	}
	locate(node)
	return cloneYAML(node, local)
}

func cloneYAML(node *yaml.Node, local map[*yaml.Node]bool) *yaml.Node {
	if node.Kind == yaml.AliasNode && !local[node.Alias] {
		return cloneYAML(node.Alias, nil)
	}
	copy := *node
	if local == nil {
		copy.Anchor = ""
	}
	copy.Content = nil
	for _, child := range node.Content {
		copy.Content = append(copy.Content, cloneYAML(child, local))
	}
	return &copy
}

func encodeYAML(node *yaml.Node) (string, error) {
	var out bytes.Buffer
	enc := yaml.NewEncoder(&out)
	enc.SetIndent(2)
	err := enc.Encode(node)
	return out.String(), errors.Join(err, enc.Close())
}

func loadRepoNode(snapshot *config.Snapshot, id string) (*yaml.Node, *yaml.Node, int, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(snapshot.YAML), &doc); err != nil {
		return nil, nil, 0, err
	}
	repos, err := yamlRepos(&doc)
	if err != nil {
		return nil, nil, 0, err
	}
	for i, repo := range snapshot.Config.Repositories {
		if repo.ID == id && i < len(repos.Content) {
			return &doc, repos, i, nil
		}
	}
	return nil, nil, 0, errNotFound
}

func mergeRepoYAML(path string, base *config.Snapshot, id, draft string) (*config.Snapshot, error) {
	doc, repos, index, err := loadRepoNode(base, id)
	if err != nil {
		return nil, err
	}
	var fragment yaml.Node
	dec := yaml.NewDecoder(strings.NewReader(draft))
	if err := dec.Decode(&fragment); err != nil || len(fragment.Content) != 1 || fragment.Content[0].Kind != yaml.MappingNode {
		return nil, errors.New("リポジトリの YAML はキーと値の組で入力してください")
	}
	var extra yaml.Node
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, errors.New("YAML は1つの文書にしてください")
	}
	edited := fragment.Content[0]
	if original := repos.Content[index]; original.Anchor != "" {
		edited.Anchor = original.Anchor
	}
	repos.Content[index] = edited
	body, err := encodeYAML(doc)
	if err != nil {
		return nil, err
	}
	next, err := config.Parse(path, body)
	if err != nil {
		return nil, err
	}
	if next.Config.Repositories[index].ID != id {
		return nil, errors.New("リポジトリ ID は変更できません")
	}
	for i, repo := range next.Config.Repositories {
		if i != index && !reflect.DeepEqual(repo, base.Config.Repositories[i]) {
			return nil, errors.New("共有 YAML 定義が別のリポジトリにも影響します")
		}
	}
	return next, nil
}

func (d *dashboard) settings(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("repo")
	active := d.session.Current()
	repo, ok := repository(active, id)
	if !ok {
		d.lookupError(w, r, errNotFound)
		return
	}
	data := settingsData{Repo: repo}
	disk, err := config.Load(d.session.ConfigPath())
	if err != nil {
		data.DiskError = err.Error()
	} else {
		_, repos, index, err := loadRepoNode(disk, id)
		if err != nil {
			data.DiskError = err.Error()
		} else {
			data.Base = disk.Revision
			data.Draft, err = encodeYAML(detached(repos.Content[index]))
			if err != nil {
				d.fail(w, r, 500, err)
				return
			}
		}
	}
	d.showSettings(w, r, 200, data, "")
}

func (d *dashboard) showSettings(w http.ResponseWriter, r *http.Request, status int, data settingsData, problem string) {
	ctx := r.Context()
	items, err := d.db.RecentRuleEvaluations(ctx, data.Repo.ID, "")
	if err != nil {
		d.fail(w, r, 500, err)
		return
	}
	data.Evaluations = items
	history, err := d.db.QueueHistory(ctx, store.QueueFilter{Repository: data.Repo.ID})
	if err != nil {
		d.fail(w, r, 500, err)
		return
	}
	data.History = history[:min(len(history), 10)]
	p := page{Section: "settings", Title: "リポジトリ設定", Subtitle: data.Repo.GitHub, Error: problem, Data: data}
	if r.URL.Query().Get("notice") == "saved" {
		p.Message = "設定を保存しました。Poller が読み込み、次回の評価から適用します。"
	}
	d.render(w, r, status, p)
}

func (d *dashboard) proof(repo, base, draft string) string {
	mac := hmac.New(sha256.New, []byte(d.key))
	fmt.Fprintf(mac, "%q\n%q\n%s", repo, base, draft)
	return fmt.Sprintf("%x", mac.Sum(nil))
}

func (d *dashboard) changeSettings(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("repo")
	active := d.session.Current()
	repo, ok := repository(active, id)
	if !ok {
		d.lookupError(w, r, errNotFound)
		return
	}
	base, draft := r.PostForm.Get("base"), r.PostForm.Get("draft")
	draft = strings.ReplaceAll(draft, "\r\n", "\n")
	data := settingsData{Repo: repo, Base: base, Draft: draft}
	path := d.session.ConfigPath()
	disk, err := config.Load(path)
	if err != nil || disk.Revision != base {
		d.showSettings(w, r, 409, data, poller.ErrConfigConflict.Error())
		return
	}
	next, err := mergeRepoYAML(path, disk, id, draft)
	if err != nil {
		d.showSettings(w, r, 400, data, err.Error())
		return
	}
	proof := d.proof(id, base, draft)
	if strings.HasSuffix(r.URL.Path, "/save") {
		if !hmac.Equal([]byte(proof), []byte(r.PostForm.Get("proof"))) {
			d.showSettings(w, r, 409, data, "変更内容をプレビューしてから保存してください。")
			return
		}
		if err := d.session.SaveConfig(base, next.YAML); err != nil {
			d.showSettings(w, r, 409, data, err.Error())
			return
		}
		http.Redirect(w, r, withNotice(settingsURL(id), "saved"), http.StatusSeeOther)
		return
	}
	state, err := d.db.MonitorState(r.Context(), id, active.Revision)
	if err != nil {
		d.fail(w, r, 409, err)
		return
	}
	candidate, _ := repository(next, id)
	data.Proof, data.Warnings = proof, next.Warnings
	data.Rules = previewRules(repo, candidate, state.Targets)
	d.showSettings(w, r, 200, data, "")
}

func previewRules(active, candidate config.Repository, targets map[string]monitor.Target) []rulePreview {
	rules := make(map[string]config.Rule)
	for _, rule := range active.Rules {
		rules[rule.ID] = rule
	}
	var entries []rulePreview
	for _, rule := range candidate.Rules {
		enabled := candidate.Enabled && rule.Enabled
		previous, exists := rules[rule.ID]
		p := rulePreview{Rule: rule, Enabled: enabled, Reset: enabled && (!active.Enabled || !exists || !reflect.DeepEqual(previous, rule))}
		for _, target := range targets {
			if target.Kind != rule.Target {
				continue
			}
			switch monitor.Evaluate(rule.When, target, nil) {
			case monitor.Unknown:
				p.Unknown++
			case monitor.Matched:
				p.Matches = append(p.Matches, target)
				p.Count++
			}
		}
		slices.SortFunc(p.Matches, func(a, b monitor.Target) int { return a.Number - b.Number })
		entries = append(entries, p)
	}
	return entries
}
