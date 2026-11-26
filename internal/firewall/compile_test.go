// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package firewall

import (
	"flag"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"archmox.dev/archmox/internal/api"
)

var update = flag.Bool("update", false, "rewrite golden files")

func golden(t *testing.T, name, got string) {
	t.Helper()
	p := filepath.Join("testdata", name)
	if *update {
		os.MkdirAll("testdata", 0o755)
		if err := os.WriteFile(p, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("%v (run go test -update)", err)
	}
	if string(want) != got {
		t.Errorf("%s mismatch:\n--- want\n%s\n--- got\n%s", name, want, got)
	}
}

func sampleInput() Input {
	return Input{
		Table:           "archmox_test",
		ManagementCIDRs: []string{"100.64.0.0/10", "fd7a:115c:a1e0::/48"},
		GuestBridges:    []string{"amxtbr0", "virbr*"},
		Cluster: ClusterDoc{
			Options: api.FirewallOptions{Enable: true, PolicyIn: "DROP", PolicyOut: "ACCEPT"},
			Rules: []api.FirewallRule{
				{Type: "in", Action: "ACCEPT", Macro: "SSH", Source: "+trusted", Enable: true, Comment: "ssh from trusted"},
				{Type: "group", Action: "web", Enable: true},
				{Type: "in", Action: "DROP", Source: "10.250.99.0/24", Log: "info", Enable: true},
				{Type: "in", Action: "ACCEPT", Proto: "tcp", DPort: "9999", Enable: false},
			},
			Groups: map[string]GroupDoc{
				"web": {Comment: "web servers", Rules: []api.FirewallRule{
					{Type: "in", Action: "ACCEPT", Macro: "Web", Enable: true},
					{Type: "out", Action: "ACCEPT", Proto: "udp", DPort: "53", Dest: "1.1.1.1,2606:4700:4700::1111", Enable: true},
				}},
			},
			IPSets: map[string]IPSetDoc{
				"trusted": {Entries: []api.IPSetEntry{{CIDR: "192.168.88.0/24"}, {CIDR: "192.168.88.13", NoMatch: true}, {CIDR: "fd00::/8"}}},
			},
		},
		Node: LevelDoc{Rules: []api.FirewallRule{
			{Type: "in", Action: "REJECT", Proto: "tcp", DPort: "1000:2000,3000", Iface: "amxtbr0", Enable: true},
			{Type: "in", Action: "ACCEPT", Macro: "Ping", Enable: true},
		}},
		Guests: []GuestInput{
			{VMID: 9001, Doc: LevelDoc{Options: api.FirewallOptions{Enable: true, PolicyIn: "DROP"}, Rules: []api.FirewallRule{
				{Type: "in", Action: "ACCEPT", Macro: "SSH", Iface: "net0", Enable: true},
				{Type: "in", Action: "ACCEPT", Proto: "tcp", DPort: "80", Iface: "net1", Enable: true},
				{Type: "out", Action: "DROP", Dest: "10.0.0.0/8", Enable: true},
				{Type: "group", Action: "web", Enable: true},
			}}, NICs: []GuestNIC{{Slot: "net0", Iface: "tap9001i0", Firewall: true}, {Slot: "net1", Iface: "tap9001i1"}}},
			{VMID: 9002, Doc: LevelDoc{Options: api.FirewallOptions{Enable: false}}, NICs: []GuestNIC{{Slot: "net0", Iface: "tap9002i0", Firewall: true}}},
		},
	}
}

func TestCompileGolden(t *testing.T) {
	s, err := Compile(sampleInput())
	if err != nil {
		t.Fatal(err)
	}
	golden(t, "ruleset.golden.nft", s)
	// Only archmox_test tables are referenced; never a flush.
	for _, m := range regexp.MustCompile(`table (\w+) (\S+)`).FindAllStringSubmatch(s, -1) {
		if m[2] != "archmox_test" && m[2] != "archmox_test {" {
			t.Fatalf("foreign table referenced: %s", m[0])
		}
	}
	if strings.Contains(s, "flush") {
		t.Fatal("script must not flush")
	}
	if strings.Contains(s, "tap9002i0") || strings.Contains(s, "tap9001i1 ") {
		t.Fatal("disabled guest / non-firewalled NIC must not get rules")
	}
}

func TestCompileEmptyDisabledGuests(t *testing.T) {
	s, err := Compile(Input{Table: "archmox", ManagementCIDRs: []string{"100.64.0.0/10"}})
	if err != nil {
		t.Fatal(err)
	}
	golden(t, "ruleset-empty.golden.nft", s)
}

func TestAntiLockout(t *testing.T) {
	on := ClusterDoc{Options: api.FirewallOptions{Enable: true}}
	_, err := Compile(Input{Table: "archmox", Cluster: on})
	if !api.IsCode(err, api.CodeValidation) || !strings.Contains(err.(*api.Error).Fields["management_cidrs"], "anti-lockout") {
		t.Fatalf("want anti-lockout refusal, got %v", err)
	}
	// While the datacenter firewall is off nothing is loaded: rules may be
	// edited without management CIDRs (found live: every edit was refused).
	if _, err := Compile(Input{Table: "archmox"}); err != nil {
		t.Fatalf("firewall off: %v", err)
	}
	// ACCEPT input policy needs no management CIDRs
	in := Input{Table: "archmox", Cluster: ClusterDoc{Options: api.FirewallOptions{PolicyIn: "ACCEPT"}}}
	if _, err := Compile(in); err != nil {
		t.Fatal(err)
	}
	// management rules always come before the policy
	s, _ := Compile(Input{Table: "archmox", ManagementCIDRs: []string{"100.64.0.0/10"}})
	i, j := strings.Index(s, "@mgmt_v4 tcp dport { 22, 8006, 8007 } accept"), strings.Index(s, `drop comment "policy node in"`)
	if i < 0 || j < 0 || i > j {
		t.Fatalf("mgmt accept must precede the drop policy:\n%s", s)
	}
}

func TestCompileValidation(t *testing.T) {
	bad := []api.FirewallRule{
		{Type: "in", Action: "ACCEPT", Macro: "Nope", Enable: true},
		{Type: "in", Action: "ACCEPT", DPort: "22", Enable: true},
		{Type: "in", Action: "ACCEPT", Source: "+missing", Enable: true},
		{Type: "in", Action: "ACCEPT", Source: "10.0.0.0/33", Enable: true},
		{Type: "group", Action: "missing", Enable: true},
		{Type: "in", Action: "MAYBE", Enable: true},
		{Type: "in", Action: "ACCEPT", Proto: "tcp", DPort: "70000", Enable: true},
		{Type: "in", Action: "ACCEPT", Log: "loud", Enable: true},
	}
	for _, r := range bad {
		in := sampleInput()
		in.Node.Rules = []api.FirewallRule{r}
		if _, err := Compile(in); !api.IsCode(err, api.CodeValidation) {
			t.Errorf("%+v: want validation error, got %v", r, err)
		}
	}
	in := sampleInput()
	in.Table = "filter"
	if _, err := Compile(in); err == nil {
		t.Fatal("foreign table name accepted")
	}
	if _, err := DeleteScript("ip filter"); err == nil {
		t.Fatal("foreign table name accepted for delete")
	}
}

func TestPortSet(t *testing.T) {
	for in, want := range map[string]string{"22": "22", "80,443": "{ 80, 443 }", "1000:2000": "1000-2000", "1-2,5": "{ 1-2, 5 }"} {
		got, err := portSet(in)
		if err != nil || got != want {
			t.Errorf("%s: %q %v", in, got, err)
		}
	}
}
