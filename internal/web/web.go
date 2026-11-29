// Package web serves the browser UI and forwards actions to the agent.
package web

import (
	"context"
	"embed"
	"errors"
	"html/template"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"dioskuri/internal/api"
	"dioskuri/internal/history"
	"dioskuri/internal/report"
)

//go:embed templates/*.html
var templateFS embed.FS

//go:embed static
var staticFS embed.FS

// Agent is what the UI needs from the agent; *Client implements it.
type Agent interface {
	Status(ctx context.Context) (api.Status, error)
	Mount(ctx context.Context, disk, password string) error
	StartRun(ctx context.Context, modules []string) (int64, error)
	Cancel(ctx context.Context) error
	Eject(ctx context.Context) error
	Runs(ctx context.Context, limit int) ([]history.Run, error)
	Run(ctx context.Context, id int64) (history.Run, error)
	Events(ctx context.Context) (io.ReadCloser, error)
	ResticCalls(ctx context.Context, runID int64) ([]history.ResticCall, error)
	ResticCall(ctx context.Context, id int64) (history.ResticCall, error)
	DiskState(ctx context.Context, disk string) (history.RepoState, error)
}

// Server is the web UI.
type Server struct {
	agent        Agent
	log          *slog.Logger
	allowedHosts []string
	pages        map[string]*template.Template
}

// NewServer parses templates and returns the UI server.
func NewServer(agent Agent, log *slog.Logger, allowedHosts []string) (*Server, error) {
	s := &Server{agent: agent, log: log, allowedHosts: allowedHosts, pages: map[string]*template.Template{}}
	funcs := template.FuncMap{
		"bytes":  report.Bytes,
		"date":   formatTime,
		"since":  since,
		"dur":    func(a, b time.Time) string { return report.Duration(b.Sub(a)) },
		"upper":  strings.ToUpper,
		"join":   strings.Join,
		"used":   func(d api.DiskStatus) int64 { return d.SizeBytes - d.FreeBytes },
		"pct":    usedPercent,
		"head":   head,
		"ms":     func(d time.Duration) string { return report.Duration(d) },
		"short":  func(id string) string { return id[:min(8, len(id))] },
		"speed":  report.Speed,
		"dict":   dict,
		"status": func(s history.Status) string { return string(s) },
	}
	for _, page := range []string{"dashboard", "runs", "run", "disk", "call", "module"} {
		t, err := template.New("layout.html").Funcs(funcs).ParseFS(templateFS, "templates/layout.html", "templates/"+page+".html")
		if err != nil {
			return nil, err
		}
		s.pages[page] = t
	}
	return s, nil
}

// usedPercent is the disk usage in percent, for SVG meter widths.
func usedPercent(d api.DiskStatus) int {
	if d.SizeBytes <= 0 {
		return 0
	}
	p := int((d.SizeBytes - d.FreeBytes) * 100 / d.SizeBytes)
	return max(0, min(100, p))
}

// head returns at most n items, for long warning lists.
func head(items []string, n int) []string {
	if len(items) > n {
		return items[:n]
	}
	return items
}

func formatTime(t time.Time) string {
	if t.IsZero() {
		return "never"
	}
	return t.Local().Format("2006-01-02 15:04")
}

func since(t time.Time) string {
	if t.IsZero() {
		return "never"
	}
	days := int(time.Since(t).Hours() / 24)
	switch days {
	case 0:
		return "today"
	case 1:
		return "1 day ago"
	}
	return strconv.Itoa(days) + " days ago"
}

// Handler returns the routes wrapped in request checks.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	static, _ := fs.Sub(staticFS, "static")
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServerFS(static)))
	mux.HandleFunc("GET /{$}", s.dashboard)
	mux.HandleFunc("GET /health", s.health)
	mux.HandleFunc("GET /runs", s.runs)
	mux.HandleFunc("GET /runs/{id}", s.run)
	mux.HandleFunc("GET /runs/{id}/warnings/{module}", s.warnings)
	mux.HandleFunc("GET /runs/{id}/modules/{module}", s.modulePage)
	mux.HandleFunc("GET /calls/{id}", s.callPage)
	mux.HandleFunc("GET /calls/{id}/{part}", s.callPart)
	mux.HandleFunc("GET /disks/{name}", s.disk)
	mux.HandleFunc("GET /events", s.events)
	mux.HandleFunc("POST /mount", s.mount)
	mux.HandleFunc("POST /run", s.startRun)
	mux.HandleFunc("POST /cancel", s.cancel)
	mux.HandleFunc("POST /eject", s.eject)
	return s.guard(mux)
}

// guard rejects unexpected Host headers (DNS rebinding) and cross-site form
// posts, and sets protective headers. It is not authentication.
func (s *Server) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if len(s.allowedHosts) > 0 && !slices.Contains(s.allowedHosts, r.Host) {
			s.log.Warn("rejected request host", "host", r.Host, "remote", r.RemoteAddr)
			http.Error(w, "unknown host", http.StatusMisdirectedRequest)
			return
		}
		if r.Method == http.MethodPost && !sameOrigin(r) {
			s.log.Warn("rejected cross-site request", "origin", r.Header.Get("Origin"), "remote", r.RemoteAddr)
			http.Error(w, "cross-site request rejected", http.StatusForbidden)
			return
		}
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'self'; frame-ancestors 'none'; form-action 'self'")
		h.Set("X-Content-Type-Options", "nosniff")
		// Not "no-referrer": browsers then send "Origin: null" on form posts,
		// which sameOrigin must reject.
		h.Set("Referrer-Policy", "same-origin")
		h.Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}

func sameOrigin(r *http.Request) bool {
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" && site != "none" {
		return false
	}
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	return err == nil && u.Host == r.Host
}

type flash struct {
	Msg string
	Err string
}

func readFlash(r *http.Request) flash {
	q := r.URL.Query()
	return flash{Msg: q.Get("msg"), Err: q.Get("err")}
}

func redirect(w http.ResponseWriter, r *http.Request, msg string, err error) {
	q := url.Values{}
	if msg != "" {
		q.Set("msg", msg)
	}
	if err != nil {
		q.Set("err", err.Error())
	}
	target := "/"
	if len(q) > 0 {
		target += "?" + q.Encode()
	}
	http.Redirect(w, r, target, http.StatusSeeOther)
}

func (s *Server) render(w http.ResponseWriter, page string, data any) {
	if err := s.pages[page].ExecuteTemplate(w, "layout.html", data); err != nil {
		s.log.Error("render failed", "page", page, "err", err)
	}
}

type dashboardData struct {
	Flash   flash
	Status  api.Status
	Present []api.DiskStatus
	Runs    []history.Run
	Error   string
}

// health answers a plain "ok" when the agent responds, for monitors and a
// forward-auth proxy that leaves this path open; it reveals no backup data.
func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	if _, err := s.agent.Status(r.Context()); err != nil {
		s.log.Warn("health check: agent unavailable", "err", err)
		w.WriteHeader(http.StatusServiceUnavailable)
		io.WriteString(w, "agent unavailable\n")
		return
	}
	io.WriteString(w, "ok\n")
}

func (s *Server) dashboard(w http.ResponseWriter, r *http.Request) {
	d := dashboardData{Flash: readFlash(r)}
	st, err := s.agent.Status(r.Context())
	if err != nil {
		d.Error = err.Error()
	}
	d.Status = st
	for _, disk := range st.Disks {
		if disk.Present {
			d.Present = append(d.Present, disk)
		}
	}
	// Offer the due disk first.
	slices.SortStableFunc(d.Present, func(a, b api.DiskStatus) int {
		switch {
		case a.Name == st.Due.Disk:
			return -1
		case b.Name == st.Due.Disk:
			return 1
		}
		return 0
	})
	if runs, err := s.agent.Runs(r.Context(), 10); err == nil {
		d.Runs = runs
	}
	s.render(w, "dashboard", d)
}

func (s *Server) runs(w http.ResponseWriter, r *http.Request) {
	runs, err := s.agent.Runs(r.Context(), 200)
	data := struct {
		Runs  []history.Run
		Error string
	}{Runs: runs}
	if err != nil {
		data.Error = err.Error()
	}
	s.render(w, "runs", data)
}

func (s *Server) run(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	run, err := s.agent.Run(r.Context(), id)
	var ae *AgentError
	if errors.As(err, &ae) && ae.Status == http.StatusNotFound {
		http.NotFound(w, r)
		return
	}
	data := struct {
		Run   history.Run
		Calls []history.ResticCall
		Error string
	}{Run: run}
	if err != nil {
		data.Error = err.Error()
	} else if data.Calls, err = s.agent.ResticCalls(r.Context(), id); err != nil {
		data.Error = err.Error()
	}
	s.render(w, "run", data)
}

// callPart serves the full stdout, stderr, or summary of a restic call.
func (s *Server) callPart(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	c, err := s.agent.ResticCall(r.Context(), id)
	var ae *AgentError
	if errors.As(err, &ae) && ae.Status == http.StatusNotFound {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	var body string
	switch r.PathValue("part") {
	case "stdout":
		body = c.Stdout
	case "stderr":
		body = c.Stderr
	case "summary":
		body = c.Summary
	default:
		http.NotFound(w, r)
		return
	}
	// Exactly what is stored, so it can be saved or piped into tools.
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	io.WriteString(w, body)
}

// callPage shows one restic call with its summary and output, JSON as trees.
func (s *Server) callPage(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	c, err := s.agent.ResticCall(r.Context(), id)
	var ae *AgentError
	if errors.As(err, &ae) && ae.Status == http.StatusNotFound {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	data := struct {
		Call                     history.ResticCall
		Subcommand               string
		Summary                  template.HTML
		Stdout, Stderr           []outputLine
		StdoutTotal, StderrTotal int
	}{Call: c, Subcommand: subcommand(c.Command)}
	data.Summary, _ = jsonTree(c.Summary)
	data.Stdout, data.StdoutTotal = outputLines(c.Stdout)
	data.Stderr, data.StderrTotal = outputLines(c.Stderr)
	s.render(w, "call", data)
}

// subcommand is the restic command name, "restic backup --json …" -> "backup".
func subcommand(cmd string) string {
	for _, w := range strings.Fields(cmd) {
		if w != "restic" && !strings.HasPrefix(w, "-") {
			return w
		}
	}
	return cmd
}

// dict builds a map for passing several values to a template.
func dict(kv ...any) map[string]any {
	m := map[string]any{}
	for i := 0; i+1 < len(kv); i += 2 {
		if k, ok := kv[i].(string); ok {
			m[k] = kv[i+1]
		}
	}
	return m
}

// disk shows the newest recorded repository state of a disk.
func (s *Server) disk(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	st, err := s.agent.DiskState(r.Context(), name)
	var ae *AgentError
	var v diskView
	switch {
	case errors.As(err, &ae) && ae.Status == http.StatusNotFound:
		v = diskView{Name: name, Missing: true}
	case err != nil:
		v = diskView{Name: name, Error: err.Error()}
	default:
		v = buildDiskView(name, st)
	}
	s.render(w, "disk", v)
}

// maxWarningLines limits the warnings rendered on the module page.
const maxWarningLines = 2000

// modulePage shows one module's result in a run: facts, error, warnings
// grouped by cause, the full warning log, and its restic calls.
func (s *Server) modulePage(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	run, err := s.agent.Run(r.Context(), id)
	var ae *AgentError
	if errors.As(err, &ae) && ae.Status == http.StatusNotFound {
		http.NotFound(w, r)
		return
	}
	data := struct {
		RunID   int64
		Result  *history.ModuleResult
		Reasons []warningReason
		Shown   []string
		Total   int
		Calls   []history.ResticCall
		Error   string
	}{RunID: id}
	if err != nil {
		data.Error = err.Error()
		s.render(w, "module", data)
		return
	}
	name := r.PathValue("module")
	for i := range run.Results {
		if run.Results[i].Module == name {
			data.Result = &run.Results[i]
		}
	}
	if data.Result == nil {
		http.NotFound(w, r)
		return
	}
	data.Reasons = groupWarnings(data.Result.Warnings)
	data.Total = len(data.Result.Warnings)
	data.Shown = head(data.Result.Warnings, maxWarningLines)
	if calls, err := s.agent.ResticCalls(r.Context(), id); err == nil {
		for _, c := range calls {
			if c.Module == name {
				data.Calls = append(data.Calls, c)
			}
		}
	}
	s.render(w, "module", data)
}

// warningReason is one cause of warnings with how often it occurred.
type warningReason struct {
	Reason  string
	Count   int
	Example string
}

// groupWarnings counts warnings by their cause, the text after the last
// ": " (for example "operation not permitted"), most frequent first.
func groupWarnings(warnings []string) []warningReason {
	index := map[string]int{}
	var out []warningReason
	for _, w := range warnings {
		reason := w
		if i := strings.LastIndex(w, ": "); i >= 0 {
			reason = w[i+2:]
		}
		if i, ok := index[reason]; ok {
			out[i].Count++
			continue
		}
		index[reason] = len(out)
		out = append(out, warningReason{Reason: reason, Count: 1, Example: w})
	}
	slices.SortStableFunc(out, func(a, b warningReason) int { return b.Count - a.Count })
	return out
}

// warnings serves all warnings of one module in a run as plain text.
func (s *Server) warnings(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	run, err := s.agent.Run(r.Context(), id)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	for _, m := range run.Results {
		if m.Module == r.PathValue("module") {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			for _, line := range m.Warnings {
				io.WriteString(w, line+"\n")
			}
			return
		}
	}
	http.NotFound(w, r)
}

func (s *Server) mount(w http.ResponseWriter, r *http.Request) {
	disk, password := r.FormValue("disk"), r.FormValue("password")
	err := s.agent.Mount(r.Context(), disk, password)
	if err != nil {
		redirect(w, r, "", err)
		return
	}
	s.log.Info("disk unlocked from UI", "disk", disk, "remote", r.RemoteAddr)
	redirect(w, r, "Disk "+disk+" mounted.", nil)
}

func (s *Server) startRun(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		redirect(w, r, "", err)
		return
	}
	mods := r.PostForm["module"]
	if len(mods) == 0 {
		redirect(w, r, "", errors.New("select at least one module"))
		return
	}
	id, err := s.agent.StartRun(r.Context(), mods)
	if err != nil {
		redirect(w, r, "", err)
		return
	}
	s.log.Info("run started from UI", "run", id, "remote", r.RemoteAddr)
	redirect(w, r, "Backup run "+strconv.FormatInt(id, 10)+" started.", nil)
}

func (s *Server) cancel(w http.ResponseWriter, r *http.Request) {
	err := s.agent.Cancel(r.Context())
	s.log.Info("cancel requested from UI", "remote", r.RemoteAddr)
	redirect(w, r, "Cancelling the run.", err)
}

func (s *Server) eject(w http.ResponseWriter, r *http.Request) {
	if err := s.agent.Eject(r.Context()); err != nil {
		redirect(w, r, "", err)
		return
	}
	redirect(w, r, "Disk unmounted; safe to unplug.", nil)
}

// events relays the agent's server-sent events to the browser.
func (s *Server) events(w http.ResponseWriter, r *http.Request) {
	body, err := s.agent.Events(r.Context())
	if err != nil {
		http.Error(w, "agent unavailable", http.StatusBadGateway)
		return
	}
	defer body.Close()
	w.Header().Set("Content-Type", "text/event-stream")
	rc := http.NewResponseController(w)
	buf := make([]byte, 32<<10)
	for {
		n, err := body.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return
			}
			if rc.Flush() != nil {
				return
			}
		}
		if err != nil {
			return
		}
	}
}
