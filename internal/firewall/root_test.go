// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

//go:build root

// Root test: loads the archmox firewall into the test tables
// "inet archmox_test" / "bridge archmox_test" with a permissive input
// policy, then removes them. No other table may change.
//
//	go test -c -tags root -o /tmp/amx-fw.test ./internal/firewall
//	sudo /tmp/amx-fw.test -test.v -test.run Root
package firewall

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"

	"archmox.dev/archmox/internal/access"
	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/server"
	"archmox.dev/archmox/internal/store"
)

func nftTables(t *testing.T) string {
	out, err := exec.Command("nft", "list", "tables").CombinedOutput()
	if err != nil {
		t.Fatalf("nft list tables: %v %s", err, out)
	}
	return string(out)
}

func dropTestTables() {
	for _, f := range []string{"inet", "bridge"} {
		_ = exec.Command("nft", "delete", "table", f, "archmox_test").Run()
	}
}

func TestRootFirewallLoadAndRemove(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}
	dropTestTables()
	t.Cleanup(dropTestTables)
	before := nftTables(t)
	if strings.Contains(before, "archmox") {
		t.Fatalf("archmox tables present before the test:\n%s", before)
	}
	st := store.NewMemory()
	on := true
	m := NewModuleWith(Options{Table: "archmox_test", Enabled: &on, ManagementCIDRs: []string{"100.64.0.0/10", "fd7a:115c:a1e0::/48"},
		GuestNICs: func(context.Context) (map[int][]GuestNIC, error) {
			return map[int][]GuestNIC{9099: {{Slot: "net0", Iface: "tap9099i0", Firewall: true}}}, nil
		}})
	acc := access.NewModule()
	srv := server.New(&server.Deps{Node: "n1", Store: st, RBAC: acc}, acc, m)
	if err := srv.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	e := &fwEnv{t: t, srv: srv, m: m, st: st}
	e.call("POST", "/cluster/firewall/ipset", map[string]any{"name": "amxtest", "entries": []api.IPSetEntry{{CIDR: "10.250.98.0/24"}, {CIDR: "10.250.98.7", NoMatch: true}}}, nil)
	e.call("POST", "/cluster/firewall/groups", map[string]any{"group": "amxtest", "rules": []api.FirewallRule{{Type: "in", Action: "DROP", Source: "+amxtest", Enable: true}}}, nil)
	e.call("POST", "/cluster/firewall/rules", api.FirewallRule{Type: "group", Action: "amxtest", Enable: true}, nil)
	e.call("POST", "/nodes/n1/firewall/rules", api.FirewallRule{Type: "in", Action: "DROP", Source: "10.250.99.0/24", Log: "info", Enable: true}, nil)
	e.call("PUT", "/nodes/n1/qemu/9099/firewall/options", api.FirewallOptions{Enable: true}, nil)
	e.call("POST", "/nodes/n1/qemu/9099/firewall/rules", api.FirewallRule{Type: "in", Action: "ACCEPT", Macro: "SSH", Iface: "net0", Enable: true}, nil)
	// permissive policies: the test must not affect real traffic
	if c := e.call("PUT", "/cluster/firewall/options", api.FirewallOptions{Enable: true, PolicyIn: "ACCEPT", PolicyOut: "ACCEPT"}, nil); c != 200 {
		t.Fatalf("enable: %d", c)
	}
	loaded := nftTables(t)
	for _, want := range []string{"table inet archmox_test", "table bridge archmox_test"} {
		if !strings.Contains(loaded, want) {
			t.Fatalf("%s not loaded:\n%s", want, loaded)
		}
	}
	out, _ := exec.Command("nft", "list", "table", "inet", "archmox_test").CombinedOutput()
	if !strings.Contains(string(out), "10.250.99.0/24") || !strings.Contains(string(out), "@ipset_amxtest_v4") {
		t.Fatalf("ruleset:\n%s", out)
	}
	// reload is idempotent (atomic replace)
	if err := m.Reload(context.Background()); err != nil {
		t.Fatal(err)
	}
	if c := e.call("PUT", "/cluster/firewall/options", api.FirewallOptions{Enable: false}, nil); c != 200 {
		t.Fatalf("disable: %d", c)
	}
	if after := nftTables(t); after != before {
		t.Fatalf("nft tables changed:\n--- before\n%s--- after\n%s", before, after)
	}
}
