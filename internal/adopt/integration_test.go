// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

//go:build integration

package adopt

// End-to-end adoption against the real libvirt (qemu:///system; ionutz is in
// group libvirt). Run with:
//
//	ARCHMOX_IT=1 go test -tags integration -run TestIntegration -v ./internal/adopt/
//
// Host safety (docs/WORKPLAN.md §1.4): only the throwaway domain
// amx-test-9090 (VMID 9090) and the isolated network amxtest9 (bridge
// amxtbr9, no forward, no physical port) are created, with files under
// /var/lib/archmox-test/adopt-9090; all are removed in cleanup. The test
// domain is the ubuntu2204 fixture with test paths: it keeps virtiofs,
// memfd shared memory, the iTCO watchdog, rng, the guest-agent channel and
// a fixed-port VNC. ubuntu2204, default and sportradar are only read (the
// backup copies every definition), and the test proves they are unchanged.

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	golibvirt "github.com/digitalocean/go-libvirt"

	"archmox.dev/archmox/internal/access"
	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/config"
	"archmox.dev/archmox/internal/events"
	"archmox.dev/archmox/internal/network"
	"archmox.dev/archmox/internal/server"
	"archmox.dev/archmox/internal/storage"
	"archmox.dev/archmox/internal/store"
	"archmox.dev/archmox/internal/tasks"
	"archmox.dev/archmox/internal/vm"
)

const (
	itDomain = "amx-test-9090"
	itVMID   = 9090
	itNet    = "amxtest9"
	itBridge = "amxtbr9"
	itDir    = "/var/lib/archmox-test/adopt-9090"
)

// guard refuses to touch anything that is not a throwaway test object.
func guard(t *testing.T, name string) {
	if !strings.HasPrefix(name, "amx-test-") && !strings.HasPrefix(name, "amxtest") {
		t.Fatalf("refusing to touch %q: not a test object", name)
	}
}

type itEnv struct {
	*env
	l *golibvirt.Libvirt
}

func (e *itEnv) cleanup() {
	guard(e.t, itDomain)
	guard(e.t, itNet)
	if d, err := e.l.DomainLookupByName(itDomain); err == nil {
		_ = e.l.DomainDestroy(d)
		_ = e.l.DomainUndefineFlags(d, golibvirt.DomainUndefineNvram|golibvirt.DomainUndefineSnapshotsMetadata)
	}
	if n, err := e.l.NetworkLookupByName(itNet); err == nil {
		_ = e.l.NetworkDestroy(n)
		_ = e.l.NetworkUndefine(n)
	}
	_ = os.RemoveAll(itDir)
}

func (e *itEnv) dom() golibvirt.Domain {
	d, err := e.l.DomainLookupByName(itDomain)
	if err != nil {
		e.t.Fatal(err)
	}
	return d
}

func (e *itEnv) xml(inactive bool) string {
	var fl golibvirt.DomainXMLFlags
	if inactive {
		fl = golibvirt.DomainXMLInactive
	}
	x, err := e.l.DomainGetXMLDesc(e.dom(), fl)
	if err != nil {
		e.t.Fatal(err)
	}
	return x
}

// runState returns libvirt's domain ID (changes on every start) and state.
func (e *itEnv) runState() (int32, golibvirt.DomainState) {
	d := e.dom()
	st, _, err := e.l.DomainGetState(d, 0)
	if err != nil {
		e.t.Fatal(err)
	}
	return d.ID, golibvirt.DomainState(st)
}

// realObjects snapshots the definitions of the objects this test must
// never change (ubuntu2204, default, sportradar).
func (e *itEnv) realObjects() map[string]string {
	out := map[string]string{}
	doms, _, _ := e.l.ConnectListAllDomains(1, 0)
	for _, d := range doms {
		if strings.HasPrefix(d.Name, "amx-test-") {
			continue
		}
		x, _ := e.l.DomainGetXMLDesc(d, golibvirt.DomainXMLInactive)
		st, _, _ := e.l.DomainGetState(d, 0)
		a, _ := e.l.DomainGetAutostart(d)
		out["domain/"+d.Name] = fmt.Sprintf("id=%d state=%d autostart=%d\n%s", d.ID, st, a, x)
	}
	nets, _, _ := e.l.ConnectListAllNetworks(1, 0)
	for _, n := range nets {
		if strings.HasPrefix(n.Name, "amxtest") {
			continue
		}
		x, _ := e.l.NetworkGetXMLDesc(n, uint32(golibvirt.NetworkXMLInactive))
		act, _ := e.l.NetworkIsActive(n)
		a, _ := e.l.NetworkGetAutostart(n)
		out["network/"+n.Name] = fmt.Sprintf("active=%d autostart=%d\n%s", act, a, x)
	}
	return out
}

func newITEnv(t *testing.T) *itEnv {
	t.Helper()
	if os.Getenv("ARCHMOX_IT") == "" {
		t.Skip("set ARCHMOX_IT=1 to run against the real libvirt")
	}
	if st, err := os.Stat("/var/lib/archmox-test"); err != nil || !st.IsDir() {
		t.Skip("/var/lib/archmox-test missing (sudo mkdir -p /var/lib/archmox-test && sudo chown $USER /var/lib/archmox-test)")
	}
	h := NewHost("").(*lvHost)
	l, err := h.conn()
	if err != nil {
		t.Skipf("libvirt not reachable: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	cfg := config.Defaults()
	cfg.Node.Name = "ittest"
	cfg.Node.VMIDRange = [2]int{9000, 9099}
	cfg.Paths.StateDir = t.TempDir()
	cfg.Libvirt.BackupDir = filepath.Join(cfg.Paths.StateDir, "backup", "libvirt-xml")
	cfg.Libvirt.DomainPrefix = "amx-test-"
	off := false
	cfg.Network.UFWAllowBridges = &off

	st := store.NewMemory()
	bus := events.NewBus()
	tm, err := tasks.Open(tasks.Options{Dir: filepath.Join(cfg.Paths.StateDir, "tasks"), Node: cfg.Node.Name, Store: st, Events: bus, Log: slog.Default()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tm.Close(context.Background()) })

	acc := access.NewModule()
	stMod := storage.NewModule()
	nwMod := network.NewModuleWith(network.Options{Libvirt: network.NewLibvirt(""), Backend: nopBackend{}, Runner: nopNetRunner{}, StateDir: t.TempDir()})
	vmMod := vm.NewModule(stMod.Manager(), nwMod.Resolver(), nil)
	mod := NewModule(vmMod.Driver(), stMod.Manager(), nwMod.Resolver(), nil)
	mod.Host = h
	srv := server.New(&server.Deps{Config: cfg, Node: cfg.Node.Name, Store: st, Tasks: tm, Events: bus, RBAC: acc, Log: slog.Default()},
		acc, stMod, nwMod, vmMod, mod)
	if err := srv.Init(ctx); err != nil {
		t.Fatal(err)
	}
	if err := vmMod.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = vmMod.Stop(context.Background()) })
	e := &itEnv{env: &env{t: t, srv: srv, tm: tm, st: st, mod: mod, stMgr: stMod.Manager()}, l: l}
	e.cleanup()
	t.Cleanup(e.cleanup)
	return e
}

// setup creates the test network and the running test domain.
func (e *itEnv) setup(withMetadata bool) {
	t := e.t
	if err := os.MkdirAll(filepath.Join(itDir, "share"), 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("qemu-img", "create", "-f", "qcow2", filepath.Join(itDir, "amx9090.qcow2"), "64M").CombinedOutput(); err != nil {
		t.Fatalf("qemu-img: %v %s", err, out)
	}
	if err := os.WriteFile(filepath.Join(itDir, "amx9090-seed.iso"), make([]byte, 1<<20), 0o644); err != nil {
		t.Fatal(err)
	}
	nx := fmt.Sprintf("<network><name>%s</name><bridge name='%s' stp='on' delay='0'/><ip address='10.250.99.1' netmask='255.255.255.0'/></network>", itNet, itBridge)
	n, err := e.l.NetworkDefineXML(nx)
	if err != nil {
		t.Fatalf("define %s: %v", itNet, err)
	}
	if err := e.l.NetworkCreate(n); err != nil {
		t.Fatalf("start %s: %v", itNet, err)
	}
	r := strings.NewReplacer(
		"<name>ubuntu2204</name>", "<name>"+itDomain+"</name>",
		"  <uuid>b40fabd1-7ac3-48a3-8cf8-481a558605a2</uuid>\n", "",
		"16777216", "262144",
		"<vcpu placement='static'>8</vcpu>", "<vcpu placement='static'>1</vcpu>",
		"/var/lib/libvirt/images/ubuntu2204.qcow2", filepath.Join(itDir, "amx9090.qcow2"),
		"/var/lib/libvirt/images/ubuntu2204-seed.iso", filepath.Join(itDir, "amx9090-seed.iso"),
		"/home/ionutz/Nextcloud", filepath.Join(itDir, "share"),
		"network='default'", "network='"+itNet+"'",
		"52:54:00:27:d7:c8", "52:54:00:a0:90:90",
		"port='5900'", "port='5990'",
	)
	dx := r.Replace(fixture(t, "ubuntu2204.inactive.xml"))
	if !withMetadata {
		i, j := strings.Index(dx, "  <metadata>"), strings.Index(dx, "</metadata>\n")
		dx = dx[:i] + dx[j+len("</metadata>\n"):]
	}
	for _, bad := range []string{"ubuntu2204", "/var/lib/libvirt/images", "Nextcloud", "'default'"} {
		if strings.Contains(dx, bad) {
			t.Fatalf("test domain XML still references %s", bad)
		}
	}
	d, err := e.l.DomainDefineXML(dx)
	if err != nil {
		t.Fatalf("define %s: %v", itDomain, err)
	}
	if err := e.l.DomainSetAutostart(d, 1); err != nil { // like ubuntu2204
		t.Fatal(err)
	}
	if err := e.l.DomainCreate(d); err != nil {
		t.Fatalf("start %s: %v", itDomain, err)
	}
}

func TestIntegrationAdoptRelease(t *testing.T) {
	e := newITEnv(t)
	real0 := e.realObjects()
	e.setup(true)

	inactive0, live0 := e.xml(true), e.xml(false)
	id0, st0 := e.runState()
	if st0 != golibvirt.DomainRunning {
		t.Fatalf("test domain not running: %d", st0)
	}

	// Dry run.
	var plan api.AdoptCandidate
	req := api.AdoptRequest{Kind: "vm", Name: itDomain, VMID: itVMID, CreateStorage: true, DryRun: true}
	if c := e.do("POST", "/nodes/ittest/adopt", req, &plan); c != 200 {
		t.Fatalf("plan: %d", c)
	}
	t.Logf("plan: vmid %d disks %+v nets %+v creates %v %v", plan.VMID, plan.Disks, plan.Nets, plan.CreateStorages, plan.RegisterNetworks)
	for _, i := range plan.Issues {
		t.Logf("  %s: %s", i.Severity, i.Message)
	}
	if plan.VMID != itVMID || len(blockers(plan.Issues)) != 0 || plan.Config == nil || !plan.Config.Memory.Shared || plan.Config.Display.VNCListen != "127.0.0.1:5990" {
		t.Fatalf("plan: %+v", plan)
	}
	for _, sub := range []string{"virtiofs", "watchdog itco", "rng virtio"} {
		if !hasIssue(plan, sevInfo, sub) {
			t.Errorf("plan lacks info %q", sub)
		}
	}
	if d := plan.Disks; len(d) != 2 || d[0].VolID != "adopt-adopt-9090:amx9090-seed.iso" || d[1].VolID != "adopt-adopt-9090:amx9090.qcow2" {
		t.Errorf("disks: %+v", d)
	}
	if e.xml(true) != inactive0 {
		t.Fatal("dry run changed the domain")
	}

	// Adopt the network, then the domain.
	if tk, log := e.task("/nodes/ittest/adopt", api.AdoptRequest{Kind: "network", Name: itNet}); tk.ExitStatus != "OK" {
		t.Fatalf("adopt network: %+v\n%s", tk, log)
	}
	req.DryRun = false
	tk, log := e.task("/nodes/ittest/adopt", req)
	t.Logf("adopt task log:\n%s", log)
	if tk.ExitStatus != "OK" {
		t.Fatalf("adopt: %+v", tk)
	}
	if !strings.Contains(log, "verified: the persistent XML differs from the original only by the archmox metadata element") {
		t.Error("task did not verify the XML")
	}

	// Still the same running QEMU; XML differs only by metadata.
	if id, st := e.runState(); id != id0 || st != golibvirt.DomainRunning {
		t.Fatalf("domain restarted or stopped: id %d->%d state %d", id0, id, st)
	}
	inactive1, live1 := e.xml(true), e.xml(false)
	if StripMetadata(inactive1) != inactive0 {
		t.Fatalf("persistent XML changed beyond metadata:\n%s", inactive1)
	}
	if StripMetadata(live1) != live0 {
		t.Fatalf("live XML changed beyond metadata:\n%s", live1)
	}
	for _, x := range []string{inactive1, live1} {
		if md := readMetadata(x); md.VMID != itVMID || md.Node != "ittest" {
			t.Fatalf("metadata: %+v", md)
		}
	}
	if a, _ := e.l.DomainGetAutostart(e.dom()); a != 1 {
		t.Fatal("autostart changed")
	}

	// The vm module sees the adopted guest.
	var cfg api.VMConfig
	if c := e.do("GET", fmt.Sprintf("/nodes/ittest/qemu/%d/config", itVMID), nil, &cfg); c != 200 {
		t.Fatalf("config: %d", c)
	}
	if !cfg.Libvirt.Adopted || cfg.Libvirt.DomainName != itDomain || cfg.Lock != "" || cfg.Nets["net0"].Network != itNet ||
		cfg.Disks["virtio0"].Volume != "adopt-adopt-9090:amx9090.qcow2" || !cfg.Boot.OnBoot || !cfg.Memory.Shared {
		t.Fatalf("config: %+v", cfg)
	}
	var status map[string]any
	if c := e.do("GET", fmt.Sprintf("/nodes/ittest/qemu/%d/status/current", itVMID), nil, &status); c != 200 || status["status"] != "running" {
		t.Fatalf("status: %d %v", c, status)
	}
	var res ScanResult
	e.do("GET", "/nodes/ittest/adopt/scan", nil, &res)
	for _, c := range res.Candidates {
		if c.Name == itDomain && (!c.Managed || c.VMID != itVMID) || c.Name == itNet && !c.Managed {
			t.Errorf("scan: %+v", c)
		}
	}
	var backups []BackupInfo
	if c := e.do("GET", "/nodes/ittest/adopt/backups", nil, &backups); c != 200 || len(backups) != 2 {
		t.Fatalf("backups: %+v", backups)
	}
	if b, _ := os.ReadFile(filepath.Join(backups[0].Dir, "domain-"+itDomain+".inactive.xml")); string(b) != inactive0 {
		t.Fatal("backup is not the original persistent XML")
	}
	cmd := exec.Command("sha256sum", "-c", "--quiet", "SHA256SUMS")
	cmd.Dir = backups[0].Dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("SHA256SUMS: %v %s", err, out)
	}

	// Release: byte-identical XML, still the same running QEMU.
	tk, log = e.task("/nodes/ittest/adopt/release", map[string]any{"vmid": itVMID})
	t.Logf("release task log:\n%s", log)
	if tk.ExitStatus != "OK" {
		t.Fatalf("release: %+v", tk)
	}
	if got := e.xml(true); got != inactive0 {
		t.Fatalf("persistent XML after release is not byte-identical:\n%s", got)
	}
	if got := e.xml(false); got != live0 {
		t.Fatalf("live XML after release is not byte-identical:\n%s", got)
	}
	if id, st := e.runState(); id != id0 || st != golibvirt.DomainRunning {
		t.Fatalf("domain restarted or stopped: id %d->%d state %d", id0, id, st)
	}
	if tk, log := e.task("/nodes/ittest/adopt/release", map[string]any{"network": itNet}); tk.ExitStatus != "OK" {
		t.Fatalf("release network: %s", log)
	}
	for _, p := range []string{"/guests/", "/network/", "/storage/", "/adopt/", "/cluster/vmids/"} {
		if k := e.keys(p); len(k) != 0 {
			t.Errorf("keys left under %s: %v", p, k)
		}
	}
	if c := e.do("GET", fmt.Sprintf("/nodes/ittest/qemu/%d/config", itVMID), nil, nil); c != http.StatusNotFound {
		t.Errorf("config after release: %d", c)
	}
	// The real objects were never changed.
	real1 := e.realObjects()
	for k, v := range real0 {
		if real1[k] != v {
			t.Errorf("%s changed during the test", k)
		}
	}
	if len(real1) != len(real0) {
		t.Errorf("libvirt objects appeared/disappeared: %d -> %d", len(real0), len(real1))
	}
}

// A domain without any <metadata> element, adopted in one step (the VM
// adoption registers its network) with handover_autostart: release must
// restore autostart, unregister the network and still leave the XML
// byte-identical (libvirt drops the then-empty <metadata> again).
func TestIntegrationAdoptNoMetadataHandover(t *testing.T) {
	e := newITEnv(t)
	real0 := e.realObjects()
	e.setup(false)
	inactive0, live0 := e.xml(true), e.xml(false)
	if strings.Contains(inactive0, "<metadata") {
		t.Fatal("test domain has metadata")
	}
	id0, _ := e.runState()

	tk, log := e.task("/nodes/ittest/adopt", api.AdoptRequest{Kind: "vm", Name: itDomain, HandOverAutostart: true})
	t.Logf("adopt task log:\n%s", log)
	if tk.ExitStatus != "OK" {
		t.Fatalf("adopt: %+v", tk)
	}
	if a, _ := e.l.DomainGetAutostart(e.dom()); a != 0 {
		t.Fatal("autostart not handed over")
	}
	if !strings.Contains(log, "verified: the persistent XML differs from the original only by the archmox metadata element") {
		t.Error("task did not verify the XML")
	}
	if x := e.xml(true); StripMetadata(x) != inactive0 || !strings.Contains(x, "<metadata>") {
		t.Fatalf("persistent XML changed beyond metadata:\n%s", x)
	}
	if StripMetadata(e.xml(false)) != live0 {
		t.Fatal("live XML changed beyond metadata")
	}
	var cfg api.VMConfig
	e.do("GET", "/nodes/ittest/qemu/9000/config", nil, &cfg)
	if cfg.VMID != 9000 || !cfg.Boot.OnBoot || cfg.Nets["net0"].Network != itNet || cfg.Disks["virtio0"].Volume != "path:"+filepath.Join(itDir, "amx9090.qcow2") {
		t.Fatalf("config: %+v", cfg)
	}
	if id, st := e.runState(); id != id0 || st != golibvirt.DomainRunning {
		t.Fatalf("domain restarted: %d->%d %d", id0, id, st)
	}
	tk, log = e.task("/nodes/ittest/adopt/release", map[string]any{"vmid": 9000})
	t.Logf("release task log:\n%s", log)
	if tk.ExitStatus != "OK" {
		t.Fatalf("release: %+v", tk)
	}
	if a, _ := e.l.DomainGetAutostart(e.dom()); a != 1 {
		t.Fatal("autostart not restored")
	}
	if got := e.xml(true); got != inactive0 {
		t.Fatalf("persistent XML after release is not byte-identical:\n%s", got)
	}
	if got := e.xml(false); got != live0 {
		t.Fatalf("live XML after release is not byte-identical:\n%s", got)
	}
	if id, st := e.runState(); id != id0 || st != golibvirt.DomainRunning {
		t.Fatalf("domain restarted: %d->%d %d", id0, id, st)
	}
	for _, p := range []string{"/guests/", "/network/", "/storage/", "/adopt/", "/cluster/vmids/"} {
		if k := e.keys(p); len(k) != 0 {
			t.Errorf("keys left under %s: %v", p, k)
		}
	}
	real1 := e.realObjects()
	for k, v := range real0 {
		if real1[k] != v {
			t.Errorf("%s changed during the test", k)
		}
	}
}
