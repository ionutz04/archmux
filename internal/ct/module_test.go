// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package ct

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/apply"
	"archmox.dev/archmox/internal/auth"
	"archmox.dev/archmox/internal/config"
	"archmox.dev/archmox/internal/events"
	"archmox.dev/archmox/internal/network"
	"archmox.dev/archmox/internal/server"
	"archmox.dev/archmox/internal/store"
	"archmox.dev/archmox/internal/tasks"
)

// ---------------------------------------------------------------- fakes

type fakeRunner struct {
	mu     sync.Mutex
	states map[string]string
	calls  []string
}

func argAfter(args []string, flag string) string {
	for i, a := range args {
		if a == flag && i+1 < len(args) {
			return args[i+1]
		}
	}
	return ""
}

func (f *fakeRunner) Run(ctx context.Context, stdin io.Reader, stdout, stderr io.Writer, name string, args ...string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, name+" "+strings.Join(args, " "))
	id := argAfter(args, "-n")
	switch name {
	case "lxc-info":
		st := f.states[id]
		if st == "" {
			st = "STOPPED"
		}
		fmt.Fprintf(stdout, "State: %s\n", st)
		if st != "STOPPED" {
			fmt.Fprintf(stdout, "PID: %d\nIP: 10.0.0.5\n", os.Getpid())
		}
	case "lxc-stop":
		f.states[id] = "STOPPED"
	case "lxc-freeze":
		f.states[id] = "FROZEN"
	case "lxc-unfreeze":
		f.states[id] = "RUNNING"
	case "tar":
		dir := argAfter(args, "-C")
		files := map[string]string{
			"etc/os-release": "ID=debian\n", "etc/network/interfaces": "auto lo\n", "usr/sbin/ifup": "",
			"etc/shadow": shadowFile, "etc/hosts": "127.0.0.1 localhost\n",
		}
		for p, c := range files {
			os.MkdirAll(filepath.Join(dir, filepath.Dir(p)), 0o755)
			if err := os.WriteFile(filepath.Join(dir, p), []byte(c), 0o644); err != nil {
				return err
			}
		}
	case "openssl":
		io.WriteString(stdout, "$6$fake$hash\n")
	}
	return nil
}

func (f *fakeRunner) RunUserns(ctx context.Context, im idMap, uio UsernsIO, name string, args ...string) error {
	f.mu.Lock()
	f.calls = append(f.calls, fmt.Sprintf("userns %d:%d %s %s", im.UIDBase, im.GIDBase, name, strings.Join(args, " ")))
	f.mu.Unlock()
	// The command reaches uio.Files as /proc/self/fd/N; the fake uses paths.
	mapped := make([]string, len(args))
	for i, a := range args {
		mapped[i] = a
		for j, file := range uio.Files {
			if a == usernsFD(j) {
				mapped[i] = file.Name()
			}
		}
	}
	return f.Run(ctx, uio.Stdin, uio.Stdout, uio.Stderr, name, mapped...)
}

func (f *fakeRunner) state(id string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.states[id]
}

func (f *fakeRunner) called(prefix string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.calls {
		if strings.HasPrefix(c, prefix) {
			return true
		}
	}
	return false
}

type fakeUnits struct{ r *fakeRunner }

func (u fakeUnits) Start(ctx context.Context, vmid api.VMID) error {
	u.r.mu.Lock()
	defer u.r.mu.Unlock()
	u.r.states[vmid.String()] = "RUNNING"
	return nil
}

func (u fakeUnits) ActiveState(ctx context.Context, vmid api.VMID) (string, error) {
	if u.r.state(vmid.String()) == "RUNNING" {
		return "active", nil
	}
	return "inactive", nil
}

type fakeResolver struct{}

func (fakeResolver) Resolve(ctx context.Context, id string) (network.Attachment, error) {
	if id == "missing" {
		return network.Attachment{}, api.NotFound("network %s not found", id)
	}
	return network.Attachment{Kind: "bridge", Bridge: "br-" + id}, nil
}
func (fakeResolver) FindByBridge(context.Context, string) (string, bool, error) {
	return "", false, nil
}
func (fakeResolver) FindByLibvirtNetwork(context.Context, string) (string, bool, error) {
	return "", false, nil
}
func (fakeResolver) RegisterLibvirt(context.Context, string, string) (api.NetworkConfig, error) {
	return api.NetworkConfig{}, nil
}

type rootAuthn struct{}

func (rootAuthn) Authenticate(ctx context.Context, r *http.Request, c auth.ConnInfo) (auth.Principal, error) {
	return auth.Principal{UserID: "root@pam", Method: auth.MethodPeerCred}, nil
}

type allowAll struct{}

func (allowAll) Check(context.Context, auth.Principal, string, []auth.Priv, bool) error { return nil }
func (allowAll) Privileges(context.Context, auth.Principal, string) ([]auth.Priv, error) {
	return auth.AllPrivs, nil
}
func (allowAll) Permissions(context.Context, auth.Principal) (map[string][]auth.Priv, error) {
	return nil, nil
}

// ---------------------------------------------------------------- harness

type harness struct {
	t      *testing.T
	m      *Module
	srv    *server.Server
	st     store.Store
	tm     tasks.Manager
	runner *fakeRunner
	stor   *fakeStorage
	dir    string
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	dir := t.TempDir()
	st := store.NewMemory()
	tm, err := tasks.Open(tasks.Options{Dir: filepath.Join(dir, "tasks"), Node: "n1", Store: st})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { tm.Close(context.Background()) })
	runner := &fakeRunner{states: map[string]string{}}
	stor := &fakeStorage{Base: filepath.Join(dir, "storage")}
	os.WriteFile(filepath.Join(dir, "subuid"), []byte("ionutz:100000:65536\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "subgid"), []byte("ionutz:100000:65536\n"), 0o644)
	m := NewModule(stor, fakeResolver{}, nil).WithOptions(Options{
		Runner: runner, Units: fakeUnits{runner}, LXCPath: filepath.Join(dir, "lxc"),
		SubUID: filepath.Join(dir, "subuid"), SubGID: filepath.Join(dir, "subgid"),
	})
	cfg := config.Defaults()
	cfg.LXC.TemplateIndex = ""
	deps := &server.Deps{Config: cfg, Node: "n1", Store: st, Tasks: tm, Events: events.NewBus(), RBAC: allowAll{}, Apply: apply.NewRegistry()}
	srv := server.New(deps, rootAuthn{}, m)
	if err := srv.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	tmpl, _, _ := stor.Path(context.Background(), "local:vztmpl/debian-13-default_amd64.tar.xz")
	os.MkdirAll(filepath.Dir(tmpl), 0o755)
	os.WriteFile(tmpl, []byte("fake"), 0o644)
	return &harness{t: t, m: m, srv: srv, st: st, tm: tm, runner: runner, stor: stor, dir: dir}
}

// do sends a request and decodes the response into out (if non-nil).
func (h *harness) do(method, path string, body any, out any) int {
	h.t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, "/api/v1"+path, rd)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req = req.WithContext(server.WithConnInfo(req.Context(), auth.ConnInfo{PeerUID: 0}))
	rec := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(rec, req)
	if out != nil && rec.Code < 300 {
		if err := json.Unmarshal(rec.Body.Bytes(), out); err != nil {
			h.t.Fatalf("%s %s: decode %q: %v", method, path, rec.Body, err)
		}
	}
	if rec.Code >= 300 {
		h.t.Logf("%s %s -> %d %s", method, path, rec.Code, strings.TrimSpace(rec.Body.String()))
	}
	return rec.Code
}

// task runs a request that returns 202 and waits for the task.
func (h *harness) task(method, path string, body any) api.Task {
	h.t.Helper()
	var ref api.TaskRef
	if code := h.do(method, path, body, &ref); code != http.StatusAccepted {
		h.t.Fatalf("%s %s: status %d", method, path, code)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	t, err := h.tm.Wait(ctx, ref.UPID)
	if err != nil {
		h.t.Fatal(err)
	}
	if t.Status != api.TaskOK {
		lines, _, _ := h.tm.Log(ctx, ref.UPID, 0, 0)
		h.t.Fatalf("%s %s: task %s %s\n%v", method, path, t.Status, t.ExitStatus, lines)
	}
	return t
}

func (h *harness) config(vmid int) api.CTConfig {
	var c api.CTConfig
	if code := h.do("GET", fmt.Sprintf("/nodes/n1/lxc/%d/config", vmid), nil, &c); code != 200 {
		h.t.Fatalf("get config %d: %d", vmid, code)
	}
	return c
}

func (h *harness) rootfs(c api.CTConfig) string {
	p, _, err := h.stor.Path(context.Background(), c.RootFS.Volume)
	if err != nil {
		h.t.Fatal(err)
	}
	return p
}

func readFile(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// ---------------------------------------------------------------- tests

func TestContainerLifecycle(t *testing.T) {
	h := newHarness(t)
	create := map[string]any{
		"vmid": 9101, "hostname": "amxtest-9101", "ostemplate": "local:vztmpl/debian-13-default_amd64.tar.xz",
		"rootfs":   map[string]any{"volume": "local:1"},
		"nets":     map[string]any{"net0": map[string]any{"network": "amxtest0", "ip": "dhcp"}},
		"password": "secret", "ssh_public_keys": "ssh-ed25519 AAAA k",
		"memory": 256,
	}
	h.task("POST", "/nodes/n1/lxc", create)
	c := h.config(9101)
	if !c.Unprivileged || c.OSType != "debian" || c.Lock != "" || c.Node != "n1" || c.SwapMiB != 512 || c.MemoryMiB != 256 {
		t.Fatalf("config %+v", c)
	}
	if c.RootFS.Volume != "local:9101/subvol-9101-disk-0" || c.RootFS.SizeB != 1<<30 {
		t.Fatalf("rootfs %+v", c.RootFS)
	}
	mac := c.Nets["net0"].MAC
	if !macRe.MatchString(mac) || c.Nets["net0"].Name != "eth0" {
		t.Fatalf("net0 %+v", c.Nets["net0"])
	}
	// Creating the same VMID again conflicts.
	if code := h.do("POST", "/nodes/n1/lxc", create, nil); code != http.StatusConflict {
		t.Fatalf("duplicate create: %d", code)
	}

	lxcConf := readFile(t, filepath.Join(h.dir, "lxc", "9101", "config"))
	for _, want := range []string{"lxc.idmap = u 0 196608 65536", "lxc.net.0.link = br-amxtest0", "lxc.net.0.hwaddr = " + mac,
		"lxc.cgroup2.memory.max = 268435456", "lxc.rootfs.path = dir:" + h.rootfs(c)} {
		if !strings.Contains(lxcConf, want) {
			t.Errorf("lxc config lacks %q:\n%s", want, lxcConf)
		}
	}
	if s := readFile(t, filepath.Join(h.dir, "subuid")); !strings.Contains(s, "root:196608:65536") {
		t.Fatalf("subuid: %q", s)
	}
	root := h.rootfs(c)
	if readFile(t, filepath.Join(root, "etc/hostname")) != "amxtest-9101\n" ||
		!strings.HasPrefix(readFile(t, filepath.Join(root, "etc/shadow")), "root:$6$fake$hash:") ||
		!strings.Contains(readFile(t, filepath.Join(root, "etc/network/interfaces")), "iface eth0 inet dhcp") ||
		readFile(t, filepath.Join(root, "root/.ssh/authorized_keys")) != "ssh-ed25519 AAAA k\n" {
		t.Fatal("rootfs setup incomplete")
	}
	// The daemon opens the tarball (the namespace's root can't reach root-only
	// storage paths) and tar reads it from stdin with the decompressor named.
	if !h.runner.called("userns 196608:196608 tar xpf - --xz -C /proc/self/fd/3") {
		t.Fatal("template not extracted in a user namespace from stdin")
	}
	// The test dirs are 0700 (t.TempDir): the container's root gets an ACL.
	if !h.runner.called("setfacl -m u:196608:x ") {
		t.Fatal("no traverse ACL for the container's root")
	}

	// Start; status shows running.
	h.task("POST", "/nodes/n1/lxc/9101/status/start", nil)
	var st api.CTStatus
	h.do("GET", "/nodes/n1/lxc/9101/status/current", nil, &st)
	if st.Status != api.StatusRunning || st.MaxMem != 256<<20 || len(st.IPs) != 1 {
		t.Fatalf("status %+v", st)
	}
	var list []api.CTStatus
	h.do("GET", "/nodes/n1/lxc", nil, &list)
	if len(list) != 1 || list[0].VMID != 9101 {
		t.Fatalf("list %+v", list)
	}

	// Running: memory applies live, hostname becomes pending.
	var upd ConfigUpdate
	if code := h.do("PUT", "/nodes/n1/lxc/9101/config", map[string]any{"memory": 1024, "hostname": "renamed"}, &upd); code != 200 {
		t.Fatal(code)
	}
	if !upd.Changed || strings.Join(upd.AppliedLive, ",") != "memory" || strings.Join(upd.Pending, ",") != "hostname" {
		t.Fatalf("update %+v", upd)
	}
	if !h.runner.called("lxc-cgroup -n 9101 -P " + filepath.Join(h.dir, "lxc") + " memory.max 1073741824") {
		t.Fatal("memory not applied to the cgroup")
	}
	if c := h.config(9101); c.MemoryMiB != 1024 || c.Hostname != "amxtest-9101" {
		t.Fatalf("live config %+v", c)
	}
	var pend []api.PendingChange
	h.do("GET", "/nodes/n1/lxc/9101/pending", nil, &pend)
	found := false
	for _, p := range pend {
		if p.Key == "hostname" && string(p.Pending) == `"renamed"` {
			found = true
		}
	}
	if !found {
		t.Fatalf("pending %+v", pend)
	}
	// Same body again: no change.
	upd = ConfigUpdate{}
	h.do("PUT", "/nodes/n1/lxc/9101/config", map[string]any{"memory": 1024, "hostname": "renamed"}, &upd)
	if upd.Changed {
		t.Fatalf("second identical PUT changed: %+v", upd)
	}
	// Digest mismatch.
	if code := h.do("PUT", "/nodes/n1/lxc/9101/config", map[string]any{"memory": 512, "digest": "deadbeef"}, nil); code != http.StatusConflict {
		t.Fatalf("digest mismatch: %d", code)
	}
	if code := h.do("PUT", "/nodes/n1/lxc/9101/config", map[string]any{"unprivileged": false}, nil); code != http.StatusUnprocessableEntity {
		t.Fatalf("immutable key: %d", code)
	}

	// Snapshot while running (freeze/unfreeze around it).
	h.task("POST", "/nodes/n1/lxc/9101/snapshot", map[string]any{"name": "s1", "description": "before"})
	if !h.runner.called("lxc-freeze") || h.runner.state("9101") != "RUNNING" {
		t.Fatal("snapshot did not freeze/unfreeze")
	}
	var snaps []api.Snapshot
	h.do("GET", "/nodes/n1/lxc/9101/snapshot", nil, &snaps)
	if len(snaps) != 2 || snaps[0].Name != "s1" || !snaps[1].Current || snaps[1].Parent != "s1" {
		t.Fatalf("snapshots %+v", snaps)
	}
	os.WriteFile(filepath.Join(root, "after-snapshot"), []byte("x"), 0o644)

	// Restart applies the pending hostname.
	h.task("POST", "/nodes/n1/lxc/9101/status/reboot", nil)
	if c := h.config(9101); c.Hostname != "renamed" {
		t.Fatalf("pending not applied: %+v", c)
	}
	if readFile(t, filepath.Join(root, "etc/hostname")) != "renamed\n" {
		t.Fatal("hostname not rewritten on start")
	}
	if _, err := h.st.Get(context.Background(), store.KeyCTPending(9101)); err == nil {
		t.Fatal("pending not cleared")
	}

	// Rollback restores the files and the config at snapshot time.
	h.task("POST", "/nodes/n1/lxc/9101/snapshot/s1/rollback", nil)
	if c := h.config(9101); c.Hostname != "amxtest-9101" || c.Lock != "" {
		t.Fatalf("rollback config %+v", c)
	}
	if _, err := os.Stat(filepath.Join(root, "after-snapshot")); !os.IsNotExist(err) {
		t.Fatal("rollback did not restore the rootfs")
	}
	if h.runner.state("9101") != "STOPPED" {
		t.Fatal("rollback must stop the CT")
	}

	// Template + linked clone.
	h.task("POST", "/nodes/n1/lxc/9101/template", nil)
	if code := h.do("POST", "/nodes/n1/lxc/9101/status/start", nil, nil); code != http.StatusBadRequest {
		t.Fatalf("starting a template: %d", code)
	}
	h.task("POST", "/nodes/n1/lxc/9101/clone", map[string]any{"newid": 9102, "name": "amxtest-9102"})
	c2 := h.config(9102)
	if c2.Hostname != "amxtest-9102" || c2.Template || c2.Nets["net0"].MAC == mac || c2.RootFS.Volume != "local:9102/subvol-9102-disk-0" {
		t.Fatalf("clone %+v", c2)
	}
	if readFile(t, filepath.Join(h.rootfs(c2), "etc/hostname")) != "amxtest-9102\n" {
		t.Fatal("clone rootfs not set up")
	}

	// Delete: refused while running, then frees everything.
	h.task("POST", "/nodes/n1/lxc/9102/status/start", nil)
	if code := h.do("DELETE", "/nodes/n1/lxc/9102", nil, nil); code != http.StatusConflict {
		t.Fatalf("delete running: %d", code)
	}
	h.task("DELETE", "/nodes/n1/lxc/9102?force=1", nil)
	h.task("DELETE", "/nodes/n1/lxc/9101", nil)
	for _, id := range []int{9101, 9102} {
		if code := h.do("GET", fmt.Sprintf("/nodes/n1/lxc/%d/config", id), nil, nil); code != http.StatusNotFound {
			t.Fatalf("CT %d still present: %d", id, code)
		}
		if _, err := h.st.Get(context.Background(), store.KeyVMIDIndex(id)); err == nil {
			t.Fatalf("VMID %d still reserved", id)
		}
		if _, err := os.Stat(filepath.Join(h.dir, "lxc", fmt.Sprint(id))); !os.IsNotExist(err) {
			t.Fatalf("lxc dir of %d left behind", id)
		}
	}
	if _, err := os.Stat(root); !os.IsNotExist(err) {
		t.Fatal("rootfs volume not freed")
	}
	if snaps, _ := h.st.List(context.Background(), "/guests/lxc/9101/"); len(snaps) != 0 {
		t.Fatalf("store keys left: %v", snaps)
	}
}

func TestCreateValidation(t *testing.T) {
	h := newHarness(t)
	base := func() map[string]any {
		return map[string]any{"vmid": 9110, "ostemplate": "local:vztmpl/debian-13-default_amd64.tar.xz", "rootfs": map[string]any{"volume": "local:1"}}
	}
	cases := map[string]func(map[string]any){
		"no template":   func(b map[string]any) { delete(b, "ostemplate") },
		"bad rootfs":    func(b map[string]any) { b["rootfs"] = map[string]any{"volume": "local:9110/x"} },
		"unknown field": func(b map[string]any) { b["bogus"] = 1 },
		"bad network":   func(b map[string]any) { b["nets"] = map[string]any{"net0": map[string]any{"network": "missing"}} },
		"bad template":  func(b map[string]any) { b["ostemplate"] = "local:vztmpl/nope.tar.xz" },
		"bad hostname":  func(b map[string]any) { b["hostname"] = "bad_name" },
	}
	for name, mod := range cases {
		b := base()
		mod(b)
		if code := h.do("POST", "/nodes/n1/lxc", b, nil); code < 400 {
			t.Errorf("%s: accepted (%d)", name, code)
		}
	}
	// Nothing was reserved by the failed attempts.
	if _, err := h.st.Get(context.Background(), store.KeyVMIDIndex(9110)); err == nil {
		t.Fatal("VMID reserved by a failed create")
	}
	// Explicit privileged container as root, VMID auto-allocated.
	b := base()
	delete(b, "vmid")
	b["unprivileged"] = false
	h.task("POST", "/nodes/n1/lxc", b)
	c := h.config(100)
	if c.Unprivileged || c.Hostname != "CT100" {
		t.Fatalf("%+v", c)
	}
	if strings.Contains(readFile(t, filepath.Join(h.dir, "lxc", "100", "config")), "lxc.idmap") {
		t.Fatal("privileged CT has an idmap")
	}
	if !h.runner.called("tar xpf") {
		t.Fatal("privileged extraction should run tar directly")
	}
}

func TestSnapshotNotSupported(t *testing.T) {
	h := newHarness(t)
	h.stor.NoSnap = true
	h.task("POST", "/nodes/n1/lxc", map[string]any{"vmid": 9120, "ostemplate": "local:vztmpl/debian-13-default_amd64.tar.xz", "rootfs": map[string]any{"volume": "local:1"}})
	if code := h.do("POST", "/nodes/n1/lxc/9120/snapshot", map[string]any{"name": "s1"}, nil); code != http.StatusNotImplemented {
		t.Fatalf("snapshot on a storage without snapshots: %d", code)
	}
}

func TestApplyReconciler(t *testing.T) {
	h := newHarness(t)
	h.task("POST", "/nodes/n1/lxc", map[string]any{"vmid": 9130, "ostemplate": "local:vztmpl/debian-13-default_amd64.tar.xz", "rootfs": map[string]any{"volume": "local:1"}})
	rc := &reconciler{m: h.m}
	ctx := context.Background()
	desired := []json.RawMessage{json.RawMessage(`{"vmid":9130,"hostname":"applied","memory":768}`)}
	plan, err := rc.Plan(ctx, desired, "config", false)
	if err != nil || len(plan) != 1 || plan[0].Action != "update" || plan[0].Fields["hostname"] == "" {
		t.Fatalf("%+v %v", plan, err)
	}
	if err := rc.Apply(ctx, plan, desired, "config", t.Logf); err != nil {
		t.Fatal(err)
	}
	c := h.config(9130)
	if c.Hostname != "applied" || c.MemoryMiB != 768 || c.ManagedBy != "config" {
		t.Fatalf("%+v", c)
	}
	plan, err = rc.Plan(ctx, desired, "config", false)
	if err != nil || plan[0].Action != "noop" {
		t.Fatalf("second plan %+v %v", plan, err)
	}
	// Prune deletes only CTs managed by the owner.
	plan, err = rc.Plan(ctx, nil, "config", true)
	if err != nil || len(plan) != 1 || plan[0].Action != "delete" {
		t.Fatalf("prune plan %+v %v", plan, err)
	}
	if plan, _ := rc.Plan(ctx, nil, "ansible", true); len(plan) != 0 {
		t.Fatalf("prune of another owner's CT: %+v", plan)
	}
	if err := rc.Apply(ctx, []api.ApplyChange{{Kind: "ct", ID: "9130", Action: "delete"}}, nil, "config", t.Logf); err != nil {
		t.Fatal(err)
	}
	if code := h.do("GET", "/nodes/n1/lxc/9130/config", nil, nil); code != http.StatusNotFound {
		t.Fatal(code)
	}
	if _, err := rc.Plan(ctx, []json.RawMessage{json.RawMessage(`{"vmid":9131}`)}, "config", false); err == nil {
		t.Fatal("planning a missing CT must fail (no ostemplate)")
	}

	// With an ostemplate, apply creates the CT (owned by the apply owner),
	// the template is not stored, and the second plan is a noop.
	want := []json.RawMessage{json.RawMessage(`{"vmid":9132,"hostname":"from-apply","ostemplate":"local:vztmpl/debian-13-default_amd64.tar.xz","rootfs":{"volume":"local:1"},"memory":256}`)}
	plan, err = rc.Plan(ctx, want, "ansible", false)
	if err != nil || len(plan) != 1 || plan[0].Action != "create" {
		t.Fatalf("create plan %+v %v", plan, err)
	}
	if err := rc.Apply(ctx, plan, want, "ansible", t.Logf); err != nil {
		t.Fatal(err)
	}
	c = h.config(9132)
	if c.Hostname != "from-apply" || c.ManagedBy != "ansible" || c.OSTemplate != "" || !c.Unprivileged || c.Lock != "" || c.RootFS.Volume == "" {
		t.Fatalf("created by apply: %+v", c)
	}
	if plan, err = rc.Plan(ctx, want, "ansible", false); err != nil || plan[0].Action != "noop" {
		t.Fatalf("plan after create %+v %v", plan, err)
	}
	perms := rc.Perms(api.ApplyChange{Kind: "ct", ID: "9133", Action: "create"},
		[]json.RawMessage{json.RawMessage(`{"vmid":9133,"ostemplate":"local:vztmpl/x.tar.xz","rootfs":{"volume":"fast:2"},"nets":{"net0":{"network":"amxtest0"}}}`)})
	var paths []string
	for _, p := range perms {
		paths = append(paths, p.Path)
	}
	if strings.Join(paths, " ") != "/vms/9133 /storage/fast /network/n1/amxtest0 /storage/local" {
		t.Fatalf("create perms: %v", paths)
	}
	// Privileged containers are refused through apply.
	priv := []json.RawMessage{json.RawMessage(`{"vmid":9134,"unprivileged":false,"ostemplate":"local:vztmpl/debian-13-default_amd64.tar.xz","rootfs":{"volume":"local:1"}}`)}
	if err := rc.Apply(ctx, []api.ApplyChange{{Kind: "ct", ID: "9134", Action: "create"}}, priv, "ansible", t.Logf); err == nil {
		t.Fatal("privileged CT created through apply")
	}
}

func TestDisabledWithoutStorage(t *testing.T) {
	st := store.NewMemory()
	tm, _ := tasks.Open(tasks.Options{Dir: t.TempDir(), Node: "n1", Store: st})
	defer tm.Close(context.Background())
	r := &fakeRunner{states: map[string]string{}}
	m := NewModule(nil, nil, nil).WithOptions(Options{Runner: r, Units: fakeUnits{r}, LXCPath: t.TempDir(), SubUID: "/nonexistent", SubGID: "/nonexistent"})
	deps := &server.Deps{Config: config.Defaults(), Node: "n1", Store: st, Tasks: tm, RBAC: allowAll{}}
	srv := server.New(deps, rootAuthn{}, m)
	if err := srv.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	h := &harness{t: t, m: m, srv: srv, st: st, tm: tm}
	if code := h.do("POST", "/nodes/n1/lxc", map[string]any{"ostemplate": "local:vztmpl/x", "rootfs": map[string]any{"volume": "local:1"}}, nil); code != http.StatusServiceUnavailable {
		t.Fatalf("create without storage: %d", code)
	}
	var list []api.CTStatus
	if code := h.do("GET", "/nodes/n1/lxc", nil, &list); code != 200 || len(list) != 0 {
		t.Fatalf("list: %d %v", code, list)
	}
}

// The UI appends ?vncticket=<ticket> to ws_path (as for VMs and the host
// shell). A ws_path that already carried the query made every CT console
// fail with "invalid or expired console ticket" (found live).
func TestConsoleTicketWSPathHasNoQuery(t *testing.T) {
	h := newHarness(t)
	h.task("POST", "/nodes/n1/lxc", map[string]any{
		"vmid": 9101, "hostname": "amxtest-9101", "ostemplate": "local:vztmpl/debian-13-default_amd64.tar.xz",
		"rootfs": map[string]any{"volume": "local:1"},
	})
	var tk ConsoleTicketResponse
	if code := h.do("POST", "/nodes/n1/lxc/9101/termproxy", map[string]any{"mode": "console"}, &tk); code != 200 {
		t.Fatalf("ticket: %d", code)
	}
	if tk.Ticket == "" || strings.Contains(tk.WSPath, "?") || !strings.HasSuffix(tk.WSPath, "/nodes/n1/lxc/9101/termproxy/ws") {
		t.Fatalf("ticket %+v", tk)
	}
}

// archmox_ct (Ansible) creates with managed_by=ansible, like archmox_vm.
func TestCreateKeepsClientManagedBy(t *testing.T) {
	h := newHarness(t)
	h.task("POST", "/nodes/n1/lxc", map[string]any{
		"vmid": 9110, "hostname": "amxtest-ansct1", "ostemplate": "local:vztmpl/debian-13-default_amd64.tar.xz",
		"rootfs": map[string]any{"volume": "local:1"}, "managed_by": "ansible",
	})
	if c := h.config(9110); c.ManagedBy != "ansible" {
		t.Fatalf("managed_by = %q", c.ManagedBy)
	}
}
