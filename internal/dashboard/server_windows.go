// Package dashboard serves the Poller's local operator interface.
package dashboard

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"errors"
	"html/template"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/coco-papiyon/ariadflow/internal/config"
	"github.com/coco-papiyon/ariadflow/internal/poller"
	"github.com/coco-papiyon/ariadflow/internal/store"
)

//go:embed web/*
var web embed.FS

const cookieName = "ariadflow_csrf"
const maxForm = 1 << 20

type dashboard struct {
	session  *poller.Session
	db       *store.Store
	operator poller.Operator
	host     string
	key      string
	views    *template.Template
}

type Server struct {
	server  *http.Server
	Address string
	Errors  <-chan error
}

func Start(session *poller.Session) (*Server, error) {
	addr := session.Current().Config.DashboardAddr
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	host := listener.Addr().String()
	server := &http.Server{Handler: newHandler(session, host), ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout: 10 * time.Second, WriteTimeout: 45 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 16 << 10}
	done := make(chan error, 1)
	go func() {
		if err := server.Serve(listener); !errors.Is(err, http.ErrServerClosed) {
			done <- err
		}
	}()
	return &Server{server: server, Address: "http://" + host, Errors: done}, nil
}

func (s *Server) Close() {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if s.server.Shutdown(ctx) != nil {
		_ = s.server.Close()
	}
}

func newHandler(session *poller.Session, host string) http.Handler {
	d := &dashboard{session: session, db: session.DB(), operator: poller.NewOperator(session.DB()), host: host, key: rand.Text()}
	d.views = template.Must(template.New("dashboard").Funcs(template.FuncMap{
		"state": stateLabel, "stamp": timestamp, "short": short, "targetURL": targetURL, "runURL": runURL,
		"runState": runState, "percent": percent, "reset": resetTime, "profileURL": settingsURL,
		"strings": func(s string) []string { return strings.Split(s, ",") }, "join": join, "clock": clock, "conflicts": conflicts,
		"effectSection": effectSection, "usageInfo": usageInfo,
		"failed": failedSteps,
	}).ParseFS(web, "web/*.html"))
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", d.repositories)
	mux.HandleFunc("GET /targets", d.targets)
	mux.HandleFunc("GET /targets/{repo}/{node}", d.target)
	mux.HandleFunc("GET /runs", d.runs)
	mux.HandleFunc("GET /runs/{id}", d.run)
	mux.HandleFunc("GET /runs/{id}/log", d.log)
	mux.HandleFunc("GET /codex", d.codex)
	mux.HandleFunc("GET /settings/{repo}", d.settings)
	mux.HandleFunc("POST /settings/{repo}/preview", d.changeSettings)
	mux.HandleFunc("POST /settings/{repo}/save", d.changeSettings)
	mux.HandleFunc("POST /actions", d.action)
	for _, asset := range []struct{ name, kind string }{{"app.css", "text/css; charset=utf-8"}, {"app.js", "text/javascript; charset=utf-8"}} {
		data, err := web.ReadFile("web/" + asset.name)
		if err != nil {
			panic(err)
		}
		mux.HandleFunc("GET /assets/"+asset.name, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", asset.kind)
			_, _ = w.Write(data)
		})
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
		ip, _, err := net.SplitHostPort(r.RemoteAddr)
		if r.Host != d.host || err != nil || !net.ParseIP(ip).IsLoopback() {
			http.Error(w, "許可されていないホストです", http.StatusForbidden)
			return
		}
		if r.Method == http.MethodPost {
			if r.Header.Get("Origin") != "http://"+d.host {
				http.Error(w, "許可されていない送信元です", http.StatusForbidden)
				return
			}
			r.Body = http.MaxBytesReader(w, r.Body, maxForm)
			if err := r.ParseForm(); err != nil {
				status := http.StatusBadRequest
				var tooBig *http.MaxBytesError
				if errors.As(err, &tooBig) {
					status = http.StatusRequestEntityTooLarge
				}
				http.Error(w, "送信されたフォームを読み取れません", status)
				return
			}
			cookie, err := r.Cookie(cookieName)
			token := r.PostForm.Get("csrf")
			if err != nil || len(token) < 20 || subtle.ConstantTimeCompare([]byte(cookie.Value), []byte(token)) != 1 {
				http.Error(w, "ページを再読み込みしてから操作してください", http.StatusForbidden)
				return
			}
		}
		mux.ServeHTTP(w, r)
	})
}

type page struct {
	Section, Title, Subtitle, CSRF, RequestID, Revision, Message, Error string
	Repos                                                               []config.Repository
	Data                                                                any
}

func (d *dashboard) render(w http.ResponseWriter, r *http.Request, status int, p page) {
	if cookie, err := r.Cookie(cookieName); err == nil && len(cookie.Value) >= 20 && len(cookie.Value) <= 100 {
		p.CSRF = cookie.Value
	} else {
		p.CSRF = rand.Text()
		http.SetCookie(w, &http.Cookie{Name: cookieName, Value: p.CSRF, Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode})
	}
	p.RequestID = rand.Text()
	snapshot := d.session.Current()
	p.Revision, p.Repos = snapshot.Revision, snapshot.Config.Repositories
	var output bytes.Buffer
	if err := d.views.ExecuteTemplate(&output, "layout", p); err != nil {
		http.Error(w, "画面を表示できません", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = io.Copy(w, &output)
}

func (d *dashboard) fail(w http.ResponseWriter, r *http.Request, status int, err error) {
	d.render(w, r, status, page{Title: "操作を完了できません", Error: err.Error()})
}

func repository(snapshot *config.Snapshot, id string) (config.Repository, bool) {
	for _, repo := range snapshot.Config.Repositories {
		if repo.ID == id {
			return repo, true
		}
	}
	return config.Repository{}, false
}

func registered(snapshot *config.Snapshot) []string {
	ids := make([]string, 0, len(snapshot.Config.Repositories))
	for _, repo := range snapshot.Config.Repositories {
		ids = append(ids, repo.ID)
	}
	return ids
}

func targetURL(repo, node string) string {
	return "/targets/" + url.PathEscape(repo) + "/" + url.PathEscape(node)
}
func runURL(id string) string        { return "/runs/" + url.PathEscape(id) }
func settingsURL(repo string) string { return "/settings/" + url.PathEscape(repo) }
func githubURL(repo, kind string, number int) string {
	part := "issues"
	if kind == config.PullRequest {
		part = "pull"
	}
	return "https://github.com/" + repo + "/" + part + "/" + strconv.Itoa(number)
}

func short(value string) string {
	if len(value) > 12 {
		return value[:12]
	}
	return value
}

func timestamp(value string) string {
	t, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return "—"
	}
	return clock(t)
}

func clock(t time.Time) string {
	if t.IsZero() {
		return "—"
	}
	return t.Local().Format("2006/01/02 15:04:05")
}

func join(values []string) string {
	if len(values) == 0 {
		return "—"
	}
	return strings.Join(values, "、")
}

func conflicts(value *bool) string {
	if value == nil {
		return "判定待ち・未取得"
	}
	if *value {
		return "あり"
	}
	return "なし"
}
