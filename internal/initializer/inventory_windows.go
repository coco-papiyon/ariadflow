package initializer

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/coco-papiyon/ariadflow/internal/github"
	"github.com/coco-papiyon/ariadflow/internal/runner"
)

const fileLimit = 256 << 10
const customization = ".conductor/init/"

type evidence struct {
	ID, Path, Category string
}

type check struct {
	ID      string   `json:"-"`
	Program string   `json:"program"`
	Args    []string `json:"args"`
}

var knownChecks = []check{
	{"go-test", "go", []string{"test", "./..."}},
	{"go-vet", "go", []string{"vet", "./..."}},
	{"npm-test", "npm", []string{"test"}},
	{"pytest", "python", []string{"-m", "pytest"}},
	{"cargo-test", "cargo", []string{"test"}},
	{"dotnet-test", "dotnet", []string{"test"}},
}

type inventory struct {
	Evidence []evidence
	Checks   map[string][]string
	Blocked  map[string][]string
	Focus    []string
}

func git(ctx context.Context, exe, dir string, args ...string) ([]byte, error) {
	result, err := runner.Tool(ctx, exe, dir, "", append([]string{"-c", "core.hooksPath=NUL", "-c", "core.fsmonitor=false"}, args...),
		"GIT_TERMINAL_PROMPT=0", "GCM_INTERACTIVE=Never")
	if err != nil {
		return nil, err
	}
	if result.Code != 0 {
		return nil, errors.New("Git command failed; check the local checkout and its origin")
	}
	return result.Output, nil
}

func locateCheckout(ctx context.Context, exe, checkout, expected string) (string, string, error) {
	dir, err := filepath.Abs(checkout)
	if err != nil {
		return "", "", err
	}
	top, err := git(ctx, exe, dir, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", "", err
	}
	dir = filepath.Clean(strings.TrimSpace(string(top)))
	if !filepath.IsAbs(dir) {
		return "", "", errors.New("Git did not identify a local checkout")
	}
	remote, err := git(ctx, exe, dir, "remote", "get-url", "origin")
	if err != nil {
		return "", "", err
	}
	name := github.OriginRepository(strings.TrimSpace(string(remote)))
	if name == "" {
		return "", "", errors.New("origin must name a GitHub.com repository without credentials in its URL")
	}
	if expected != "" && !strings.EqualFold(name, expected) {
		return "", "", errors.New("the registered GitHub repository and origin do not match")
	}
	return dir, name, nil
}

func readText(root *os.Root, path string) ([]byte, error) {
	if !fs.ValidPath(path) || path == "." || strings.ContainsAny(path, "\\:") {
		return nil, errors.New("invalid relative file path")
	}
	parts := strings.Split(path, "/")
	for i := range parts {
		p := strings.Join(parts[:i+1], "/")
		info, err := root.Lstat(p)
		if err != nil {
			return nil, err
		}
		if i < len(parts)-1 && !info.IsDir() || i == len(parts)-1 && (!info.Mode().IsRegular() || info.Size() > fileLimit) {
			return nil, errors.New("path is not a bounded regular file")
		}
	}
	f, err := root.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, fileLimit+1))
	if err != nil {
		return nil, err
	}
	if len(data) > fileLimit || !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
		return nil, errors.New("expected a bounded UTF-8 text file")
	}
	return data, nil
}

func category(path string) string {
	lower := strings.ToLower(path)
	base := filepath.Base(lower)
	switch {
	case base == "agents.md" || base == "contributing.md" || base == "readme.md":
		return "conventions"
	case strings.HasPrefix(lower, "docs/") && strings.HasSuffix(lower, ".md"):
		return "documentation"
	case strings.HasPrefix(lower, ".github/workflows/") && (strings.HasSuffix(lower, ".yml") || strings.HasSuffix(lower, ".yaml")):
		return "ci"
	case strings.HasPrefix(lower, ".conductor/") && !strings.HasPrefix(lower, customization) &&
		(strings.HasSuffix(lower, ".yaml") || strings.HasSuffix(lower, ".json") || strings.HasSuffix(lower, ".ps1")):
		return "conductor"
	case strings.HasPrefix(lower, ".agents/skills/") && base == "skill.md":
		return "skill"
	case slices.Contains([]string{"go.mod", "package.json", "makefile", "justfile", "cargo.toml", "pyproject.toml", "pom.xml", "build.gradle", "build.gradle.kts"}, lower) ||
		!strings.Contains(lower, "/") && (strings.HasSuffix(lower, ".sln") || strings.HasSuffix(lower, ".csproj")):
		return "build"
	case strings.HasPrefix(lower, "tests/") && (base == "readme.md" || base == "testing.md"):
		return "test"
	}
	return ""
}

var commandLine = regexp.MustCompile(`^(?:[-*>] +)?(?:run: +)?(?:\x60|\$ )?([A-Za-z0-9 ./-]+)(?:\x60)?$`)

// Index only exact, established command forms. Raw repository text never enters a model prompt.
func confirmedChecks(data []byte) map[string]bool {
	found := make(map[string]bool)
	for _, line := range strings.Split(string(data), "\n") {
		m := commandLine.FindStringSubmatch(strings.TrimSpace(line))
		if len(m) != 2 {
			continue
		}
		value := strings.Join(strings.Fields(m[1]), " ")
		for _, cmd := range knownChecks {
			if value == cmd.Program+" "+strings.Join(cmd.Args, " ") {
				found[cmd.ID] = true
			}
		}
	}
	return found
}

var focusTerms = []struct {
	Label string
	Terms []string
}{
	{"correctness", []string{"correctness", "正しさ", "正確性"}},
	{"regressions", []string{"regression", "リグレッション", "回帰"}},
	{"failure handling", []string{"error handling", "failure handling", "異常系", "失敗"}},
	{"test coverage", []string{"test coverage", "カバレッジ", "テスト"}},
	{"accessibility", []string{"accessibility", "アクセシビリティ"}},
	{"documentation", []string{"documentation", "ドキュメント", "文書"}},
	{"concurrency", []string{"concurrency", "並行", "排他"}},
	{"compatibility", []string{"compatibility", "互換性"}},
	{"checklist format", []string{"checklist", "チェックリスト"}},
	{"table format", []string{"table format", "表形式"}},
}

func scanFocus(data []byte) []string {
	var tags []string
	input := strings.ToLower(string(data))
	for _, item := range focusTerms {
		if slices.ContainsFunc(item.Terms, func(term string) bool { return strings.Contains(input, term) }) {
			tags = append(tags, item.Label)
		}
	}
	return tags
}

func inspect(ctx context.Context, exe, dir string, root *os.Root) (inventory, []string, error) {
	raw, err := git(ctx, exe, dir, "ls-files", "-z")
	if err != nil {
		return inventory{}, nil, err
	}
	items := inventory{Checks: make(map[string][]string), Blocked: make(map[string][]string)}
	var notes []string
	var seen = make(map[string]bool)
	for path := range strings.SplitSeq(string(raw), "\x00") {
		if seen[path] {
			continue
		}
		seen[path] = true
		camp := category(path)
		if camp == "" {
			continue
		}
		if len(items.Evidence) >= 160 {
			notes = append(notes, "調査対象の上限（160ファイル）を超えたため、一部の追跡ファイルを省略した。")
			break
		}
		data, err := readText(root, path)
		if err != nil {
			notes = append(notes, "読み取り範囲外: "+path)
			continue
		}
		items.add(path, camp, data)
	}
	data, err := readText(root, customization+"instructions.md")
	if err == nil {
		items.add(customization+"instructions.md", "generation preferences", data)
		items.Focus = scanFocus(data)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return items, notes, err
	}
	for _, check := range knownChecks {
		if len(items.Checks[check.ID]) > 0 && len(items.Blocked[check.ID]) > 0 {
			notes = append(notes, fmt.Sprintf("%s の実行を推奨する記述（%s）と禁止する記述（%s）が見つかったため保留。",
				check.ID, strings.Join(items.Checks[check.ID], ", "), strings.Join(items.Blocked[check.ID], ", ")))
		}
	}
	return items, notes, nil
}

func (i *inventory) add(path, category string, data []byte) {
	id := fmt.Sprintf("E%d", len(i.Evidence)+1)
	i.Evidence = append(i.Evidence, evidence{id, path, category})
	for key := range confirmedChecks(data) {
		i.Checks[key] = append(i.Checks[key], id)
	}
	if i.Blocked == nil {
		i.Blocked = make(map[string][]string)
	}
	for _, line := range strings.Split(strings.ToLower(string(data)), "\n") {
		if !slices.ContainsFunc([]string{"do not run", "never run", "must not run", "禁止", "実行しない", "避ける"}, func(term string) bool { return strings.Contains(line, term) }) {
			continue
		}
		for _, cmd := range knownChecks {
			if strings.Contains(line, cmd.Program+" "+strings.Join(cmd.Args, " ")) && !slices.Contains(i.Blocked[cmd.ID], id) {
				i.Blocked[cmd.ID] = append(i.Blocked[cmd.ID], id)
			}
		}
	}
}
