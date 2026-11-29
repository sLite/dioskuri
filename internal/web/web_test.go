package web

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"dioskuri/internal/api"
	"dioskuri/internal/history"
)

type fakeAgent struct {
	status    api.Status
	statusErr error
	mounted   string
	password  string
	started   []string
}

func (f *fakeAgent) Status(context.Context) (api.Status, error) { return f.status, f.statusErr }
func (f *fakeAgent) Mount(_ context.Context, disk, password string) error {
	if password != "right" {
		return &AgentError{Status: 409, Msg: "wrong password for disk " + disk}
	}
	f.mounted, f.password = disk, password
	return nil
}
func (f *fakeAgent) StartRun(_ context.Context, m []string) (int64, error) {
	f.started = m
	return 4, nil
}
func (f *fakeAgent) Cancel(context.Context) error { return nil }
func (f *fakeAgent) Eject(context.Context) error  { return nil }
func (f *fakeAgent) Runs(context.Context, int) ([]history.Run, error) {
	return []history.Run{{ID: 3, Disk: "castor", Status: history.OK, StartedAt: time.Now()}}, nil
}
func (f *fakeAgent) Run(_ context.Context, id int64) (history.Run, error) {
	return history.Run{ID: id, Disk: "castor", Status: history.Warning, Results: []history.ModuleResult{{Module: "server", Status: history.Warning, Warnings: []string{"<script>"}}}}, nil
}
func (f *fakeAgent) ResticCalls(_ context.Context, runID int64) ([]history.ResticCall, error) {
	return []history.ResticCall{{ID: 9, RunID: runID, Module: "server", Command: "restic --repo /mnt/dioskuri/restic --password-file /dev/fd/3 backup --json", ExitCode: 3, StdoutBytes: 10, StderrBytes: 20, Summary: "{}"}}, nil
}
func (f *fakeAgent) ResticCall(_ context.Context, id int64) (history.ResticCall, error) {
	if id != 9 {
		return history.ResticCall{}, &AgentError{Status: 404, Msg: "not found"}
	}
	return history.ResticCall{ID: 9, RunID: 3, Command: "restic backup --json --host server", ExitCode: 3, Disk: "castor", Module: "server",
		Summary: `{"message_type":"summary","files_new":3,"data_added":306907341,"snapshot_id":"ae1a"}`,
		Stdout:  "{\"message_type\":\"summary\",\"files_new\":3}\nplain text line\n",
		Stderr:  "<b>err</b>"}, nil
}
func (f *fakeAgent) DiskState(_ context.Context, disk string) (history.RepoState, error) {
	if disk != "castor" {
		return history.RepoState{}, &AgentError{Status: 404, Msg: "not found"}
	}
	return history.RepoState{Disk: disk, RunID: 2, TakenAt: time.Now(),
		Stats: `{"total_size":1000,"total_uncompressed_size":2500,"compression_ratio":2.5,"snapshots_count":3}`,
		Snapshots: `[
			{"id":"aaaaaaaa11","time":"2026-11-03T03:30:00Z","hostname":"daniel-nb","tags":["module=libvirt_vm","name=win11"],"paths":["/run/dioskuri/src/win11/home/daniel/VMs/win11.qcow2"],"summary":{"total_files_processed":4,"total_bytes_processed":107390828544}},
			{"id":"bbbbbbbb22","time":"2026-12-03T03:30:00Z","hostname":"daniel-nb","tags":["name=win11","module=libvirt_vm"],"paths":["/x"]},
			{"id":"cccccccc33","time":"2026-12-03T03:30:00Z","hostname":"server","tags":["module=files","name=server"],"paths":["/etc"]}]`}, nil
}
func (f *fakeAgent) Events(context.Context) (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader("event: log\ndata: \"x\"\n\n")), nil
}

func newTestServer(t *testing.T, f *fakeAgent, hosts ...string) http.Handler {
	t.Helper()
	s, err := NewServer(f, slog.New(slog.NewTextHandler(io.Discard, nil)), hosts)
	if err != nil {
		t.Fatal(err)
	}
	return s.Handler()
}

func get(h http.Handler, path string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
	return w
}

func post(h http.Handler, path string, form url.Values, headers map[string]string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", path, strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestDashboardStates(t *testing.T) {
	disks := []api.DiskStatus{{Name: "castor", Present: true, Device: "/dev/sda1", SizeBytes: 100, FreeBytes: 40}, {Name: "pollux"}}
	cases := map[api.State]string{
		api.Idle:    `action="/mount"`,
		api.Mounted: `name="module" value="server"`,
		api.Running: `<li class="st-running" data-step="nas">nas</li>`,
		api.Busy:    "Working",
	}
	for state, want := range cases {
		f := &fakeAgent{status: api.Status{State: state, Disks: disks, MountedDisk: "castor",
			Due:     api.Due{Disk: "pollux", Overdue: true},
			Modules: []api.Module{{Name: "server", Type: "files", Summary: "server: /etc"}},
			Run: &api.RunInfo{ID: 4, Disk: "castor", Current: "server",
				Steps: []api.Step{{Name: "server", State: "ok"}, {Name: "nas", State: "running"}, {Name: "maintenance", State: "pending"}}}}}
		w := get(newTestServer(t, f), "/")
		body := w.Body.String()
		if w.Code != 200 || !strings.Contains(body, want) || !strings.Contains(body, "is-next") {
			t.Errorf("%s: code %d, body lacks %q", state, w.Code, want)
		}
		if !strings.Contains(body, `class="meter-fill" x="0" y="0" width="60"`) {
			t.Errorf("%s: usage meter missing", state)
		}
	}
}

func TestDashboardOverdue(t *testing.T) {
	f := &fakeAgent{status: api.Status{State: api.Idle, Due: api.Due{Disk: "pollux", Overdue: true}}}
	body := get(newTestServer(t, f), "/").Body.String()
	if !strings.Contains(body, `<dd>pollux, <span class="status s-warning">due now</span></dd>`) {
		t.Errorf("due line missing: %s", body)
	}
}

func TestMountAndRun(t *testing.T) {
	f := &fakeAgent{}
	h := newTestServer(t, f)
	w := post(h, "/mount", url.Values{"disk": {"castor"}, "password": {"wrong"}}, nil)
	if w.Code != http.StatusSeeOther || !strings.Contains(w.Header().Get("Location"), "wrong+password") {
		t.Errorf("wrong password: %d %s", w.Code, w.Header().Get("Location"))
	}
	post(h, "/mount", url.Values{"disk": {"castor"}, "password": {"right"}}, nil)
	if f.mounted != "castor" {
		t.Error("not mounted")
	}
	post(h, "/run", url.Values{"module": {"server", "coolify"}}, map[string]string{"Origin": "http://evil.test", "Sec-Fetch-Site": "same-origin"})
	if f.started != nil {
		t.Error("cross-origin post accepted")
	}
	r := httptest.NewRequest("POST", "/run", strings.NewReader("module=server&module=coolify"))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("Origin", "http://"+r.Host)
	h.ServeHTTP(httptest.NewRecorder(), r)
	if strings.Join(f.started, ",") != "server,coolify" {
		t.Errorf("started = %v", f.started)
	}
}

func TestGuard(t *testing.T) {
	f := &fakeAgent{}
	h := newTestServer(t, f, "server.local.slite.org:8460")
	if w := get(h, "/"); w.Code != http.StatusMisdirectedRequest {
		t.Errorf("unknown host: %d", w.Code)
	}
	w := post(newTestServer(t, f), "/eject", nil, map[string]string{"Sec-Fetch-Site": "cross-site"})
	if w.Code != http.StatusForbidden {
		t.Errorf("cross-site: %d", w.Code)
	}
	w = post(newTestServer(t, f), "/eject", nil, map[string]string{"Origin": "null"})
	if w.Code != http.StatusForbidden {
		t.Errorf("origin null: %d", w.Code)
	}
	w = get(newTestServer(t, f), "/")
	if !strings.Contains(w.Header().Get("Content-Security-Policy"), "frame-ancestors 'none'") {
		t.Error("missing CSP")
	}
	// "no-referrer" makes browsers send "Origin: null" on the UI's own posts.
	if got := w.Header().Get("Referrer-Policy"); got != "same-origin" {
		t.Errorf("Referrer-Policy = %q", got)
	}
}

func TestRunPageLinksModuleDetails(t *testing.T) {
	body := get(newTestServer(t, &fakeAgent{}), "/runs/3").Body.String()
	if !strings.Contains(body, `<a href="/runs/3/modules/server">1 warning</a>`) || strings.Contains(body, "&lt;script") {
		t.Errorf("run page: %s", body)
	}
}

func TestModulePage(t *testing.T) {
	h := newTestServer(t, &fakeAgent{})
	w := get(h, "/runs/3/modules/server")
	body := w.Body.String()
	if w.Code != 200 || strings.Contains(body, "<script>") || !strings.Contains(body, "&lt;script&gt;") {
		t.Errorf("code %d body %s", w.Code, body)
	}
	for _, want := range []string{`href="/runs/3/warnings/server"`, `href="/calls/9"`} {
		if !strings.Contains(body, want) {
			t.Errorf("module page lacks %q", want)
		}
	}
	if w := get(h, "/runs/3/modules/nope"); w.Code != 404 {
		t.Errorf("unknown module: %d", w.Code)
	}
}

func TestGroupWarnings(t *testing.T) {
	got := groupWarnings([]string{
		"/a: lstat /a: permission denied",
		"/b: readlink /b: operation not permitted",
		"/c: readlink /c: operation not permitted",
		"no separator",
	})
	want := []warningReason{
		{Reason: "operation not permitted", Count: 2, Example: "/b: readlink /b: operation not permitted"},
		{Reason: "permission denied", Count: 1, Example: "/a: lstat /a: permission denied"},
		{Reason: "no separator", Count: 1, Example: "no separator"},
	}
	if !slices.Equal(got, want) {
		t.Errorf("got %+v", got)
	}
}

func TestWarningsList(t *testing.T) {
	w := get(newTestServer(t, &fakeAgent{}), "/runs/3/warnings/server")
	if w.Code != 200 || w.Body.String() != "<script>\n" || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/plain") {
		t.Errorf("code %d type %s body %q", w.Code, w.Header().Get("Content-Type"), w.Body.String())
	}
	if w := get(newTestServer(t, &fakeAgent{}), "/runs/3/warnings/nope"); w.Code != 404 {
		t.Errorf("unknown module: %d", w.Code)
	}
}

func TestDiskPage(t *testing.T) {
	w := get(newTestServer(t, &fakeAgent{}), "/disks/castor")
	body := w.Body.String()
	for _, want := range []string{"2.50×", "bbbbbbbb", "aaaaaaaa", "100.0 GiB", "after <a href=\"/runs/2\">run #2</a>"} {
		if !strings.Contains(body, want) {
			t.Errorf("disk page lacks %q", want)
		}
	}
	// Tags in a different order still belong to the same series.
	if n := strings.Count(body, "<summary><span class=\"mono\">daniel-nb</span>"); n != 1 {
		t.Errorf("win11 series shown %d times", n)
	}
	if w := get(newTestServer(t, &fakeAgent{}), "/disks/pollux"); w.Code != 200 || !strings.Contains(w.Body.String(), "No state recorded yet") {
		t.Errorf("missing state: %d", w.Code)
	}
}

func TestRunPageListsCallsAndServesOutput(t *testing.T) {
	h := newTestServer(t, &fakeAgent{})
	body := get(h, "/runs/3").Body.String()
	if !strings.Contains(body, `href="/calls/9"`) || strings.Contains(body, `href="/calls/9/stderr"`) || !strings.Contains(body, "s-failed\">3<") {
		t.Errorf("calls table missing")
	}
	w := get(h, "/calls/9/stderr")
	if w.Code != 200 || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/plain") || !strings.HasSuffix(w.Body.String(), "<b>err</b>") {
		t.Errorf("stderr: %d %q", w.Code, w.Body.String())
	}
	if w := get(h, "/calls/9/other"); w.Code != 404 {
		t.Errorf("unknown part: %d", w.Code)
	}
	if w := get(h, "/calls/8/stdout"); w.Code != 404 {
		t.Errorf("unknown call: %d", w.Code)
	}
}

func TestCallPage(t *testing.T) {
	h := newTestServer(t, &fakeAgent{})
	w := get(h, "/calls/9")
	body := w.Body.String()
	if w.Code != 200 {
		t.Fatalf("code %d", w.Code)
	}
	for _, want := range []string{
		"restic backup: <span class=\"status s-failed\">exit 3</span>",
		`<a href="/runs/3">Run #3</a>`,
		`<span class="j-key">data_added</span>: <span class="j-num">306907341</span> <span class="j-hint">292.7 MiB</span>`,
		`<span class="j-str">"ae1a"</span>`,
		`<pre class="out-line">plain text line</pre>`,
		"&lt;b&gt;err&lt;/b&gt;",
		`href="/calls/9/summary"`, `href="/calls/9/stdout"`, `href="/calls/9/stderr"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("call page lacks %q", want)
		}
	}
	if strings.Contains(body, "<b>err</b>") {
		t.Error("stderr not escaped")
	}
	// Key order follows restic's output.
	if strings.Index(body, ">message_type<") > strings.Index(body, ">files_new<") {
		t.Error("JSON keys reordered")
	}
	if w := get(h, "/calls/9/summary"); w.Body.String() != `{"message_type":"summary","files_new":3,"data_added":306907341,"snapshot_id":"ae1a"}` {
		t.Errorf("raw summary = %q", w.Body.String())
	}
}

func TestJSONTreeRejectsNonJSON(t *testing.T) {
	for _, in := range []string{"", "plain", "{broken", `{"a":1} trailing`, `"just a string"`} {
		if _, ok := jsonTree(in); ok {
			t.Errorf("accepted %q", in)
		}
	}
	tree, ok := jsonTree(`{"a":[1,{"b":"<x>"}],"c":null}`)
	if !ok || !strings.Contains(string(tree), "&lt;x&gt;") || !strings.Contains(string(tree), `<span class="j-count">2 items</span>`) {
		t.Errorf("tree = %s", tree)
	}
}

func TestHealth(t *testing.T) {
	f := &fakeAgent{}
	h := newTestServer(t, f)
	if w := get(h, "/health"); w.Code != http.StatusOK || w.Body.String() != "ok\n" {
		t.Fatalf("healthy: %d %q", w.Code, w.Body.String())
	}
	f.statusErr = &AgentError{Status: 500, Msg: "down"}
	if w := get(h, "/health"); w.Code != http.StatusServiceUnavailable || strings.Contains(w.Body.String(), "down") {
		t.Fatalf("agent down: %d %q", w.Code, w.Body.String())
	}
}
