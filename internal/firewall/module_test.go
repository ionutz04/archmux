// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package firewall

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"

	"archmox.dev/archmox/internal/access"
	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/auth"
	"archmox.dev/archmox/internal/server"
	"archmox.dev/archmox/internal/store"
)

// fakeNft records nft invocations and tracks whether our tables exist.
type fakeNft struct {
	mu      sync.Mutex
	scripts []string
	present bool
}

func (f *fakeNft) Run(_ context.Context, stdin []byte, name string, args ...string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case name == "nft" && len(args) == 2 && args[0] == "list":
		out := "table ip filter\ntable ip nat\n"
		if f.present {
			out += "table inet archmox_test\ntable bridge archmox_test\n"
		}
		return []byte(out), nil
	case name == "nft" && args[0] == "-c":
		return nil, nil
	case name == "nft" && args[0] == "-f":
		s := string(stdin)
		f.scripts = append(f.scripts, s)
		f.present = strings.Contains(s, "table inet archmox_test {")
		return nil, nil
	case name == "journalctl":
		return []byte("2026-11-26T10:00:00+0100 host kernel: archmox-fw: cluster in DROP IN=enp86s0 SRC=10.250.99.1\n"), nil
	}
	return nil, nil
}

func (f *fakeNft) last() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.scripts) == 0 {
		return ""
	}
	return f.scripts[len(f.scripts)-1]
}

type fwEnv struct {
	t   *testing.T
	srv *server.Server
	m   *Module
	nft *fakeNft
	st  store.Store
}

func newFwEnv(t *testing.T, enabled bool) *fwEnv {
	st := store.NewMemory()
	nft := &fakeNft{}
	on := enabled
	m := NewModuleWith(Options{Table: "archmox_test", Runner: nft, Enabled: &on, ManagementCIDRs: []string{"100.64.0.0/10"}})
	acc := access.NewModule()
	srv := server.New(&server.Deps{Node: "n1", Store: st, RBAC: acc}, acc, m)
	if err := srv.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	return &fwEnv{t: t, srv: srv, m: m, nft: nft, st: st}
}

func (e *fwEnv) call(method, path string, body any, out any) int {
	e.t.Helper()
	var b []byte
	if body != nil {
		b, _ = json.Marshal(body)
	}
	req := httptest.NewRequest(method, "/api/v1"+path, bytes.NewReader(b))
	req = req.WithContext(server.WithConnInfo(req.Context(), auth.ConnInfo{PeerUID: 0}))
	rec := httptest.NewRecorder()
	e.srv.Handler().ServeHTTP(rec, req)
	if out != nil && rec.Code < 300 {
		if err := json.Unmarshal(rec.Body.Bytes(), out); err != nil {
			e.t.Fatalf("%s %s: %v: %s", method, path, err, rec.Body)
		}
	}
	if rec.Code >= 300 {
		e.t.Logf("%s %s -> %d %s", method, path, rec.Code, rec.Body)
	}
	return rec.Code
}

func onlyOwnTables(t *testing.T, scripts []string) {
	t.Helper()
	for _, s := range scripts {
		for _, m := range regexp.MustCompile(`table (\w+) (\w+)`).FindAllStringSubmatch(s, -1) {
			if m[2] != "archmox_test" {
				t.Fatalf("script touches foreign table %s:\n%s", m[0], s)
			}
		}
		if strings.Contains(s, "flush ruleset") {
			t.Fatal("flush ruleset")
		}
	}
}

func TestFirewallAPIFlow(t *testing.T) {
	e := newFwEnv(t, true)
	// disabled at cluster level: nothing loaded
	if err := e.m.Reload(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(e.nft.scripts) != 0 {
		t.Fatalf("loaded while disabled: %v", e.nft.scripts)
	}
	if c := e.call("POST", "/cluster/firewall/ipset", map[string]any{"name": "trusted", "comment": "lan"}, nil); c != 204 {
		t.Fatalf("ipset: %d", c)
	}
	if c := e.call("POST", "/cluster/firewall/ipset/trusted", map[string]any{"cidr": "192.168.88.0/24"}, nil); c != 204 {
		t.Fatalf("ipset entry: %d", c)
	}
	if c := e.call("POST", "/cluster/firewall/ipset/trusted", map[string]any{"cidr": "192.168.88.0/24"}, nil); c != http.StatusConflict {
		t.Fatalf("dup entry: %d", c)
	}
	if c := e.call("POST", "/cluster/firewall/groups", map[string]any{"group": "web"}, nil); c != 204 {
		t.Fatalf("group: %d", c)
	}
	if c := e.call("POST", "/cluster/firewall/groups/web", api.FirewallRule{Type: "in", Action: "ACCEPT", Macro: "Web", Enable: true}, nil); c != 204 {
		t.Fatalf("group rule: %d", c)
	}
	if c := e.call("POST", "/cluster/firewall/rules", api.FirewallRule{Type: "in", Action: "ACCEPT", Macro: "SSH", Source: "+trusted", Enable: true}, nil); c != 204 {
		t.Fatalf("rule: %d", c)
	}
	if c := e.call("POST", "/cluster/firewall/rules", api.FirewallRule{Type: "group", Action: "web", Enable: true}, nil); c != 204 {
		t.Fatalf("group ref: %d", c)
	}
	if c := e.call("POST", "/cluster/firewall/rules", api.FirewallRule{Type: "in", Action: "ACCEPT", Source: "+nope", Enable: true}, nil); c != http.StatusUnprocessableEntity {
		t.Fatalf("bad ipset ref: %d", c)
	}
	var rules []api.FirewallRule
	e.call("GET", "/cluster/firewall/rules", nil, &rules)
	if len(rules) != 2 || rules[0].Type != "group" || rules[1].Pos != 1 {
		t.Fatalf("rules (new rules go on top): %+v", rules)
	}
	// move rule 1 to the top
	mv := rules[1]
	zero := 0
	mv.MoveTo = &zero
	if c := e.call("PUT", "/cluster/firewall/rules/1", mv, nil); c != 204 {
		t.Fatalf("move: %d", c)
	}
	e.call("GET", "/cluster/firewall/rules", nil, &rules)
	if rules[0].Macro != "SSH" {
		t.Fatalf("moveto: %+v", rules)
	}
	if c := e.call("DELETE", "/cluster/firewall/groups/web", nil, nil); c != http.StatusConflict {
		t.Fatalf("delete referenced group: %d", c)
	}
	if c := e.call("DELETE", "/cluster/firewall/ipset/trusted", nil, nil); c != http.StatusConflict {
		t.Fatalf("delete referenced ipset: %d", c)
	}
	if len(e.nft.scripts) != 0 {
		t.Fatal("nothing may load before enable")
	}
	// enable
	var up map[string]any
	if c := e.call("PUT", "/cluster/firewall/options", api.FirewallOptions{Enable: true}, &up); c != 200 || up["changed"] != true {
		t.Fatalf("enable: %d %v", c, up)
	}
	s := e.nft.last()
	if !strings.Contains(s, "table inet archmox_test {") || !strings.Contains(s, "@ipset_trusted_v4 tcp dport 22 accept") {
		t.Fatalf("loaded script:\n%s", s)
	}
	// node rule; guest rules with a firewalled NIC
	if c := e.call("POST", "/nodes/n1/firewall/rules", api.FirewallRule{Type: "in", Action: "DROP", Source: "10.250.99.0/24", Enable: true, Log: "info"}, nil); c != 204 {
		t.Fatalf("node rule: %d", c)
	}
	e.st.Put(context.Background(), store.KeyVM(9001), []byte(`{"vmid":9001,"node":"n1","nets":{"net0":{"network":"amxtbr0","firewall":true}}}`), store.AnyRevision)
	if c := e.call("PUT", "/nodes/n1/qemu/9001/firewall/options", api.FirewallOptions{Enable: true}, nil); c != 200 {
		t.Fatalf("guest options: %d", c)
	}
	if c := e.call("POST", "/nodes/n1/qemu/9001/firewall/rules", api.FirewallRule{Type: "in", Action: "ACCEPT", Macro: "HTTP", Iface: "net0", Enable: true}, nil); c != 204 {
		t.Fatalf("guest rule: %d", c)
	}
	if c := e.call("POST", "/nodes/n1/qemu/9001/firewall/rules", api.FirewallRule{Type: "in", Action: "ACCEPT", Iface: "enp86s0", Enable: true}, nil); c != http.StatusUnprocessableEntity {
		t.Fatalf("guest iface must be a slot: %d", c)
	}
	if c := e.call("GET", "/nodes/n1/vz/9001/firewall/rules", nil, nil); c != 404 {
		t.Fatalf("bad guest type: %d", c)
	}
	s = e.nft.last()
	if !strings.Contains(s, `iifname "tap9001i0" jump guest_9001_out`) || !strings.Contains(s, `oifname "tap9001i0" tcp dport 80 accept`) {
		t.Fatalf("guest rules missing:\n%s", s)
	}
	var rs api.FirewallRuleset
	if c := e.call("GET", "/nodes/n1/firewall/ruleset", nil, &rs); c != 200 || !rs.Enabled || !rs.Loaded || rs.Script != s {
		t.Fatalf("ruleset: %d %+v", c, rs)
	}
	var lines []string
	if c := e.call("GET", "/nodes/n1/firewall/log?limit=10", nil, &lines); c != 200 || len(lines) != 1 {
		t.Fatalf("log: %d %v", c, lines)
	}
	var opts api.FirewallOptions
	e.call("GET", "/nodes/n1/firewall/options", nil, &opts)
	if !opts.Enable {
		t.Fatal("node firewall defaults to enabled")
	}
	// digest mismatch
	if c := e.call("PUT", "/cluster/firewall/options", api.FirewallOptions{Enable: true, Digest: "1"}, nil); c != http.StatusConflict {
		t.Fatalf("digest: %d", c)
	}
	// anti-lockout: with no management CIDRs a DROP policy is refused
	e.m.opts.ManagementCIDRs = []string{}
	if c := e.call("PUT", "/nodes/n1/firewall/options", api.FirewallOptions{Enable: true, PolicyIn: "DROP"}, nil); c != http.StatusUnprocessableEntity {
		t.Fatalf("anti-lockout: %d", c)
	}
	e.m.opts.ManagementCIDRs = []string{"100.64.0.0/10"}
	// disable -> tables removed
	if c := e.call("PUT", "/cluster/firewall/options", api.FirewallOptions{Enable: false}, nil); c != 200 {
		t.Fatalf("disable: %d", c)
	}
	if s := e.nft.last(); strings.Contains(s, "{") || !strings.Contains(s, "delete table inet archmox_test") {
		t.Fatalf("disable script:\n%s", s)
	}
	onlyOwnTables(t, e.nft.scripts)
	var macros []map[string]string
	if c := e.call("GET", "/cluster/firewall/macros", nil, &macros); c != 200 || len(macros) < 10 {
		t.Fatalf("macros: %d", c)
	}
}

func TestFirewallOffByConfig(t *testing.T) {
	e := newFwEnv(t, false)
	if c := e.call("PUT", "/cluster/firewall/options", api.FirewallOptions{Enable: true}, nil); c != 200 {
		t.Fatalf("options: %d", c)
	}
	if len(e.nft.scripts) != 0 {
		t.Fatalf("firewall.enabled=false must never load rules: %v", e.nft.scripts)
	}
	var rs api.FirewallRuleset
	e.call("GET", "/nodes/n1/firewall/ruleset", nil, &rs)
	if rs.Enabled || rs.Loaded {
		t.Fatalf("ruleset: %+v", rs)
	}
}

// noMatchRunner answers journalctl like a real system without matches:
// "-- No entries --" on stdout and exit status 1.
type noMatchRunner struct{ fakeNft }

func (f *noMatchRunner) Run(ctx context.Context, stdin []byte, name string, args ...string) ([]byte, error) {
	if name == "journalctl" {
		return []byte("-- No entries --\n"), errors.New("journalctl -k --grep archmox-fw:: exit status 1: ")
	}
	return f.fakeNft.Run(ctx, stdin, name, args...)
}

func TestLogNoEntriesIsEmptyNotError(t *testing.T) {
	m := NewModuleWith(Options{Table: "archmox_test", Runner: &noMatchRunner{}})
	acc := access.NewModule()
	srv := server.New(&server.Deps{Node: "n1", Store: store.NewMemory(), RBAC: acc}, acc, m)
	if err := srv.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	lines, err := m.Log(context.Background(), 10)
	if err != nil {
		t.Fatalf("Log with no matches: %v (want empty list)", err)
	}
	if len(lines) != 0 {
		t.Fatalf("lines = %q, want none", lines)
	}
}

func TestRulesEditableWhileOffWithoutManagementCIDRs(t *testing.T) {
	st := store.NewMemory()
	on := true // config allows the firewall; the datacenter switch stays off
	m := NewModuleWith(Options{Table: "archmox_test", Runner: &fakeNft{}, Enabled: &on})
	acc := access.NewModule()
	srv := server.New(&server.Deps{Node: "n1", Store: st, RBAC: acc}, acc, m)
	if err := srv.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	e := &fwEnv{t: t, srv: srv, m: m, st: st}
	if c := e.call("POST", "/cluster/firewall/rules", api.FirewallRule{Type: "in", Action: "ACCEPT", Proto: "tcp", DPort: "65001"}, nil); c >= 300 {
		t.Fatalf("add rule while off: %d", c)
	}
	if c := e.call("POST", "/cluster/firewall/ipset", map[string]any{"name": "amxtestset"}, nil); c >= 300 {
		t.Fatalf("create ipset while off: %d", c)
	}
	// Switching the firewall on with DROP and no management CIDRs is refused.
	if c := e.call("PUT", "/cluster/firewall/options", api.FirewallOptions{Enable: true}, nil); c != 422 {
		t.Fatalf("enable without management CIDRs: %d, want 422", c)
	}
}
