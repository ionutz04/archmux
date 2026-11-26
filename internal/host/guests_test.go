// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package host

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os/user"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"archmox.dev/archmox/internal/access"
	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/auth"
	"archmox.dev/archmox/internal/config"
	"archmox.dev/archmox/internal/server"
	"archmox.dev/archmox/internal/store"
	"archmox.dev/archmox/internal/tasks"
)

type fakeGuests struct {
	mu      sync.Mutex
	running map[api.VMID]bool
	calls   []string
	netIn   int64
	fail    map[api.VMID]bool
}

func (f *fakeGuests) status(vmid api.VMID) api.GuestStatus {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.running[vmid] {
		return api.StatusRunning
	}
	return api.StatusStopped
}
func (f *fakeGuests) start(vmid api.VMID) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, fmt.Sprintf("start %d", vmid))
	if f.fail[vmid] {
		return fmt.Errorf("boom")
	}
	f.running[vmid] = true
	return nil
}
func (f *fakeGuests) shutdown(vmid api.VMID, to time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, fmt.Sprintf("stop %d %s", vmid, to))
	f.running[vmid] = false
	return nil
}

type fakeVMs struct{ *fakeGuests }

func (f fakeVMs) Status(_ context.Context, id api.VMID) (api.VMStatus, error) {
	f.mu.Lock()
	if id == 9000 {
		f.netIn += 1000
	}
	n := f.netIn
	f.mu.Unlock()
	return api.VMStatus{VMID: id, Status: f.status(id), CPU: 0.25, CPUs: 2, Mem: 100, MaxMem: 200, NetIn: n, NetOut: 5, DiskRead: n, DiskWrite: 7}, nil
}
func (f fakeVMs) Start(_ context.Context, id api.VMID) error { return f.start(id) }
func (f fakeVMs) Shutdown(_ context.Context, id api.VMID, to time.Duration, _ bool) error {
	return f.shutdown(id, to)
}

type fakeCTs struct{ *fakeGuests }

func (f fakeCTs) Status(_ context.Context, id api.VMID) (api.CTStatus, error) {
	return api.CTStatus{VMID: id, Status: f.status(id), CPU: 0.5, CPUs: 1, Mem: 10, MaxMem: 20, NetIn: 1}, nil
}
func (f fakeCTs) Start(_ context.Context, id api.VMID) error { return f.start(id) }
func (f fakeCTs) Shutdown(_ context.Context, id api.VMID, to time.Duration, _ bool) error {
	return f.shutdown(id, to)
}

type fakeStor struct{}

func (fakeStor) NodeStatus(context.Context) ([]api.StorageStatus, error) {
	return []api.StorageStatus{{Storage: "amxtest-s", Active: true, Enabled: true, Total: 1000, Used: 400, Avail: 600}}, nil
}

type testLog struct {
	mu    sync.Mutex
	lines []string
}

func (l *testLog) Printf(f string, a ...any) {
	l.mu.Lock()
	l.lines = append(l.lines, fmt.Sprintf(f, a...))
	l.mu.Unlock()
}

func putJSON(t *testing.T, st store.Store, key string, v any) {
	t.Helper()
	b, _ := json.Marshal(v)
	if _, err := st.Put(context.Background(), key, b, store.AnyRevision); err != nil {
		t.Fatal(err)
	}
}

type hostEnv struct {
	m   *Module
	st  store.Store
	srv *server.Server
	fg  *fakeGuests
	tm  tasks.Manager
}

func newHostEnv(t *testing.T) *hostEnv {
	t.Helper()
	cfg := config.Defaults()
	cfg.Node.Name = "n1"
	cfg.Paths.StateDir = t.TempDir()
	st := store.NewMemory()
	tm, err := tasks.Open(tasks.Options{Dir: t.TempDir(), Node: "n1", Store: st, Log: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { tm.Close(context.Background()) })
	m := NewModule()
	m.NoLoop = true
	m.FS = ProcFS{Root: writeTree(t, procTree(t, 1, 1, 1, 1))}
	fg := &fakeGuests{running: map[api.VMID]bool{}, fail: map[api.VMID]bool{}}
	m.SetGuests(fakeVMs{fg}, fakeCTs{fg}, fakeStor{})
	var sleeps []time.Duration
	m.sleep = func(_ context.Context, d time.Duration) { sleeps = append(sleeps, d) }
	_ = sleeps
	acc := access.NewModule()
	srv := server.New(&server.Deps{Config: cfg, Node: "n1", Store: st, Tasks: tm, RBAC: acc, Log: slog.New(slog.DiscardHandler)}, acc, m)
	if err := srv.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	return &hostEnv{m: m, st: st, srv: srv, fg: fg, tm: tm}
}

func (e *hostEnv) do(method, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "/api/v1"+path, strings.NewReader(body))
	req = req.WithContext(server.WithConnInfo(req.Context(), auth.ConnInfo{PeerUID: 0}))
	rec := httptest.NewRecorder()
	e.srv.Handler().ServeHTTP(rec, req)
	return rec
}

func (e *hostEnv) seedGuests(t *testing.T) {
	putJSON(t, e.st, store.KeyVM(9000), map[string]any{"vmid": 9000, "name": "amxtest-a", "node": "n1", "boot": map[string]any{"onboot": true, "startup": map[string]any{"order": 2, "up": 5}}})
	putJSON(t, e.st, store.KeyVM(9001), map[string]any{"vmid": 9001, "name": "amxtest-first", "node": "n1", "boot": map[string]any{"onboot": true, "startup": map[string]any{"order": 1, "down": 30}}})
	putJSON(t, e.st, store.KeyVM(9002), map[string]any{"vmid": 9002, "name": "amxtest-noboot", "node": "n1", "boot": map[string]any{"onboot": false}})
	putJSON(t, e.st, store.KeyVM(9003), map[string]any{"vmid": 9003, "name": "amxtest-adopted", "node": "n1", "boot": map[string]any{"onboot": true}, "libvirt": map[string]any{"adopted": true}})
	putJSON(t, e.st, store.KeyVM(9004), map[string]any{"vmid": 9004, "name": "amxtest-tpl", "node": "n1", "template": true, "boot": map[string]any{"onboot": true}})
	putJSON(t, e.st, store.KeyVM(9005), map[string]any{"vmid": 9005, "name": "amxtest-other-node", "node": "n2", "boot": map[string]any{"onboot": true}})
	putJSON(t, e.st, store.KeyCT(9100), map[string]any{"vmid": 9100, "hostname": "amxtest-ct", "node": "n1", "onboot": true})
}

func TestStartAllOrderOnbootAndAdopted(t *testing.T) {
	e := newHostEnv(t)
	e.seedGuests(t)
	e.fg.running[9100] = true // already running: skipped
	var sleeps []time.Duration
	e.m.sleep = func(_ context.Context, d time.Duration) { sleeps = append(sleeps, d) }
	log := &testLog{}
	if err := e.m.StartAll(context.Background(), log, true, nil); err != nil {
		t.Fatal(err)
	}
	if want := []string{"start 9001", "start 9000"}; !reflect.DeepEqual(e.fg.calls, want) {
		t.Fatalf("calls %v want %v\n%s", e.fg.calls, want, strings.Join(log.lines, "\n"))
	}
	// 9000 has up=5 but is the last started guest in the list (9100 is unordered and last)
	if len(sleeps) != 1 || sleeps[0] != 5*time.Second {
		t.Fatalf("sleeps %v", sleeps)
	}
	if !strings.Contains(strings.Join(log.lines, "\n"), "adopted") {
		t.Fatalf("adopted skip not logged:\n%s", strings.Join(log.lines, "\n"))
	}
	for _, c := range e.fg.calls {
		if c == "start 9003" || c == "start 9004" || c == "start 9005" || c == "start 9002" {
			t.Fatalf("started %s", c)
		}
	}

	// onboot=false takes everything but still never adopted guests or templates
	e2 := newHostEnv(t)
	e2.seedGuests(t)
	if err := e2.m.StartAll(context.Background(), &testLog{}, false, nil); err != nil {
		t.Fatal(err)
	}
	if want := []string{"start 9001", "start 9000", "start 9002", "start 9100"}; !reflect.DeepEqual(e2.fg.calls, want) {
		t.Fatalf("onboot=false calls %v want %v", e2.fg.calls, want)
	}

	// explicit list: exactly those
	e3 := newHostEnv(t)
	e3.seedGuests(t)
	if err := e3.m.StartAll(context.Background(), &testLog{}, true, map[api.VMID]bool{9002: true, 9100: true}); err != nil {
		t.Fatal(err)
	}
	if want := []string{"start 9002", "start 9100"}; !reflect.DeepEqual(e3.fg.calls, want) {
		t.Fatalf("explicit calls %v", e3.fg.calls)
	}
}

func TestStartAllContinuesAfterFailure(t *testing.T) {
	e := newHostEnv(t)
	e.seedGuests(t)
	e.fg.fail[9001] = true
	err := e.m.StartAll(context.Background(), &testLog{}, true, nil)
	if err == nil || !strings.Contains(err.Error(), "9001") {
		t.Fatalf("err %v", err)
	}
	if !e.fg.running[9000] || !e.fg.running[9100] {
		t.Fatal("other guests not started")
	}
}

func TestStopAllReverseOrder(t *testing.T) {
	e := newHostEnv(t)
	e.seedGuests(t)
	for _, id := range []api.VMID{9000, 9001, 9003, 9100} {
		e.fg.running[id] = true
	}
	if err := e.m.StopAll(context.Background(), &testLog{}); err != nil {
		t.Fatal(err)
	}
	// reverse order: unordered CT 9100 first, then order 2 (9000), then order 1 (9001); adopted 9003 untouched
	want := []string{"stop 9100 3m0s", "stop 9000 3m0s", "stop 9001 30s"}
	if !reflect.DeepEqual(e.fg.calls, want) {
		t.Fatalf("calls %v want %v", e.fg.calls, want)
	}
	if !e.fg.running[9003] {
		t.Fatal("adopted guest was stopped")
	}
}

func TestStartAllStopAllAPI(t *testing.T) {
	e := newHostEnv(t)
	e.seedGuests(t)
	for _, c := range []struct{ path, body string }{
		{"/nodes/n1/startall", `{"onboot":true}`},
		{"/nodes/n1/stopall", ``},
	} {
		rec := e.do("POST", c.path, c.body)
		if rec.Code != 202 {
			t.Fatalf("%s: %d %s", c.path, rec.Code, rec.Body)
		}
		var ref api.TaskRef
		_ = json.Unmarshal(rec.Body.Bytes(), &ref)
		if tk, err := e.tm.Wait(context.Background(), ref.UPID); err != nil || tk.Status != api.TaskOK {
			t.Fatalf("%s task %+v %v", c.path, tk, err)
		}
	}
	if rec := e.do("POST", "/nodes/n1/startall", `{"vms":[5]}`); rec.Code != 422 {
		t.Fatalf("bad vmid: %d", rec.Code)
	}
}

func TestGuestAndStorageRRD(t *testing.T) {
	e := newHostEnv(t)
	e.seedGuests(t)
	putJSON(t, e.st, store.KeyStorage("amxtest-s"), map[string]any{"id": "amxtest-s"})
	e.fg.running[9000] = true
	e.fg.running[9100] = true
	t0 := time.Now().Truncate(10 * time.Second)
	e.m.SampleGuests(context.Background(), t0)                     // primes counters; storage sampled
	e.m.SampleGuests(context.Background(), t0.Add(10*time.Second)) // first guest rows
	rec := e.do("GET", "/nodes/n1/qemu/9000/rrddata?timeframe=hour", "")
	var rows []map[string]float64
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &rows) != nil || len(rows) != 1 {
		t.Fatalf("vm rrd: %d %s", rec.Code, rec.Body)
	}
	r := rows[0]
	if r["cpu"] != 0.25 || r["maxcpu"] != 2 || r["mem"] != 100 || r["netin"] != 100 || r["diskread"] != 100 || r["diskwrite"] != 0 || r["netout"] != 0 {
		t.Fatalf("vm row %v", r)
	}
	rec = e.do("GET", "/nodes/n1/lxc/9100/rrddata?timeframe=hour", "")
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &rows) != nil || len(rows) != 1 || rows[0]["cpu"] != 0.5 {
		t.Fatalf("ct rrd: %d %s", rec.Code, rec.Body)
	}
	rec = e.do("GET", "/nodes/n1/storage/amxtest-s/rrddata?timeframe=hour", "")
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &rows) != nil || len(rows) == 0 || rows[0]["used"] != 400 || rows[0]["total"] != 1000 {
		t.Fatalf("storage rrd: %d %s", rec.Code, rec.Body)
	}
	// stopped guest: known but empty; unknown guest / other-node guest: 404; bad timeframe: 422
	if rec := e.do("GET", "/nodes/n1/qemu/9001/rrddata?timeframe=hour", ""); rec.Code != 200 || rec.Body.String() != "[]\n" {
		t.Fatalf("stopped guest: %d %s", rec.Code, rec.Body)
	}
	if rec := e.do("GET", "/nodes/n1/qemu/9199/rrddata?timeframe=hour", ""); rec.Code != 404 {
		t.Fatalf("unknown guest: %d", rec.Code)
	}
	if rec := e.do("GET", "/nodes/n1/qemu/9005/rrddata?timeframe=hour", ""); rec.Code != 404 {
		t.Fatalf("guest of another node: %d", rec.Code)
	}
	if rec := e.do("GET", "/nodes/n1/storage/nope/rrddata?timeframe=hour", ""); rec.Code != 404 {
		t.Fatalf("unknown storage: %d", rec.Code)
	}
	if rec := e.do("GET", "/nodes/n1/qemu/9000/rrddata?timeframe=x", ""); rec.Code != 422 {
		t.Fatalf("bad timeframe: %d", rec.Code)
	}
	// persistence
	e.m.save()
	l := LoadRRDSet(e.m.guestRRDPath())
	if !l.Has("qemu/9000") || !l.Has("storage/amxtest-s") {
		t.Fatal("guest archives not persisted")
	}
}

func TestShellUserRules(t *testing.T) {
	m := NewModule()
	m.LookupUser = func(n string) (*user.User, error) {
		switch n {
		case "alice":
			return &user.User{Uid: "1000", Username: "alice"}, nil
		case "root":
			return &user.User{Uid: "0", Username: "root"}, nil
		}
		return nil, fmt.Errorf("no such user")
	}
	ok := func(p auth.Principal, want string) {
		t.Helper()
		got, err := m.shellUser(p)
		if err != nil || got != want {
			t.Fatalf("%+v: %q %v want %q", p, got, err, want)
		}
	}
	bad := func(p auth.Principal) {
		t.Helper()
		if got, err := m.shellUser(p); err == nil {
			t.Fatalf("%+v: shell as %q allowed", p, got)
		}
	}
	ok(auth.Principal{UserID: "root@pam"}, "root")
	ok(auth.Principal{UserID: "alice@pam"}, "alice")
	bad(auth.Principal{UserID: "root@pam", TokenID: "t1"})
	bad(auth.Principal{UserID: "alice@pam", TokenID: "t1"})
	bad(auth.Principal{UserID: "ionutz.jr@gmail.com@tailscale"})
	bad(auth.Principal{UserID: "bob@pam"})
	bad(auth.Principal{UserID: "alice@pve"})
	// a local-realm user named like a pam user must not get a shell
	bad(auth.Principal{UserID: "alice@archmox"})
}

func TestHostShellWebSocket(t *testing.T) {
	e := newHostEnv(t)
	e.m.ShellArgv = func(u string) []string {
		return []string{"/bin/sh", "-c", "echo shell-for-" + u + "; read x; echo got-$x"}
	}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r = r.WithContext(server.WithConnInfo(r.Context(), auth.ConnInfo{PeerUID: 0}))
		e.srv.Handler().ServeHTTP(w, r)
	}))
	defer ts.Close()

	post := func() (ticket, wsPath string) {
		resp, err := http.Post(ts.URL+"/api/v1/nodes/n1/termproxy", "application/json", nil)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		var tk struct {
			Ticket string `json:"ticket"`
			WSPath string `json:"ws_path"`
			User   string `json:"user"`
		}
		if resp.StatusCode != 200 || json.Unmarshal(b, &tk) != nil || tk.Ticket == "" || tk.User != "root@pam" {
			t.Fatalf("ticket: %d %s", resp.StatusCode, b)
		}
		return tk.Ticket, tk.WSPath
	}
	ticket, wsPath := post()
	if wsPath != "/api/v1/nodes/n1/termproxy/ws" {
		t.Fatalf("ws_path %q", wsPath)
	}
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + wsPath + "?vncticket="

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	// bogus ticket
	if _, resp, err := websocket.Dial(ctx, wsURL+"SHELL:nope", nil); err == nil || resp == nil || resp.StatusCode != 403 {
		t.Fatalf("bogus ticket accepted: %v %v", resp, err)
	}
	c, _, err := websocket.Dial(ctx, wsURL+ticket, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseNow()
	if err := c.Write(ctx, websocket.MessageText, []byte(`{"type":"resize","cols":100,"rows":30}`)); err != nil {
		t.Fatal(err)
	}
	if err := c.Write(ctx, websocket.MessageBinary, []byte("hello\n")); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	for !strings.Contains(out.String(), "got-hello") {
		_, b, err := c.Read(ctx)
		if err != nil {
			t.Fatalf("read: %v (got %q)", err, out.String())
		}
		out.Write(b)
	}
	if !strings.Contains(out.String(), "shell-for-root") {
		t.Fatalf("output %q", out.String())
	}
	// the ticket is one-time
	if _, resp, err := websocket.Dial(ctx, wsURL+ticket, nil); err == nil || resp == nil || resp.StatusCode != 403 {
		t.Fatalf("ticket reused: %v %v", resp, err)
	}
	// Behind the proxy the daemon's Host is "archmoxd" while a browser's
	// Origin is the serve URL (here with a non-default port). Origin is
	// checked by the authenticator, so the upgrade itself must not refuse
	// the mismatch.
	ticket, _ = post()
	c2, _, err := websocket.Dial(ctx, wsURL+ticket, &websocket.DialOptions{HTTPHeader: http.Header{"Origin": {"https://omarchyhq.tailf118d9.ts.net:8006"}}})
	if err != nil {
		t.Fatalf("browser origin refused by the upgrade: %v", err)
	}
	c2.Close(websocket.StatusNormalClosure, "")
}

func (l *testLog) Progress(float64) {}
