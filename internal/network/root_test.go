// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

//go:build root

// Root tests against the live host (WORKPLAN §1.4): only amxtbr*/amxtest*
// interfaces and archmox-amxt* NM connections are created, and everything
// is removed in cleanup. Build as the user and run the binary with sudo:
//
//	go test -c -tags root -o /tmp/amx-net.test ./internal/network
//	sudo /tmp/amx-net.test -test.v -test.run Root
package network

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"archmox.dev/archmox/internal/access"
	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/config"
	"archmox.dev/archmox/internal/server"
	"archmox.dev/archmox/internal/store"
	"archmox.dev/archmox/internal/tasks"
)

func sh(t *testing.T, name string, args ...string) string {
	t.Helper()
	out, err := exec.Command(name, args...).CombinedOutput()
	if err != nil {
		t.Logf("%s %v: %v: %s", name, args, err, out)
	}
	return string(out)
}

// protectedSnapshot captures state that must never change.
func protectedSnapshot(t *testing.T) string {
	var sb strings.Builder
	sb.WriteString(sh(t, "nmcli", "-t", "-f", "NAME,UUID,TYPE,DEVICE", "con", "show"))
	sb.WriteString(sh(t, "ip", "-br", "addr", "show", "enp86s0"))
	sb.WriteString(sh(t, "ip", "route", "show", "default"))
	sb.WriteString(sh(t, "virsh", "-c", "qemu:///system", "net-list", "--all"))
	// strip test connections (they come and go)
	var keep []string
	for _, l := range strings.Split(sb.String(), "\n") {
		if strings.Contains(l, "amxt") {
			continue
		}
		keep = append(keep, l)
	}
	return strings.Join(keep, "\n")
}

func rootCleanup(t *testing.T) {
	out := sh(t, "nmcli", "-t", "-f", "NAME", "con", "show")
	for _, n := range strings.Split(out, "\n") {
		if strings.HasPrefix(n, "archmox-amxt") {
			sh(t, "nmcli", "con", "delete", n)
		}
	}
	links := sh(t, "ip", "-o", "link", "show")
	for _, l := range strings.Split(links, "\n") {
		fs := strings.Fields(l)
		if len(fs) < 2 {
			continue
		}
		name := strings.TrimSuffix(fs[1], ":")
		name, _, _ = strings.Cut(name, "@")
		if strings.HasPrefix(name, "amxtbr") || strings.HasPrefix(name, "amxtest") || strings.HasPrefix(name, "amxtbond") {
			sh(t, "ip", "link", "delete", name)
		}
	}
	for _, tool := range []string{"iptables", "ip6tables"} {
		rules := sh(t, tool, "-w", "5", "-S", "DOCKER-USER")
		for br, specs := range archmoxRules(rules) {
			if !strings.HasPrefix(br, "amxt") {
				continue
			}
			for _, s := range specs {
				sh(t, tool, append([]string{"-w", "5", "-D", "DOCKER-USER"}, s...)...)
			}
		}
	}
	nets := sh(t, "virsh", "-c", "qemu:///system", "net-list", "--all", "--name")
	for _, n := range strings.Split(nets, "\n") {
		n = strings.TrimSpace(n)
		if strings.HasPrefix(n, "amxtest") {
			sh(t, "virsh", "-c", "qemu:///system", "net-destroy", n)
			sh(t, "virsh", "-c", "qemu:///system", "net-undefine", n)
		}
	}
}

func rootEnv(t *testing.T) (*server.Server, *Module, *tasks.LocalManager) {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}
	rootCleanup(t)
	before := protectedSnapshot(t)
	t.Cleanup(func() {
		rootCleanup(t)
		if after := protectedSnapshot(t); after != before {
			t.Errorf("protected host state changed:\n--- before\n%s\n--- after\n%s", before, after)
		}
	})
	st := store.NewMemory()
	tm, err := tasks.Open(tasks.Options{Dir: t.TempDir(), Node: "n1", Store: st, Log: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { tm.Close(context.Background()) })
	cfg := config.Defaults()
	cfg.Node.Name = "n1"
	cfg.Paths.StateDir = t.TempDir()
	off := false
	cfg.Network.UFWAllowBridges = &off // never touch the host's ufw rules (WORKPLAN §1.4)
	m := NewModuleWith(Options{StateDir: t.TempDir()})
	acc := access.NewModule()
	srv := server.New(&server.Deps{Config: cfg, Node: "n1", Store: st, Tasks: tm, RBAC: acc}, acc, m)
	if err := srv.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	be, err := m.hostBackend(context.Background())
	if err != nil || be.Name() != "networkmanager" {
		t.Fatalf("backend: %v %v", be, err)
	}
	return srv, m, tm
}

func rcall(t *testing.T, srv *server.Server, method, path string, body any, out any) int {
	e := &env{t: t, srv: srv}
	return e.call(method, path, body, out)
}

func nmHas(t *testing.T, name string) bool {
	out := sh(t, "nmcli", "-t", "-f", "NAME", "con", "show")
	for _, n := range strings.Split(out, "\n") {
		if n == name {
			return true
		}
	}
	return false
}

func dockerUser(t *testing.T) string { return sh(t, "iptables", "-w", "5", "-S", "DOCKER-USER") }

func TestRootNMBridgeApplyConfirm(t *testing.T) {
	srv, _, tm := rootEnv(t)
	du := dockerUser(t)
	if c := rcall(t, srv, "POST", "/nodes/n1/network", map[string]any{"id": "amxtbr0", "type": "bridge", "method": "static", "cidr": "10.250.0.1/24"}, nil); c != 200 {
		t.Fatalf("create: %d", c)
	}
	var ap api.NetworkApply
	if c := rcall(t, srv, "POST", "/nodes/n1/network/apply", map[string]any{"timeout": 30}, &ap); c != 200 {
		t.Fatalf("apply: %d", c)
	}
	t.Logf("apply: %+v", ap)
	if !nmHas(t, "archmox-amxtbr0") {
		t.Fatal("NM connection archmox-amxtbr0 missing")
	}
	if out := sh(t, "ip", "-br", "addr", "show", "amxtbr0"); !strings.Contains(out, "10.250.0.1/24") {
		t.Fatalf("amxtbr0 address: %s", out)
	}
	if out := dockerUser(t); !strings.Contains(out, "archmox:amxtbr0") {
		t.Fatalf("DOCKER-USER rule missing:\n%s", out)
	}
	if c := rcall(t, srv, "POST", "/nodes/n1/network/confirm", map[string]any{"apply_id": ap.ApplyID}, nil); c != 204 {
		t.Fatalf("confirm: %d", c)
	}
	if task, _ := tm.Wait(context.Background(), ap.UPID); task.ExitStatus != "OK" {
		t.Fatalf("task: %+v", task)
	}
	if !nmHas(t, "archmox-amxtbr0") {
		t.Fatal("connection gone after confirm")
	}
	// delete again through the API
	if c := rcall(t, srv, "DELETE", "/nodes/n1/network/amxtbr0", nil, nil); c != 204 {
		t.Fatalf("delete: %d", c)
	}
	if c := rcall(t, srv, "POST", "/nodes/n1/network/apply", map[string]any{"timeout": 0}, &ap); c != 200 {
		t.Fatalf("apply delete: %d", c)
	}
	if nmHas(t, "archmox-amxtbr0") {
		t.Fatal("connection still present after delete")
	}
	if after := dockerUser(t); after != du {
		t.Fatalf("DOCKER-USER changed:\n--- before\n%s--- after\n%s", du, after)
	}
}

func TestRootNMRevertOnTimeout(t *testing.T) {
	srv, _, tm := rootEnv(t)
	du := dockerUser(t)
	rcall(t, srv, "POST", "/nodes/n1/network", map[string]any{"id": "amxtbr1", "type": "bridge", "method": "static", "cidr": "10.250.1.1/24"}, nil)
	var ap api.NetworkApply
	if c := rcall(t, srv, "POST", "/nodes/n1/network/apply", map[string]any{"timeout": 10}, &ap); c != 200 {
		t.Fatalf("apply: %d", c)
	}
	if !nmHas(t, "archmox-amxtbr1") {
		t.Fatal("not applied")
	}
	start := time.Now()
	task, _ := tm.Wait(context.Background(), ap.UPID)
	t.Logf("reverted after %s: %s", time.Since(start).Round(time.Second), task.ExitStatus)
	if nmHas(t, "archmox-amxtbr1") {
		t.Fatal("connection not reverted")
	}
	time.Sleep(time.Second)
	if _, err := os.Stat("/sys/class/net/amxtbr1"); err == nil {
		t.Fatal("link amxtbr1 still present")
	}
	if after := dockerUser(t); after != du {
		t.Fatalf("DOCKER-USER not restored:\n%s", after)
	}
	var l []api.NetworkConfig
	rcall(t, srv, "GET", "/nodes/n1/network", nil, &l)
	for _, n := range l {
		if n.ID == "amxtbr1" && !n.Pending {
			t.Fatal("change should be pending again")
		}
	}
}

// Bond of dummy NICs in a VLAN-aware bridge, then an unconfirmed change to
// the existing bond: the NM checkpoint path must restore the old state.
func TestRootNMBondBridgeVLANCheckpoint(t *testing.T) {
	srv, _, tm := rootEnv(t)
	for _, d := range []string{"amxtest1", "amxtest2"} {
		sh(t, "ip", "link", "add", d, "type", "dummy")
	}
	time.Sleep(500 * time.Millisecond)
	for _, b := range []map[string]any{
		{"id": "amxtbond0", "type": "bond", "slaves": []string{"amxtest1", "amxtest2"}, "bond_mode": "active-backup"},
		{"id": "amxtbr2", "type": "bridge", "bridge_ports": []string{"amxtbond0"}, "vlan_aware": true, "method": "static", "cidr": "10.250.2.1/24"},
		{"id": "amxtbr2.30", "type": "vlan", "vlan_raw_device": "amxtbr2", "vlan_id": 30, "method": "static", "cidr": "10.250.30.1/24"},
	} {
		if c := rcall(t, srv, "POST", "/nodes/n1/network", b, nil); c != 200 {
			t.Fatalf("create %v: %d", b["id"], c)
		}
	}
	var ap api.NetworkApply
	if c := rcall(t, srv, "POST", "/nodes/n1/network/apply", map[string]any{"timeout": 0}, &ap); c != 200 {
		t.Fatalf("apply: %d", c)
	}
	if m := sh(t, "cat", "/sys/class/net/amxtest1/master/uevent"); !strings.Contains(m, "amxtbond0") {
		t.Fatalf("amxtest1 not enslaved: %s", m)
	}
	if m := sh(t, "cat", "/sys/class/net/amxtbond0/master/uevent"); !strings.Contains(m, "amxtbr2") {
		t.Fatalf("bond not in bridge: %s", m)
	}
	if out := sh(t, "ip", "-br", "addr", "show", "amxtbr2.30"); !strings.Contains(out, "10.250.30.1/24") {
		t.Fatalf("vlan: %s", out)
	}
	mode := func() string { return strings.TrimSpace(sh(t, "cat", "/sys/class/net/amxtbond0/bonding/mode")) }
	if !strings.HasPrefix(mode(), "active-backup") {
		t.Fatalf("mode %s", mode())
	}
	// unconfirmed change of an existing interface -> NM checkpoint + restore
	if c := rcall(t, srv, "PUT", "/nodes/n1/network/amxtbond0", map[string]any{"bond_mode": "balance-rr"}, nil); c != 200 {
		t.Fatalf("update: %d", c)
	}
	if c := rcall(t, srv, "POST", "/nodes/n1/network/apply", map[string]any{"timeout": 8}, &ap); c != 200 {
		t.Fatalf("apply update: %d", c)
	}
	if !strings.HasPrefix(mode(), "balance-rr") {
		t.Fatalf("update not applied: %s", mode())
	}
	task, _ := tm.Wait(context.Background(), ap.UPID)
	t.Logf("task: %s", task.ExitStatus)
	time.Sleep(2 * time.Second)
	if !strings.HasPrefix(mode(), "active-backup") {
		t.Fatalf("bond mode not restored: %s", mode())
	}
	if m := sh(t, "cat", "/sys/class/net/amxtest1/master/uevent"); !strings.Contains(m, "amxtbond0") {
		t.Fatalf("slave lost after revert: %s", m)
	}
	out := sh(t, "nmcli", "-g", "bond.options", "con", "show", "archmox-amxtbond0")
	if !strings.Contains(out, "active-backup") {
		t.Fatalf("NM settings not restored: %s", out)
	}
	// tear down through the API
	rcall(t, srv, "DELETE", "/nodes/n1/network", nil, nil) // drop the re-pended update
	for _, id := range []string{"amxtbr2.30", "amxtbr2", "amxtbond0"} {
		if c := rcall(t, srv, "DELETE", "/nodes/n1/network/"+id, nil, nil); c != 204 {
			t.Fatalf("delete %s: %d", id, c)
		}
	}
	if c := rcall(t, srv, "POST", "/nodes/n1/network/apply", map[string]any{"timeout": 0}, &ap); c != 200 {
		t.Fatalf("apply delete: %d", c)
	}
	for _, n := range []string{"archmox-amxtbond0", "archmox-amxtbr2", "archmox-amxtbr2.30", "archmox-amxtbond0-port-amxtest1"} {
		if nmHas(t, n) {
			t.Errorf("%s still present", n)
		}
	}
}

func TestRootLibvirtIsolatedNetwork(t *testing.T) {
	srv, m, _ := rootEnv(t)
	body := map[string]any{"id": "amxtest0", "type": "libvirt", "libvirt": map[string]any{"bridge": "amxtbr5", "forward": "isolated", "cidr": "10.250.5.1/24", "dhcp_range": []string{"10.250.5.10", "10.250.5.99"}}}
	var c0 api.NetworkConfig
	if c := rcall(t, srv, "POST", "/nodes/n1/network", body, &c0); c != 200 {
		t.Fatalf("create: %d", c)
	}
	if !c0.Active || c0.Libvirt == nil || c0.Libvirt.Bridge != "amxtbr5" {
		t.Fatalf("created: %+v", c0)
	}
	var leases []Lease
	if c := rcall(t, srv, "GET", "/nodes/n1/network/amxtest0/leases", nil, &leases); c != 200 {
		t.Fatalf("leases: %d", c)
	}
	att, err := m.Resolve(context.Background(), "amxtest0")
	if err != nil || att.Bridge != "amxtbr5" {
		t.Fatalf("resolve: %+v %v", att, err)
	}
	var res map[string]any
	if c := rcall(t, srv, "PUT", "/nodes/n1/network/amxtest0", map[string]any{"libvirt": map[string]any{"dhcp_range": []string{"10.250.5.20", "10.250.5.40"}}}, &res); c != 200 || res["changed"] != true {
		t.Fatalf("update: %d %v", c, res)
	}
	if x := sh(t, "virsh", "-c", "qemu:///system", "net-dumpxml", "amxtest0"); !strings.Contains(x, "10.250.5.20") || !strings.Contains(x, MetadataNS) {
		t.Fatalf("libvirt XML: %s", x)
	}
	if c := rcall(t, srv, "DELETE", "/nodes/n1/network/amxtest0", nil, nil); c != 204 {
		t.Fatalf("delete: %d", c)
	}
	if out := sh(t, "virsh", "-c", "qemu:///system", "net-list", "--all", "--name"); strings.Contains(out, "amxtest0") {
		t.Fatal("not undefined")
	}
}

// Read-only acceptance: the live host's networks are listed and nothing changes.
func TestRootListReadOnly(t *testing.T) {
	srv, _, _ := rootEnv(t)
	var l []api.NetworkConfig
	if c := rcall(t, srv, "GET", "/nodes/n1/network", nil, &l); c != 200 {
		t.Fatalf("list: %d", c)
	}
	got := map[string]api.NetworkConfig{}
	for _, n := range l {
		got[n.ID] = n
	}
	b, _ := json.MarshalIndent(l, "", " ")
	t.Logf("%s", b)
	if got["enp86s0"].Type != api.NetPhysical || got["default"].Type != api.NetLibvirt || got["sportradar"].Type != api.NetLibvirt {
		t.Fatalf("missing entries: %v", got)
	}
	// Validation only (never applied): the uplink cannot be enslaved
	// without takeover; the refusal names its NM connection.
	e := &env{t: t, srv: srv}
	req := map[string]any{"id": "amxtbr9", "type": "bridge", "bridge_ports": []string{"enp86s0"}}
	if c := e.call("POST", "/nodes/n1/network", req, nil); c != 422 {
		t.Fatalf("uplink port accepted: %d", c)
	}
	var after []api.NetworkConfig
	rcall(t, srv, "GET", "/nodes/n1/network", nil, &after)
	for _, n := range after {
		if n.ID == "amxtbr9" {
			t.Fatal("refused bridge was stored")
		}
	}
}
