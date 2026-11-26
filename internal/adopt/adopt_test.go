// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package adopt

// Unit tests with a fake libvirt (driver + host) and the real storage,
// network, access and task modules on an in-memory store.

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
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"archmox.dev/archmox/internal/access"
	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/auth"
	"archmox.dev/archmox/internal/config"
	"archmox.dev/archmox/internal/hypervisor"
	"archmox.dev/archmox/internal/network"
	"archmox.dev/archmox/internal/server"
	"archmox.dev/archmox/internal/storage"
	"archmox.dev/archmox/internal/store"
	"archmox.dev/archmox/internal/tasks"
	"archmox.dev/archmox/internal/vm"
)

func fixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// ---------------------------------------------------------------- fake libvirt

type fakeDom struct {
	xml        string
	state      api.GuestStatus
	autostart  bool
	persistent bool
}

// fakeDriver is a libvirt domain list plus the WP-vm registry on the store.
type fakeDriver struct {
	hypervisor.Driver // unexpected calls panic
	mu                sync.Mutex
	doms              map[string]*fakeDom
	st                store.Store
	writes            []string // libvirt writes, in order
	failMetadata      int      // fail the next n SetMetadata calls
}

func (f *fakeDriver) Domains(context.Context) ([]hypervisor.DomainInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []hypervisor.DomainInfo
	for name, d := range f.doms {
		md := readMetadata(d.xml)
		out = append(out, hypervisor.DomainInfo{Name: name, UUID: "uuid-" + name, State: d.state, Persistent: d.persistent, Autostart: d.autostart, VMID: md.VMID})
	}
	return out, nil
}

func (f *fakeDriver) DomainXML(_ context.Context, name string, _ bool) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	d, ok := f.doms[name]
	if !ok {
		return "", api.NotFound("no domain %s", name)
	}
	return d.xml, nil
}

func (f *fakeDriver) ParseXML(x string) (*api.VMConfig, []string, error) { return vm.ParseDomainXML(x) }

func (f *fakeDriver) SetMetadata(_ context.Context, name string, vmid api.VMID) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failMetadata > 0 {
		f.failMetadata--
		return fmt.Errorf("injected failure")
	}
	d := f.doms[name]
	d.xml = StripMetadata(d.xml)
	el := fmt.Sprintf("    <archmox:guest xmlns:archmox=\"%s\">\n      <archmox:vmid>%d</archmox:vmid>\n    </archmox:guest>\n", hypervisor.MetadataNS, vmid)
	d.xml = strings.Replace(d.xml, "  </metadata>\n", el+"  </metadata>\n", 1)
	f.writes = append(f.writes, "setmetadata "+name)
	return nil
}

func (f *fakeDriver) RemoveMetadata(_ context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.doms[name].xml = StripMetadata(f.doms[name].xml)
	f.writes = append(f.writes, "removemetadata "+name)
	return nil
}

func (f *fakeDriver) SetAutostart(_ context.Context, name string, on bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.doms[name].autostart = on
	f.writes = append(f.writes, fmt.Sprintf("autostart %s %v", name, on))
	return nil
}

func (f *fakeDriver) Register(ctx context.Context, cfg *api.VMConfig, base string) error {
	cfg.Libvirt.Adopted = true
	b, _ := json.Marshal(cfg)
	xb, _ := json.Marshal(base)
	_, err := f.st.Txn(ctx, []store.Op{
		{Key: store.KeyVM(int(cfg.VMID)), Value: b, ExpectRev: store.MustNotExist}, // like WP-vm
		{Key: store.KeyVMBaseXML(int(cfg.VMID)), Value: xb, ExpectRev: store.AnyRevision},
	})
	return err
}

func (f *fakeDriver) Forget(ctx context.Context, vmid api.VMID) error {
	ents, _ := f.st.List(ctx, fmt.Sprintf("/guests/qemu/%d/", vmid))
	for _, e := range ents {
		if err := f.st.Delete(ctx, e.Key, store.AnyRevision); err != nil {
			return err
		}
	}
	return nil
}

func (f *fakeDriver) Config(ctx context.Context, vmid api.VMID) (*api.VMConfig, error) {
	e, err := f.st.Get(ctx, store.KeyVM(int(vmid)))
	if err != nil {
		return nil, err
	}
	var c api.VMConfig
	return &c, json.Unmarshal(e.Value, &c)
}

// fakeLV serves libvirt networks (network.Libvirt) and the adoption Host.
type fakeLV struct {
	nets     []network.LVNet
	snaps    map[string][2]int // domain -> {count, external}
	poolPath string
}

func (f *fakeLV) ListNetworks(context.Context) ([]network.LVNet, error) { return f.nets, nil }
func (f *fakeLV) GetNetwork(_ context.Context, n string) (network.LVNet, error) {
	for _, x := range f.nets {
		if x.Name == n {
			return x, nil
		}
	}
	return network.LVNet{}, api.NotFound("libvirt network %s not found", n)
}
func (f *fakeLV) DefineNetwork(context.Context, string) error             { panic("libvirt write") }
func (f *fakeLV) StartNetwork(context.Context, string) error              { panic("libvirt write") }
func (f *fakeLV) StopNetwork(context.Context, string) error               { panic("libvirt write") }
func (f *fakeLV) UndefineNetwork(context.Context, string) error           { panic("libvirt write") }
func (f *fakeLV) SetNetworkAutostart(context.Context, string, bool) error { panic("libvirt write") }
func (f *fakeLV) Leases(context.Context, string) ([]network.Lease, error) { return nil, nil }

func (f *fakeLV) Networks(ctx context.Context) ([]network.LVNet, error) { return f.ListNetworks(ctx) }
func (f *fakeLV) Pools(context.Context) ([]Pool, error) {
	return []Pool{{Name: "images", Active: true, Path: f.poolPath, XML: "<pool type='dir'><name>images</name><target><path>" + f.poolPath + "</path></target></pool>"}}, nil
}
func (f *fakeLV) Snapshots(_ context.Context, d string) (int, bool, error) {
	s := f.snaps[d]
	return s[0], s[1] == 1, nil
}

type nopBackend struct{}

func (nopBackend) Name() string                                         { return "fake" }
func (nopBackend) Available(context.Context) bool                       { return true }
func (nopBackend) Current(context.Context) ([]api.NetworkConfig, error) { return nil, nil }
func (nopBackend) Diff(context.Context, []api.NetworkConfig) (string, error) {
	return "", nil
}
func (nopBackend) Apply(context.Context, []api.NetworkConfig, network.ApplyOptions) (network.Checkpoint, error) {
	return network.Checkpoint{Backend: "fake"}, nil
}
func (nopBackend) Restore(context.Context, network.Checkpoint) error { return nil }
func (nopBackend) Commit(context.Context, network.Checkpoint) error  { return nil }

type nopNetRunner struct{}

func (nopNetRunner) Run(context.Context, []byte, string, ...string) ([]byte, error) { return nil, nil }

// ---------------------------------------------------------------- harness

type env struct {
	t     *testing.T
	srv   *server.Server
	tm    tasks.Manager
	st    store.Store
	drv   *fakeDriver
	lv    *fakeLV
	mod   *Module
	stMgr storage.Manager
	ran   []string
}

func newEnv(t *testing.T) *env {
	t.Helper()
	ctx := context.Background()
	st := store.NewMemory()
	tm, err := tasks.Open(tasks.Options{Dir: t.TempDir(), Node: "n1", Store: st, Log: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { tm.Close(ctx) })
	cfg := config.Defaults()
	cfg.Node.Name = "n1"
	cfg.Paths.StateDir = t.TempDir()
	cfg.Libvirt.BackupDir = filepath.Join(cfg.Paths.StateDir, "backup", "libvirt-xml")

	e := &env{t: t, st: st, tm: tm}
	e.drv = &fakeDriver{st: st, doms: map[string]*fakeDom{
		"ubuntu2204": {xml: fixture(t, "ubuntu2204.inactive.xml"), state: api.StatusRunning, autostart: true, persistent: true},
	}}
	e.lv = &fakeLV{poolPath: LibvirtImagesDir, nets: []network.LVNet{
		{Name: "default", UUID: "cbd743d2", Active: true, Autostart: true, Persistent: true, XML: fixture(t, "net-default.inactive.xml"), InactiveXML: fixture(t, "net-default.inactive.xml")},
		{Name: "sportradar", UUID: "da670a43", Active: true, Autostart: true, Persistent: true, XML: fixture(t, "net-sportradar.inactive.xml"), InactiveXML: fixture(t, "net-sportradar.inactive.xml")},
	}}
	acc := access.NewModule()
	stMod := storage.NewModule()
	nwMod := network.NewModuleWith(network.Options{Libvirt: e.lv, Backend: nopBackend{}, Runner: nopNetRunner{}, StateDir: t.TempDir()})
	e.stMgr = stMod.Manager()
	e.mod = NewModule(e.drv, stMod.Manager(), nwMod.Resolver(), nil)
	e.mod.Host = e.lv
	e.mod.Root = func() bool { return false }
	guests := filepath.Join(t.TempDir(), "libvirt-guests")
	_ = os.WriteFile(guests, []byte("ON_BOOT=start\nON_SHUTDOWN=shutdown\n"), 0o644)
	e.mod.Files = map[string]string{"/etc/conf.d/libvirt-guests": guests}
	var mu sync.Mutex
	e.mod.Run = func(_ context.Context, name string, args ...string) ([]byte, error) {
		mu.Lock()
		e.ran = append(e.ran, name+" "+strings.Join(args, " "))
		mu.Unlock()
		switch {
		case name == "systemctl":
			if args[1] == "systemd-networkd.service" {
				return []byte("inactive\n"), fmt.Errorf("exit 3")
			}
			return []byte("active\n"), nil
		case name == "lsattr":
			return []byte("---------------------- " + LibvirtImagesDir + "\n"), nil
		}
		return nil, fmt.Errorf("unexpected command %s", name)
	}
	e.srv = server.New(&server.Deps{Config: cfg, Node: "n1", Store: st, Tasks: tm, RBAC: acc, Log: slog.New(slog.DiscardHandler)}, acc, stMod, nwMod, e.mod)
	if err := e.srv.Init(ctx); err != nil {
		t.Fatal(err)
	}
	return e
}

func (e *env) do(method, path string, body, out any) int {
	e.t.Helper()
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
	e.srv.Handler().ServeHTTP(rec, req)
	if out != nil && rec.Code < 300 {
		if err := json.Unmarshal(rec.Body.Bytes(), out); err != nil {
			e.t.Fatalf("%s %s: %v: %s", method, path, err, rec.Body)
		}
	}
	if rec.Code >= 400 {
		e.t.Logf("%s %s -> %d %s", method, path, rec.Code, strings.TrimSpace(rec.Body.String()))
	}
	return rec.Code
}

// task starts a task endpoint and waits; it returns the task and its log.
func (e *env) task(path string, body any) (api.Task, string) {
	e.t.Helper()
	var ref api.TaskRef
	if c := e.do("POST", path, body, &ref); c != http.StatusAccepted {
		e.t.Fatalf("POST %s: status %d", path, c)
	}
	tk, err := e.tm.Wait(context.Background(), ref.UPID)
	if err != nil {
		e.t.Fatal(err)
	}
	lines, _, _ := e.tm.Log(context.Background(), ref.UPID, 0, 0)
	var b strings.Builder
	for _, l := range lines {
		b.WriteString(l.T + "\n")
	}
	return tk, b.String()
}

func (e *env) keys(prefix string) []string {
	ents, _ := e.st.List(context.Background(), prefix)
	var out []string
	for _, x := range ents {
		out = append(out, x.Key)
	}
	return out
}

func hasIssue(c api.AdoptCandidate, sev, sub string) bool {
	for _, i := range c.Issues {
		if i.Severity == sev && strings.Contains(i.Message, sub) {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------- tests

// The WP-migrate acceptance plan for the ubuntu2204 fixture.
func TestPlanUbuntu2204(t *testing.T) {
	e := newEnv(t)
	var plan api.AdoptCandidate
	if c := e.do("POST", "/nodes/n1/adopt", api.AdoptRequest{Kind: "vm", Name: "ubuntu2204", DryRun: true}, &plan); c != 200 {
		t.Fatalf("dry run: %d", c)
	}
	if plan.VMID != 100 || plan.Kind != "vm" || plan.Managed || !plan.Autostart || plan.State != "running" {
		t.Fatalf("plan: %+v", plan)
	}
	disks := map[string]api.AdoptDisk{}
	for _, d := range plan.Disks {
		disks[d.Slot] = d
	}
	if d := disks["virtio0"]; d.VolID != "libvirt-images:ubuntu2204.qcow2" || d.Target != "vda" || d.Storage != LibvirtImagesID {
		t.Errorf("virtio0: %+v", d)
	}
	if d := disks["sata0"]; d.VolID != "libvirt-images:ubuntu2204-seed.iso" || d.Target != "sda" {
		t.Errorf("sata0: %+v", d)
	}
	cfg := plan.Config
	if cfg == nil {
		t.Fatal("no config in plan")
	}
	if cfg.Disks["sata0"].Media != "cdrom" || cfg.Disks["virtio0"].Volume != "libvirt-images:ubuntu2204.qcow2" {
		t.Errorf("config disks: %+v", cfg.Disks)
	}
	if n := cfg.Nets["net0"]; n.Network != "default" || n.MAC != "52:54:00:27:d7:c8" || n.Model != "virtio" {
		t.Errorf("net0: %+v", n)
	}
	if !cfg.Memory.Shared || cfg.Display.VNCListen != "127.0.0.1:5900" || cfg.VMID != 100 || !cfg.Libvirt.Adopted || !cfg.Boot.OnBoot {
		t.Errorf("config: memory %+v display %+v libvirt %+v", cfg.Memory, cfg.Display, cfg.Libvirt)
	}
	for _, sub := range []string{"virtiofs", "watchdog itco", "rng virtio"} {
		if !hasIssue(plan, sevInfo, sub) {
			t.Errorf("no info issue %q: %+v", sub, plan.Issues)
		}
	}
	if len(blockers(plan.Issues)) != 0 {
		t.Errorf("blockers: %+v", plan.Issues)
	}
	if strings.Join(plan.CreateStorages, ",") != LibvirtImagesID || strings.Join(plan.RegisterNetworks, ",") != "default" {
		t.Errorf("creates: %v %v", plan.CreateStorages, plan.RegisterNetworks)
	}
	// The dry run changed nothing.
	if len(e.drv.writes) != 0 || len(e.keys("/storage/")) != 0 || len(e.keys("/network/")) != 0 || len(e.keys("/guests/")) != 0 || len(e.keys("/cluster/vmids/")) != 0 {
		t.Fatalf("dry run wrote: %v %v %v", e.drv.writes, e.keys("/"), e.keys("/cluster/"))
	}
	// An explicit VMID is honoured.
	if c := e.do("POST", "/nodes/n1/adopt", api.AdoptRequest{Kind: "vm", Name: "ubuntu2204", VMID: 4242, DryRun: true}, &plan); c != 200 || plan.VMID != 4242 {
		t.Fatalf("vmid 4242: %d %d", c, plan.VMID)
	}
}

func TestScan(t *testing.T) {
	e := newEnv(t)
	var res ScanResult
	if c := e.do("GET", "/nodes/n1/adopt/scan", nil, &res); c != 200 {
		t.Fatalf("scan: %d", c)
	}
	got := map[string]api.AdoptCandidate{}
	for _, c := range res.Candidates {
		got[c.Kind+"/"+c.Name] = c
	}
	if c := got["vm/ubuntu2204"]; c.Managed || c.VMID != 0 || len(c.Disks) != 2 || c.Config != nil {
		t.Errorf("vm: %+v", c)
	}
	if c := got["network/default"]; c.Managed || c.State != "active" || !c.Autostart {
		t.Errorf("default: %+v", c)
	}
	if c := got["storage/images"]; c.Managed {
		t.Errorf("pool: %+v", c)
	}
	checks := map[string]Check{}
	for _, c := range res.HostChecks {
		checks[c.ID] = c
	}
	for _, id := range []string{"docker-forward", "libvirt-docker-forward", "ufw", "network-backend", "libvirt-guests", "btrfs-nocow"} {
		if checks[id].ID == "" {
			t.Errorf("check %s missing: %+v", id, res.HostChecks)
		}
	}
	if c := checks["libvirt-guests"]; c.Status != "warning" || !strings.Contains(c.Message, "ON_SHUTDOWN=shutdown") {
		t.Errorf("libvirt-guests: %+v", c)
	}
	if c := checks["btrfs-nocow"]; c.Status != "warning" {
		t.Errorf("nocow: %+v", c)
	}
	for _, r := range e.ran {
		if !strings.HasPrefix(r, "systemctl is-active ") && !strings.HasPrefix(r, "lsattr -d ") {
			t.Errorf("scan ran a non-read-only command: %s", r)
		}
	}
	if _, err := os.Stat(filepath.Join(e.mod.BackupDir, "scan-report.json")); err != nil {
		t.Errorf("report: %v", err)
	}
	if len(e.drv.writes) != 0 {
		t.Fatalf("scan wrote to libvirt: %v", e.drv.writes)
	}
}

func TestAdoptAndReleaseRoundTrip(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	orig := e.drv.doms["ubuntu2204"].xml

	// sportradar is adopted on its own first.
	if tk, log := e.task("/nodes/n1/adopt", api.AdoptRequest{Kind: "network", Name: "sportradar"}); tk.Status != "ok" || tk.ExitStatus != "OK" {
		t.Fatalf("adopt sportradar: %+v\n%s", tk, log)
	}
	tk, log := e.task("/nodes/n1/adopt", api.AdoptRequest{Kind: "vm", Name: "ubuntu2204", VMID: 100})
	if tk.ExitStatus != "OK" {
		t.Fatalf("adopt: %+v\n%s", tk, log)
	}
	for _, want := range []string{"backup:", "rollback at any time: virsh define", "network: libvirt network default registered", "storage: libvirt-images", "tagged with archmox metadata", "libvirt autostart unchanged (on)", "verified: the persistent XML differs from the original only by the archmox metadata element", "verified: domain state unchanged (running)"} {
		if !strings.Contains(log, want) {
			t.Errorf("log lacks %q:\n%s", want, log)
		}
	}
	if strings.Join(e.drv.writes, ";") != "setmetadata ubuntu2204" {
		t.Fatalf("libvirt writes: %v", e.drv.writes)
	}
	if got := StripMetadata(e.drv.doms["ubuntu2204"].xml); got != orig {
		t.Fatalf("domain XML changed beyond metadata:\n%s", got)
	}
	cfg, err := e.drv.Config(ctx, 100)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Lock != "" || !cfg.Libvirt.Adopted || cfg.Libvirt.DomainName != "ubuntu2204" || !cfg.Boot.OnBoot || cfg.ManagedBy != api.ManagedByAdopt ||
		cfg.Disks["virtio0"].Volume != "libvirt-images:ubuntu2204.qcow2" || cfg.Disks["sata0"].Volume != "libvirt-images:ubuntu2204-seed.iso" || cfg.Nets["net0"].Network != "default" {
		t.Fatalf("config: %+v", cfg)
	}
	be, _ := e.st.Get(ctx, store.KeyVMBaseXML(100))
	var base string
	_ = json.Unmarshal(be.Value, &base)
	if base != orig {
		t.Fatal("base XML is not the original inactive XML")
	}
	s, err := e.stMgr.Get(ctx, LibvirtImagesID)
	if err != nil || s.Path != LibvirtImagesDir || s.NoCoW == nil || *s.NoCoW {
		t.Fatalf("storage: %+v %v", s, err)
	}
	if id, ok, _ := e.mod.Network.FindByLibvirtNetwork(ctx, "default"); !ok || id != "default" {
		t.Fatal("default not registered")
	}
	// The backup holds every definition and a manifest.
	var backups []BackupInfo
	if c := e.do("GET", "/nodes/n1/adopt/backups", nil, &backups); c != 200 || len(backups) != 2 {
		t.Fatalf("backups: %d %+v", c, backups)
	}
	files := strings.Join(backups[0].Files, ",")
	for _, f := range []string{"domain-ubuntu2204.inactive.xml", "domain-ubuntu2204.live.xml", "net-default.inactive.xml", "net-sportradar.inactive.xml", "pool-images.xml", "virsh-list.txt", "autostart.txt", "libvirt-guests.conf", "SHA256SUMS"} {
		if !strings.Contains(files, f) {
			t.Errorf("backup lacks %s: %s", f, files)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(backups[0].Dir, "domain-ubuntu2204.inactive.xml")); string(b) != orig {
		t.Error("backup XML differs from the original")
	}
	sums, _ := os.ReadFile(filepath.Join(backups[0].Dir, "SHA256SUMS"))
	if !strings.Contains(string(sums), "  domain-ubuntu2204.inactive.xml\n") {
		t.Errorf("SHA256SUMS: %s", sums)
	}

	// Scan shows it adopted; adopting again is a conflict.
	var res ScanResult
	e.do("GET", "/nodes/n1/adopt/scan", nil, &res)
	for _, c := range res.Candidates {
		if c.Name == "ubuntu2204" && (!c.Managed || c.VMID != 100) || c.Kind == "network" && !c.Managed || c.Kind == "storage" && !c.Managed {
			t.Errorf("scan after adopt: %+v", c)
		}
	}
	if c := e.do("POST", "/nodes/n1/adopt", api.AdoptRequest{Kind: "vm", Name: "ubuntu2204"}, nil); c != http.StatusConflict {
		t.Fatalf("second adopt: %d", c)
	}
	// A network in use cannot be released.
	if tk, _ := e.task("/nodes/n1/adopt/release", map[string]any{"network": "default"}); tk.Status == "ok" && tk.ExitStatus == "OK" {
		t.Fatal("released a network in use")
	}

	// Release reverses everything.
	tk, log = e.task("/nodes/n1/adopt/release", map[string]any{"vmid": 100})
	if tk.ExitStatus != "OK" {
		t.Fatalf("release: %+v\n%s", tk, log)
	}
	if !strings.Contains(log, "verified: the persistent XML is identical to the backup") {
		t.Errorf("release log:\n%s", log)
	}
	if e.drv.doms["ubuntu2204"].xml != orig {
		t.Fatal("release did not restore the XML byte for byte")
	}
	if !e.drv.doms["ubuntu2204"].autostart {
		t.Fatal("autostart changed")
	}
	if k := e.keys("/guests/"); len(k) != 0 {
		t.Fatalf("guest keys left: %v", k)
	}
	if k := e.keys("/cluster/vmids/"); len(k) != 0 {
		t.Fatalf("vmid left: %v", k)
	}
	if k := e.keys("/storage/"); len(k) != 0 {
		t.Fatalf("storage left: %v", k)
	}
	if _, ok, _ := e.mod.Network.FindByLibvirtNetwork(ctx, "default"); ok {
		t.Fatal("default still registered")
	}
	if _, ok, _ := e.mod.Network.FindByLibvirtNetwork(ctx, "sportradar"); !ok {
		t.Fatal("sportradar (adopted on its own) was unregistered")
	}
	if k := e.keys("/adopt/n1/vm/"); len(k) != 0 {
		t.Fatalf("record left: %v", k)
	}
	if tk, log := e.task("/nodes/n1/adopt/release", map[string]any{"network": "sportradar"}); tk.ExitStatus != "OK" {
		t.Fatalf("release sportradar: %+v\n%s", tk, log)
	}
	if k := append(e.keys("/network/"), e.keys("/adopt/")...); len(k) != 0 {
		t.Fatalf("keys left: %v", k)
	}
	if c := e.do("POST", "/nodes/n1/adopt/release", map[string]any{"vmid": 100}, nil); c != http.StatusNotFound {
		t.Fatalf("release unknown: %d", c)
	}
}

func TestHandoverAutostart(t *testing.T) {
	e := newEnv(t)
	if tk, log := e.task("/nodes/n1/adopt", api.AdoptRequest{Kind: "vm", Name: "ubuntu2204", HandOverAutostart: true}); tk.ExitStatus != "OK" {
		t.Fatalf("adopt: %s", log)
	}
	if e.drv.doms["ubuntu2204"].autostart {
		t.Fatal("autostart not handed over")
	}
	if tk, log := e.task("/nodes/n1/adopt/release", map[string]any{"vmid": 100}); tk.ExitStatus != "OK" {
		t.Fatalf("release: %s", log)
	}
	if !e.drv.doms["ubuntu2204"].autostart {
		t.Fatal("release did not restore autostart")
	}
	if strings.Join(e.drv.writes, ";") != "setmetadata ubuntu2204;autostart ubuntu2204 false;removemetadata ubuntu2204;autostart ubuntu2204 true" {
		t.Fatalf("writes: %v", e.drv.writes)
	}
}

func TestResumeInterruptedAdoption(t *testing.T) {
	e := newEnv(t)
	e.drv.failMetadata = 1
	if tk, _ := e.task("/nodes/n1/adopt", api.AdoptRequest{Kind: "vm", Name: "ubuntu2204", VMID: 100}); tk.ExitStatus == "OK" {
		t.Fatal("injected failure ignored")
	}
	cfg, err := e.drv.Config(context.Background(), 100)
	if err != nil || cfg.Lock != api.LockAdopt {
		t.Fatalf("interrupted state: %+v %v", cfg, err)
	}
	var plan api.AdoptCandidate
	e.do("POST", "/nodes/n1/adopt", api.AdoptRequest{Kind: "vm", Name: "ubuntu2204", DryRun: true}, &plan)
	if plan.VMID != 100 || plan.Managed || !hasIssue(plan, sevWarning, "did not finish") {
		t.Fatalf("plan: %+v", plan)
	}
	if c := e.do("POST", "/nodes/n1/adopt", api.AdoptRequest{Kind: "vm", Name: "ubuntu2204", VMID: 101, DryRun: true}, &plan); c != 200 || !hasIssue(plan, sevBlocker, "partially adopted") {
		t.Fatalf("other vmid: %+v", plan)
	}
	if tk, log := e.task("/nodes/n1/adopt", api.AdoptRequest{Kind: "vm", Name: "ubuntu2204"}); tk.ExitStatus != "OK" {
		t.Fatalf("resume: %s", log)
	}
	cfg, _ = e.drv.Config(context.Background(), 100)
	if cfg.Lock != "" || readMetadata(e.drv.doms["ubuntu2204"].xml).VMID != 100 {
		t.Fatalf("after resume: %+v", cfg)
	}
}

func TestBlockers(t *testing.T) {
	e := newEnv(t)
	x := fixture(t, "ubuntu2204.inactive.xml")
	e.drv.doms["transient"] = &fakeDom{xml: strings.Replace(x, "ubuntu2204", "transient", 1), state: api.StatusRunning}
	e.drv.doms["blockdev"] = &fakeDom{persistent: true, xml: strings.Replace(strings.Replace(x, "<disk type='file' device='disk'>", "<disk type='block' device='disk'>", 1),
		"<source file='/var/lib/libvirt/images/ubuntu2204.qcow2'/>", "<source dev='/dev/sdz'/>", 1)}
	e.drv.doms["snap"] = &fakeDom{persistent: true, xml: x}
	e.lv.snaps = map[string][2]int{"snap": {2, 1}}
	e.mod.Cluster = nil
	e.drv.doms["foreign"] = &fakeDom{persistent: true, xml: strings.Replace(x, "  </metadata>", "    <archmox:guest xmlns:archmox=\""+hypervisor.MetadataNS+"\"><archmox:vmid>7</archmox:vmid></archmox:guest>\n  </metadata>", 1)}
	e.drv.doms["outside"] = &fakeDom{persistent: true, xml: strings.Replace(x, "/var/lib/libvirt/images/ubuntu2204.qcow2", "/srv/vms/disk.qcow2", 1)}
	cases := map[string]string{"transient": "transient", "blockdev": "block device /dev/sdz", "snap": "external snapshots"}
	for name, want := range cases {
		var plan api.AdoptCandidate
		if c := e.do("POST", "/nodes/n1/adopt", api.AdoptRequest{Kind: "vm", Name: name, DryRun: true}, &plan); c != 200 || !hasIssue(plan, sevBlocker, want) {
			t.Errorf("%s: %d %+v", name, c, plan.Issues)
		}
		if c := e.do("POST", "/nodes/n1/adopt", api.AdoptRequest{Kind: "vm", Name: name}, nil); c != http.StatusConflict {
			t.Errorf("%s adopted despite a blocker: %d", name, c)
		}
	}
	var plan api.AdoptCandidate
	e.do("POST", "/nodes/n1/adopt", api.AdoptRequest{Kind: "vm", Name: "foreign", DryRun: true}, &plan)
	if !hasIssue(plan, sevWarning, "carries archmox metadata (VMID 7)") {
		t.Errorf("foreign metadata: %+v", plan.Issues)
	}
	// Disks outside every storage stay path: volumes unless create_storage.
	e.do("POST", "/nodes/n1/adopt", api.AdoptRequest{Kind: "vm", Name: "outside", DryRun: true}, &plan)
	if plan.Disks[1].VolID != "path:/srv/vms/disk.qcow2" || !hasIssue(plan, sevWarning, "stays a path: volume") {
		t.Errorf("outside: %+v", plan)
	}
	e.do("POST", "/nodes/n1/adopt", api.AdoptRequest{Kind: "vm", Name: "outside", CreateStorage: true, DryRun: true}, &plan)
	if plan.Disks[1].VolID != "adopt-vms:disk.qcow2" || strings.Join(plan.CreateStorages, ",") != "libvirt-images,adopt-vms" {
		t.Errorf("outside with create_storage: %+v %v", plan.Disks, plan.CreateStorages)
	}
	if c := e.do("POST", "/nodes/n1/adopt", api.AdoptRequest{Kind: "vm", Name: "nope", DryRun: true}, nil); c != http.StatusNotFound {
		t.Errorf("unknown domain: %d", c)
	}
	if c := e.do("POST", "/nodes/n1/adopt", api.AdoptRequest{Kind: "ct", Name: "x"}, nil); c != http.StatusBadRequest {
		t.Errorf("bad kind: %d", c)
	}
}

func TestReadMetadata(t *testing.T) {
	x := `<domain><metadata><libosinfo:libosinfo xmlns:libosinfo="http://libosinfo.org/xmlns/libvirt/domain/1.0"/>` +
		`<amx:guest xmlns:amx="` + hypervisor.MetadataNS + `"><amx:vmid>100</amx:vmid><amx:node>omarchyhq</amx:node><amx:cluster>c1</amx:cluster></amx:guest></metadata></domain>`
	if md := readMetadata(x); !md.Present || md.VMID != 100 || md.Node != "omarchyhq" || md.Cluster != "c1" {
		t.Fatalf("%+v", md)
	}
	if md := readMetadata("<domain/>"); md.Present {
		t.Fatal("phantom metadata")
	}
}
