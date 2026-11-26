// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

//go:build integration

package vm

// Integration test against the real libvirt on this host (qemu:///system,
// ionutz is in group libvirt). Run with:
//
//	ARCHMOX_IT=1 go test -tags integration -run TestIntegration -v ./internal/vm/
//
// Host safety (docs/WORKPLAN.md §1.4): only guests amx-test-9001..9003, the
// isolated libvirt network amxtest0 (bridge amxtbr0) and files under
// /var/lib/archmox-test are created; all are removed in cleanup. ubuntu2204
// is only read.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/digitalocean/go-libvirt"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/apply"
	"archmox.dev/archmox/internal/auth"
	"archmox.dev/archmox/internal/config"
	"archmox.dev/archmox/internal/events"
	"archmox.dev/archmox/internal/network"
	"archmox.dev/archmox/internal/server"
	"archmox.dev/archmox/internal/storage"
	"archmox.dev/archmox/internal/store"
	"archmox.dev/archmox/internal/tasks"
)

const (
	itRoot    = "/var/lib/archmox-test"
	itStorage = "teststore"
	itNet     = "amxtest0"
	itBridge  = "amxtbr0"
	itPrefix  = "amx-test-"
)

// ---------------------------------------------------------------- fakes

// fakeStorage is a dir-like storage.Manager rooted at itRoot.
type fakeStorage struct{ root string }

func (f *fakeStorage) Get(_ context.Context, id string) (*api.StorageConfig, error) {
	if id != itStorage {
		return nil, api.NotFound("storage %s", id)
	}
	return &api.StorageConfig{ID: id, Type: api.StorageDir, Path: f.root, Content: []api.ContentType{api.ContentImages, api.ContentISO, api.ContentSnippets}}, nil
}
func (f *fakeStorage) List(context.Context) ([]api.StorageConfig, error) {
	c, _ := f.Get(context.Background(), itStorage)
	return []api.StorageConfig{*c}, nil
}
func (f *fakeStorage) Ensure(context.Context, api.StorageConfig) error { return nil }
func (f *fakeStorage) Path(_ context.Context, volid string) (string, string, error) {
	v, err := api.ParseVolID(volid)
	if err != nil {
		return "", "", err
	}
	if v.Storage == api.PathStorage {
		return v.Name, guessFormat(v.Name, false), nil
	}
	if v.Storage != itStorage {
		return "", "", api.NotFound("storage %s", v.Storage)
	}
	p := filepath.Join(f.root, "images", v.Name)
	if _, err := os.Stat(p); err != nil {
		return "", "", api.NotFound("volume %s", volid)
	}
	return p, guessFormat(p, false), nil
}
func (f *fakeStorage) Alloc(ctx context.Context, st string, vmid api.VMID, name string, size int64, format string) (string, error) {
	if st != itStorage {
		return "", api.NotFound("storage %s", st)
	}
	dir := filepath.Join(f.root, "images", vmid.String())
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	if name == "" {
		for i := 0; ; i++ {
			name = fmt.Sprintf("vm-%d-disk-%d.%s", vmid, i, format)
			if _, err := os.Stat(filepath.Join(dir, name)); os.IsNotExist(err) {
				break
			}
		}
	}
	p := filepath.Join(dir, name)
	if _, err := os.Stat(p); err == nil {
		return "", api.Conflict("volume %s exists", name)
	}
	if format == "qcow2" {
		if out, err := exec.CommandContext(ctx, "qemu-img", "create", "-f", "qcow2", p, fmt.Sprint(size)).CombinedOutput(); err != nil {
			return "", fmt.Errorf("qemu-img create: %v: %s", err, out)
		}
	} else {
		fh, err := os.Create(p)
		if err != nil {
			return "", err
		}
		_ = fh.Truncate(size)
		fh.Close()
	}
	return itStorage + ":" + vmid.String() + "/" + name, nil
}
func (f *fakeStorage) Free(ctx context.Context, volid string) error {
	p, _, err := f.Path(ctx, volid)
	if err != nil {
		return err
	}
	return os.Remove(p)
}
func (f *fakeStorage) Resize(ctx context.Context, volid string, size int64) error {
	p, _, err := f.Path(ctx, volid)
	if err != nil {
		return err
	}
	out, err := exec.CommandContext(ctx, "qemu-img", "resize", p, fmt.Sprint(size)).CombinedOutput()
	if err != nil {
		return fmt.Errorf("qemu-img resize: %v: %s", err, out)
	}
	return nil
}
func (f *fakeStorage) Size(ctx context.Context, volid string) (int64, error) {
	p, _, err := f.Path(ctx, volid)
	if err != nil {
		return 0, err
	}
	return imageVirtualSize(ctx, p)
}
func (f *fakeStorage) Snapshot(context.Context, string, string) error { return api.NotSupported("x") }
func (f *fakeStorage) SnapshotRollback(context.Context, string, string) error {
	return api.NotSupported("x")
}
func (f *fakeStorage) SnapshotDelete(context.Context, string, string) error {
	return api.NotSupported("x")
}
func (f *fakeStorage) Clone(ctx context.Context, volid string, newVMID api.VMID, linked bool, target string) (string, error) {
	src, format, err := f.Path(ctx, volid)
	if err != nil {
		return "", err
	}
	size, err := imageVirtualSize(ctx, src)
	if err != nil {
		return "", err
	}
	nv, err := f.Alloc(ctx, itStorage, newVMID, "", size, format)
	if err != nil {
		return "", err
	}
	dst, _, _ := f.Path(ctx, nv)
	_ = os.Remove(dst)
	var cmd *exec.Cmd
	if linked {
		cmd = exec.CommandContext(ctx, "qemu-img", "create", "-f", "qcow2", "-F", format, "-b", src, dst)
	} else {
		cmd = exec.CommandContext(ctx, "qemu-img", "convert", "-O", format, src, dst)
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("qemu-img: %v: %s", err, out)
	}
	return nv, nil
}
func (f *fakeStorage) Features(context.Context, string) (storage.Features, error) {
	return storage.Features{Snapshot: true, Clone: true, LinkedClone: true, Resize: true, Formats: []string{"qcow2", "raw"}}, nil
}
func (f *fakeStorage) FindByPath(_ context.Context, p string) (string, bool, error) {
	rel, err := filepath.Rel(filepath.Join(f.root, "images"), p)
	if err != nil || strings.HasPrefix(rel, "..") {
		return "", false, nil
	}
	return itStorage + ":" + rel, true, nil
}

type fakeResolver struct{}

func (fakeResolver) Resolve(_ context.Context, id string) (network.Attachment, error) {
	if id != itNet {
		return network.Attachment{}, api.NotFound("network %s", id)
	}
	return network.Attachment{Kind: "network", LibvirtNetwork: itNet, Bridge: itBridge}, nil
}
func (fakeResolver) FindByBridge(context.Context, string) (string, bool, error) {
	return "", false, nil
}
func (fakeResolver) FindByLibvirtNetwork(_ context.Context, n string) (string, bool, error) {
	return n, n == itNet, nil
}
func (fakeResolver) RegisterLibvirt(context.Context, string, string) (api.NetworkConfig, error) {
	return api.NetworkConfig{}, api.NotSupported("x")
}

type allowAll struct{}

func (allowAll) Check(context.Context, auth.Principal, string, []auth.Priv, bool) error { return nil }
func (allowAll) Privileges(context.Context, auth.Principal, string) ([]auth.Priv, error) {
	return auth.AllPrivs, nil
}
func (allowAll) Permissions(context.Context, auth.Principal) (map[string][]auth.Priv, error) {
	return map[string][]auth.Priv{"/": auth.AllPrivs}, nil
}

type rootAuth struct{}

func (rootAuth) Authenticate(context.Context, *http.Request, auth.ConnInfo) (auth.Principal, error) {
	return auth.Principal{UserID: "root@pam", Method: auth.MethodPeerCred}, nil
}

// ---------------------------------------------------------------- harness

type harness struct {
	t   *testing.T
	m   *Module
	srv *httptest.Server
	tm  tasks.Manager
	lv  *libvirt.Libvirt
	ctx context.Context
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	if os.Getenv("ARCHMOX_IT") == "" {
		t.Skip("set ARCHMOX_IT=1 to run against the real libvirt")
	}
	if st, err := os.Stat(itRoot); err != nil || !st.IsDir() {
		t.Skipf("%s missing (sudo mkdir -p %s && sudo chown $USER %s)", itRoot, itRoot, itRoot)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	cfg := config.Defaults()
	cfg.Node.Name = "ittest"
	cfg.Node.VMIDRange = [2]int{9000, 9099}
	cfg.Paths.StateDir = t.TempDir()
	cfg.Libvirt.BackupDir = filepath.Join(cfg.Paths.StateDir, "backup")
	cfg.Libvirt.DomainPrefix = itPrefix

	st := store.NewMemory()
	bus := events.NewBus()
	tm, err := tasks.Open(tasks.Options{Dir: filepath.Join(cfg.Paths.StateDir, "tasks"), Node: cfg.Node.Name, MaxWorkers: 4, Store: st, Events: bus, Log: slog.Default()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tm.Close(context.Background()) })

	m := NewModule(&fakeStorage{root: itRoot}, fakeResolver{}, nil)
	deps := &server.Deps{Config: cfg, Node: cfg.Node.Name, Store: st, Tasks: tm, Events: bus, RBAC: allowAll{}, Apply: apply.NewRegistry(), Log: slog.Default()}
	srv := server.New(deps, rootAuth{}, m)
	if err := srv.Init(ctx); err != nil {
		t.Fatal(err)
	}
	if err := m.Start(ctx); err != nil {
		t.Fatal(err)
	}
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		srv.Handler().ServeHTTP(w, r.WithContext(server.WithConnInfo(r.Context(), auth.ConnInfo{PeerUID: 0})))
	}))
	h := &harness{t: t, m: m, srv: hs, tm: tm, ctx: ctx}
	lv, err := m.lv.get(ctx)
	if err != nil {
		t.Skipf("libvirt not reachable: %v", err)
	}
	h.lv = lv
	h.cleanupGuests()
	h.ensureNetwork()
	t.Cleanup(func() {
		h.cleanupGuests()
		h.removeNetwork()
		hs.Close()
		_ = m.Stop(context.Background())
	})
	return h
}

func (h *harness) ensureNetwork() {
	if _, err := h.lv.NetworkLookupByName(itNet); err == nil {
		return
	}
	xml := fmt.Sprintf("<network><name>%s</name><bridge name='%s' stp='on' delay='0'/><ip address='10.250.9.1' netmask='255.255.255.0'/></network>", itNet, itBridge)
	n, err := h.lv.NetworkDefineXML(xml)
	if err != nil {
		h.t.Fatalf("define %s: %v", itNet, err)
	}
	if err := h.lv.NetworkCreate(n); err != nil {
		h.t.Fatalf("start %s: %v", itNet, err)
	}
}

func (h *harness) removeNetwork() {
	n, err := h.lv.NetworkLookupByName(itNet)
	if err != nil {
		return
	}
	_ = h.lv.NetworkDestroy(n)
	_ = h.lv.NetworkUndefine(n)
}

// cleanupGuests removes any leftover test domains and files.
func (h *harness) cleanupGuests() {
	for _, id := range []string{"9001", "9002", "9003"} {
		if d, err := h.lv.DomainLookupByName(itPrefix + id); err == nil {
			_ = h.lv.DomainDestroy(d)
			_ = h.lv.DomainUndefineFlags(d, libvirt.DomainUndefineNvram|libvirt.DomainUndefineSnapshotsMetadata|libvirt.DomainUndefineTpm)
		}
		_ = os.RemoveAll(filepath.Join(itRoot, "images", id))
	}
}

func (h *harness) do(method, path string, body any) (int, []byte) {
	h.t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, h.srv.URL+server.Prefix+path, rd)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}

// task calls an endpoint returning 202 and waits for the task to end ok.
func (h *harness) task(method, path string, body any) {
	h.t.Helper()
	code, b := h.do(method, path, body)
	if code != http.StatusAccepted {
		h.t.Fatalf("%s %s: %d %s", method, path, code, b)
	}
	var ref api.TaskRef
	_ = json.Unmarshal(b, &ref)
	h.wait(ref.UPID)
}

func (h *harness) wait(upid api.UPID) {
	h.t.Helper()
	tk, err := h.tm.Wait(h.ctx, upid)
	if err != nil {
		h.t.Fatal(err)
	}
	if tk.Status != api.TaskOK {
		lines, _, _ := h.tm.Log(h.ctx, upid, 0, 0)
		var out []string
		for _, l := range lines {
			out = append(out, l.T)
		}
		h.t.Fatalf("task %s %s: %s\n%s", tk.Type, tk.Status, tk.ExitStatus, strings.Join(out, "\n"))
	}
}

func (h *harness) getJSON(path string, out any) {
	h.t.Helper()
	code, b := h.do("GET", path, nil)
	if code != 200 {
		h.t.Fatalf("GET %s: %d %s", path, code, b)
	}
	if err := json.Unmarshal(b, out); err != nil {
		h.t.Fatalf("GET %s: %v: %s", path, err, b)
	}
}

func (h *harness) liveXML(name string) *Node {
	h.t.Helper()
	x, err := h.m.lv.xmlLive(h.ctx, name)
	if err != nil {
		h.t.Fatal(err)
	}
	n, err := ParseXML(x)
	if err != nil {
		h.t.Fatal(err)
	}
	return n
}

func (h *harness) ws(path string) *websocket.Conn {
	h.t.Helper()
	url := "ws" + strings.TrimPrefix(h.srv.URL, "http") + server.Prefix + path
	c, _, err := websocket.Dial(h.ctx, url, &websocket.DialOptions{Subprotocols: []string{"binary"}})
	if err != nil {
		h.t.Fatalf("websocket %s: %v", path, err)
	}
	return c
}

// ---------------------------------------------------------------- the scenario

func TestIntegrationLifecycle(t *testing.T) {
	h := newHarness(t)
	base := "/nodes/ittest/qemu"
	vm := base + "/9001"

	// ubuntu2204 is read-only for us: remember its definition.
	var ubuntuBefore string
	if x, err := h.m.lv.xmlInactive(h.ctx, "ubuntu2204"); err == nil {
		ubuntuBefore = x
	}

	// create: q35, OVMF, 1 GiB, cloud-init, NIC on amxtest0, VNC on 127.0.0.1 (TCP, reachable as non-root)
	create := map[string]any{
		"vmid": 9001, "name": "amx-test-9001", "machine": "q35", "bios": "ovmf", "efidisk": map[string]any{"volume": itStorage + ":0"},
		"cpu": map[string]any{"cores": 1, "type": "host"}, "memory": map[string]any{"size": 1024},
		"disks":   map[string]any{"virtio0": map[string]any{"volume": itStorage + ":1", "discard": true}},
		"nets":    map[string]any{"net0": map[string]any{"model": "virtio", "network": itNet}},
		"display": map[string]any{"type": "std", "vnc_listen": "127.0.0.1"}, "serials": map[string]string{"serial0": "pty"},
		"agent":     map[string]any{"enabled": true},
		"cloudinit": map[string]any{"user": "test", "password": "test", "ipconfig": map[string]any{"net0": map[string]any{"ip": "10.250.9.5/24", "gw": "10.250.9.1"}}},
	}
	h.task("POST", base, create)

	var cfg api.VMConfig
	h.getJSON(vm+"/config", &cfg)
	if cfg.Libvirt.DomainName != itPrefix+"9001" || cfg.Lock != "" || cfg.Machine != "pc-q35-11.1" && !strings.HasPrefix(cfg.Machine, "pc-q35-") {
		t.Fatalf("config after create: %+v", cfg.Libvirt)
	}
	if d := cfg.Disks["virtio0"]; d.Volume != itStorage+":9001/vm-9001-disk-0.qcow2" || d.SizeB != 1<<30 {
		t.Errorf("virtio0: %+v", d)
	}
	if d := cfg.Disks["sata0"]; d.Media != "cdrom" || !strings.Contains(d.Volume, "cloudinit.raw") {
		t.Errorf("cloud-init disk: %+v", cfg.Disks)
	}
	if cfg.EFIDisk == nil || !strings.Contains(cfg.EFIDisk.Volume, "efidisk") {
		t.Errorf("efidisk: %+v", cfg.EFIDisk)
	}
	if cfg.CloudInit.Password != "**********" {
		t.Errorf("password not redacted: %q", cfg.CloudInit.Password)
	}
	if !macRe.MatchString(cfg.Nets["net0"].MAC) {
		t.Errorf("mac not generated: %+v", cfg.Nets["net0"])
	}
	if _, err := h.lv.DomainLookupByName(itPrefix + "9001"); err != nil {
		t.Fatalf("domain not defined: %v", err)
	}
	// list
	var list []api.VMStatus
	h.getJSON(base, &list)
	if len(list) != 1 || list[0].VMID != 9001 || list[0].Status != api.StatusStopped {
		t.Errorf("list: %+v", list)
	}
	// a no-op save is unchanged and does not redefine
	code, b := h.do("PUT", vm+"/config", map[string]any{"memory": map[string]any{"size": 1024}})
	if code != 200 || !strings.Contains(string(b), `"changed":false`) {
		t.Errorf("no-op PUT: %d %s", code, b)
	}

	// start
	h.task("POST", vm+"/status/start", nil)
	var st api.VMStatus
	h.getJSON(vm+"/status/current", &st)
	if st.Status != api.StatusRunning || st.PID == 0 || st.NeedsRestart {
		t.Fatalf("status after start: %+v", st)
	}
	t.Logf("running: pid=%d uptime=%d mem=%d", st.PID, st.Uptime, st.Mem)

	// VNC: ticket + websocket handshake returns the RFB banner
	code, b = h.do("POST", vm+"/vncproxy", nil)
	if code != 200 {
		t.Fatalf("vncproxy: %d %s", code, b)
	}
	var tk consoleTicket
	_ = json.Unmarshal(b, &tk)
	if tk.Port == 0 {
		t.Errorf("vnc port not reported: %+v", tk)
	}
	c := h.ws("/nodes/ittest/qemu/9001/vncwebsocket?vncticket=" + tk.Ticket)
	rctx, rcancel := context.WithTimeout(h.ctx, 10*time.Second)
	_, data, err := c.Read(rctx)
	rcancel()
	if err != nil || !strings.HasPrefix(string(data), "RFB ") {
		t.Fatalf("vnc banner: %q %v", data, err)
	}
	t.Logf("RFB banner: %q", strings.TrimSpace(string(data)))
	_ = c.Close(websocket.StatusNormalClosure, "")
	// the ticket is one-time
	if _, resp, err := websocket.Dial(h.ctx, "ws"+strings.TrimPrefix(h.srv.URL, "http")+server.Prefix+"/nodes/ittest/qemu/9001/vncwebsocket?vncticket="+tk.Ticket, nil); err == nil || resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Errorf("reused ticket accepted: %v", err)
	}

	// serial console: termproxy ticket, termws protocol (binary input,
	// JSON control); the guest may or may not echo within the timeout.
	code, b = h.do("POST", vm+"/termproxy", nil)
	if code != 200 {
		t.Fatalf("termproxy: %d %s", code, b)
	}
	_ = json.Unmarshal(b, &tk)
	c = h.ws("/nodes/ittest/qemu/9001/termproxy/ws?vncticket=" + tk.Ticket)
	_ = c.Write(h.ctx, websocket.MessageText, []byte(`{"type":"resize","cols":80,"rows":24}`))
	_ = c.Write(h.ctx, websocket.MessageBinary, []byte("\r"))
	rctx, rcancel = context.WithTimeout(h.ctx, 10*time.Second)
	typ, data, err := c.Read(rctx)
	rcancel()
	if err == nil && typ != websocket.MessageBinary {
		t.Fatalf("termproxy output must be binary frames: %v %q", typ, data)
	}
	t.Logf("termproxy first output: %q %v", data, err)
	_ = c.Close(websocket.StatusNormalClosure, "")

	// hot-add a disk: allocated in a task, visible in the live XML, nothing pending
	code, b = h.do("PUT", vm+"/config", map[string]any{"disks": map[string]any{"virtio1": map[string]any{"volume": itStorage + ":1"}}})
	if code != 200 {
		t.Fatalf("hot-add PUT: %d %s", code, b)
	}
	var upd ConfigUpdate
	_ = json.Unmarshal(b, &upd)
	if upd.UPID == "" {
		t.Fatalf("hot-add did not start a task: %s", b)
	}
	h.wait(upd.UPID)
	if findDisk(h.liveXML(itPrefix+"9001").Child("devices"), "vdb") == nil {
		t.Error("vdb not in the live XML after hot-add")
	}
	var pend []api.PendingChange
	h.getJSON(vm+"/pending", &pend)
	if len(pend) != 0 {
		t.Errorf("pending after hot-add: %+v", pend)
	}
	// hot-add a NIC
	code, b = h.do("PUT", vm+"/config", map[string]any{"nets": map[string]any{"net1": map[string]any{"model": "virtio", "network": itNet}}})
	if code != 200 || !strings.Contains(string(b), `"applied_live":["nets.net1"]`) {
		t.Errorf("NIC hot-add: %d %s", code, b)
	}
	if len(h.liveXML(itPrefix+"9001").Child("devices").Children("interface")) != 2 {
		t.Error("net1 not in the live XML")
	}
	// hot-remove it again: PCIe unplug needs the guest's cooperation and
	// this guest has no OS, so a timely "conflict" is as valid as success.
	code, b = h.do("PUT", vm+"/config", map[string]any{"delete": []string{"nets.net1"}})
	switch {
	case code == 200 && strings.Contains(string(b), `"applied_live":["nets.net1"]`):
	case code == http.StatusConflict && strings.Contains(string(b), "did not release"):
		t.Logf("NIC hot-remove not acknowledged by the OS-less guest (expected): %s", b)
	default:
		t.Errorf("NIC hot-remove: %d %s", code, b)
	}

	// a cold-only change becomes pending
	code, b = h.do("PUT", vm+"/config", map[string]any{"cpu": map[string]any{"cores": 2}})
	if code != 200 || !strings.Contains(string(b), `"pending":["cpu.cores"]`) {
		t.Fatalf("cold change: %d %s", code, b)
	}
	h.getJSON(vm+"/pending", &pend)
	if len(pend) != 1 || pend[0].Key != "cpu.cores" || string(pend[0].Value) != "1" || string(pend[0].Pending) != "2" {
		t.Errorf("pending: %+v", pend)
	}
	var cur api.VMConfig
	h.getJSON(vm+"/config?current=true", &cur)
	h.getJSON(vm+"/config", &cfg)
	if cur.CPU.Cores != 1 || cfg.CPU.Cores != 2 {
		t.Errorf("current/desired cores: %d/%d", cur.CPU.Cores, cfg.CPU.Cores)
	}
	h.getJSON(vm+"/status/current", &st)
	if !st.NeedsRestart {
		t.Error("needs_restart not set with pending changes")
	}
	// the persistent definition already carries the new value
	ix, _ := h.m.lv.xmlInactive(h.ctx, itPrefix+"9001")
	if n, _ := ParseXML(ix); n.Child("vcpu").Str() != "2" {
		t.Errorf("persistent vcpu = %s", n.Child("vcpu").Str())
	}
	// revert drops it
	code, b = h.do("PUT", vm+"/config", map[string]any{"revert": []string{"cpu.cores"}})
	if code != 200 {
		t.Fatalf("revert: %d %s", code, b)
	}
	h.getJSON(vm+"/pending", &pend)
	if len(pend) != 0 {
		t.Errorf("pending after revert: %+v", pend)
	}
	// and set it again so the cold start applies it
	h.do("PUT", vm+"/config", map[string]any{"cpu": map[string]any{"cores": 2}})

	// agent is not connected (no OS): the endpoint fails cleanly
	if code, _ := h.do("POST", vm+"/agent/ping", nil); code == 200 {
		t.Error("agent ping succeeded without a guest agent")
	}
	// monitor (root): read-only QMP works, state-changing commands are refused
	code, b = h.do("POST", vm+"/monitor", map[string]any{"command": "query-status"})
	if code != 200 || !strings.Contains(string(b), `"running"`) {
		t.Errorf("monitor query-status: %d %s", code, b)
	}
	if code, _ := h.do("POST", vm+"/monitor", map[string]any{"command": "system_reset"}); code != http.StatusForbidden {
		t.Errorf("monitor system_reset: %d", code)
	}

	// shutdown with a short timeout and force_stop (no OS answers ACPI)
	h.task("POST", vm+"/status/shutdown", map[string]any{"timeout": 3, "force_stop": true})
	h.getJSON(vm+"/status/current", &st)
	if st.Status != api.StatusStopped {
		t.Fatalf("status after shutdown: %+v", st)
	}
	h.getJSON(vm+"/pending", &pend)
	if len(pend) != 1 {
		t.Errorf("pending should survive a stop (applied at the next start): %+v", pend)
	}
	h.getJSON(vm+"/status/current", &st)
	if st.NeedsRestart {
		t.Error("needs_restart set on a stopped guest")
	}

	// cold start applies the pending cores and clears the pending doc
	h.task("POST", vm+"/status/start", nil)
	h.getJSON(vm+"/pending", &pend)
	if len(pend) != 0 {
		t.Errorf("pending not cleared by the cold start: %+v", pend)
	}
	h.getJSON(vm+"/status/current", &st)
	if st.Status != api.StatusRunning || st.CPUs != 2 || st.NeedsRestart {
		t.Errorf("status after restart: %+v", st)
	}
	h.task("POST", vm+"/status/stop", nil)

	// resize
	h.task("POST", vm+"/resize", map[string]any{"disk": "virtio0", "size": "+1G"})
	h.getJSON(vm+"/config", &cfg)
	if cfg.Disks["virtio0"].SizeB != 2<<30 {
		t.Errorf("size after resize: %d", cfg.Disks["virtio0"].SizeB)
	}

	// snapshots on the stopped guest (disk-only internal)
	h.task("POST", vm+"/snapshot", map[string]any{"name": "snap1", "description": "first"})
	var snaps []api.Snapshot
	h.getJSON(vm+"/snapshot", &snaps)
	if len(snaps) != 2 || snaps[0].Name != "snap1" || snaps[0].Description != "first" || !snaps[1].Current {
		t.Errorf("snapshots: %+v", snaps)
	}
	h.task("POST", vm+"/snapshot/snap1/rollback", nil)
	h.task("DELETE", vm+"/snapshot/snap1", nil)
	h.getJSON(vm+"/snapshot", &snaps)
	if len(snaps) != 1 {
		t.Errorf("snapshots after delete: %+v", snaps)
	}

	// full clone
	h.task("POST", vm+"/clone", map[string]any{"newid": 9002, "name": "amx-test-9002"})
	var clone api.VMConfig
	h.getJSON(base+"/9002/config", &clone)
	if clone.Libvirt.DomainName != itPrefix+"9002" || clone.Nets["net0"].MAC == cfg.Nets["net0"].MAC || !strings.HasPrefix(clone.Disks["virtio0"].Volume, itStorage+":9002/") || clone.Lock != "" {
		t.Errorf("clone: %+v", clone)
	}
	if _, err := os.Stat(filepath.Join(itRoot, "images", "9002", "vm-9002-disk-0.qcow2")); err != nil {
		t.Errorf("clone disk: %v", err)
	}
	// clone boots too
	h.task("POST", base+"/9002/status/start", nil)
	h.task("POST", base+"/9002/status/stop", nil)
	h.task("DELETE", base+"/9002", nil)

	// delete 9001 with its disks
	h.task("DELETE", vm, nil)
	if _, err := h.lv.DomainLookupByName(itPrefix + "9001"); err == nil {
		t.Error("domain still defined after delete")
	}
	if entries, _ := os.ReadDir(filepath.Join(itRoot, "images", "9001")); len(entries) != 0 {
		t.Errorf("disks left after delete: %v", entries)
	}
	if code, _ := h.do("GET", vm+"/config", nil); code != http.StatusNotFound {
		t.Errorf("config after delete: %d", code)
	}
	if _, err := h.m.deps.Store.Get(h.ctx, store.KeyVMIDIndex(9001)); !api.IsCode(err, api.CodeNotFound) {
		t.Errorf("vmid not released: %v", err)
	}

	// ubuntu2204 was only read
	if ubuntuBefore != "" {
		after, _ := h.m.lv.xmlInactive(h.ctx, "ubuntu2204")
		if after != ubuntuBefore {
			t.Error("ubuntu2204 definition changed during the test")
		}
	}
}

// TestIntegrationReadOnly covers the driver's read-only view of foreign
// domains and the needs-restart check on a running QEMU.
func TestIntegrationReadOnly(t *testing.T) {
	h := newHarness(t)
	doms, err := h.m.Driver().Domains(h.ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range doms {
		t.Logf("domain %s state=%s persistent=%v autostart=%v vmid=%d", d.Name, d.State, d.Persistent, d.Autostart, d.VMID)
		if d.Name == "ubuntu2204" && d.VMID != 0 {
			t.Errorf("ubuntu2204 reports archmox metadata (vmid %d) although it is not adopted", d.VMID)
		}
		if d.State == api.StatusRunning {
			pid := domainPID(d.Name)
			if pid == 0 {
				t.Logf("pid of %s not found", d.Name)
				continue
			}
			nr, err := qemuNeedsRestart(pid)
			if err != nil {
				t.Errorf("needs-restart %s: %v", d.Name, err)
			}
			t.Logf("%s pid %d needs_restart=%v uptime=%ds", d.Name, pid, nr, processUptime(pid))
			if nr {
				t.Errorf("%s reports needs_restart although QEMU was not upgraded", d.Name)
			}
		}
	}
	// ParseXML of the real ubuntu2204 definition yields the adoption plan inputs
	x, err := h.m.Driver().DomainXML(h.ctx, "ubuntu2204", true)
	if err != nil {
		t.Skipf("ubuntu2204 not present: %v", err)
	}
	cfg, notes, err := h.m.Driver().ParseXML(x)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Disks["virtio0"].Volume != "path:/var/lib/libvirt/images/ubuntu2204.qcow2" || !cfg.Memory.Shared || cfg.Display.VNCListen != "127.0.0.1:5900" {
		t.Errorf("parsed: %+v", cfg)
	}
	t.Logf("notes: %v", notes)
	caps, err := h.m.lv.capabilities(h.ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("qemu %s libvirt %s q35=%s pc=%s", caps.hvVersion, caps.libVer, caps.machines["q35"], caps.machines["pc"])
	if caps.machines["q35"] == "" {
		t.Error("q35 alias not resolved")
	}
}
