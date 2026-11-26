// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package network

import (
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"archmox.dev/archmox/internal/api"
)

var update = flag.Bool("update", false, "rewrite golden files")

func golden(t *testing.T, name, got string) {
	t.Helper()
	p := filepath.Join("testdata", name)
	if *update {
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

func sampleSet() []api.NetworkConfig {
	return []api.NetworkConfig{
		{ID: "amxtbr0", Type: api.NetBridge, Autostart: true, Method: "static", CIDR: "10.250.0.1/24", STP: false},
		{ID: "amxtbr1", Type: api.NetBridge, Autostart: true, BridgePorts: []string{"amxtbond0"}, VLANAware: true, MTU: 9000},
		{ID: "amxtbond0", Type: api.NetBond, Autostart: true, Slaves: []string{"amxtest1", "amxtest2"}, BondMode: "active-backup"},
		{ID: "amxtbr0.20", Type: api.NetVLAN, Autostart: true, VLANRawDevice: "amxtbr0", VLANID: 20, Method: "dhcp", CIDR6: "fd00:20::1/64"},
		{ID: "amxtbr2", Type: api.NetBridge, Autostart: false, BridgePorts: []string{"amxtest3"}, Method: "static", CIDR: "10.250.2.1/24", Gateway: "10.250.2.254"},
	}
}

func TestRenderNMGolden(t *testing.T) {
	set := sampleSet()
	all := map[string]api.NetworkConfig{}
	for _, c := range set {
		all[c.ID] = c
	}
	pt := func(iface string) string {
		if strings.HasPrefix(iface, "amxtest") {
			return "dummy"
		}
		return "802-3-ethernet"
	}
	var conns []nmConn
	for _, c := range set {
		conns = append(conns, renderNM(c, all, pt)...)
	}
	sort.Slice(conns, func(i, j int) bool { return conns[i].ID < conns[j].ID })
	b, err := json.MarshalIndent(conns, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	golden(t, "nm_settings.golden.json", string(b)+"\n")

	// D-Bus conversion keeps every key and types address-data properly.
	d := toDBus(conns[0].Settings, "u-1")
	if d["connection"]["uuid"].Value() != "u-1" {
		t.Fatalf("uuid not set: %v", d["connection"])
	}
	// Settings survive the restore encoding round trip.
	back, err := decodeSettings(encodeSettings(d))
	if err != nil {
		t.Fatal(err)
	}
	if back["ipv4"]["method"].Value() != d["ipv4"]["method"].Value() || len(back) != len(d) {
		t.Fatalf("settings round trip: %v vs %v", back, d)
	}
	for _, c := range conns {
		if c.Iface == "amxtbr0" {
			ad := toDBus(c.Settings, "")["ipv4"]["address-data"]
			if ad.Signature().String() != "aa{sv}" {
				t.Fatalf("address-data signature %s", ad.Signature())
			}
		}
	}
}

func TestRenderNMNeverDefault(t *testing.T) {
	c := api.NetworkConfig{ID: "amxtbr9", Type: api.NetBridge, Method: "dhcp"}
	conns := renderNM(c, map[string]api.NetworkConfig{c.ID: c}, func(string) string { return "dummy" })
	if conns[0].Settings["ipv4"]["never-default"] != true {
		t.Fatalf("dhcp bridge must never take the default route: %v", conns[0].Settings["ipv4"])
	}
}

func TestRenderNetworkdGolden(t *testing.T) {
	files := renderNetworkd(sampleSet())
	names := sortedKeys(files)
	var sb strings.Builder
	for _, n := range names {
		sb.WriteString("==> " + n + " <==\n" + files[n] + "\n")
	}
	golden(t, "networkd.golden.txt", sb.String())
}

func TestLibvirtXMLParse(t *testing.T) {
	x, _ := os.ReadFile("testdata/default.xml")
	lv, created, err := ParseLibvirtNetwork(string(x))
	if err != nil {
		t.Fatal(err)
	}
	if created {
		t.Fatal("default is not archmox-created")
	}
	want := api.LibvirtNetwork{Name: "default", UUID: "cbd743d2-9bd7-4c44-92e9-666f121dd154", Bridge: "virbr0", Forward: "nat",
		CIDR: "192.168.122.1/24", DHCPRange: []string{"192.168.122.2", "192.168.122.254"}}
	gj, _ := json.Marshal(lv)
	wj, _ := json.Marshal(want)
	if string(gj) != string(wj) {
		t.Fatalf("got %s want %s", gj, wj)
	}
	x, _ = os.ReadFile("testdata/sportradar.xml")
	lv, _, _ = ParseLibvirtNetwork(string(x))
	if lv.CIDR != "192.168.168.1/24" || lv.Bridge != "virbr-sr" {
		t.Fatalf("sportradar: %+v", lv)
	}
}

func TestLibvirtXMLMergePreserves(t *testing.T) {
	x, _ := os.ReadFile("testdata/default.xml")
	lv, _, _ := ParseLibvirtNetwork(string(x))
	// unchanged model -> unchanged XML (byte for byte)
	out, err := MergeLibvirtNetwork(string(x), *lv)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(out) != strings.TrimSpace(string(x)) {
		t.Fatalf("merge with no change altered XML:\n%s", out)
	}
	lv.DHCPRange = []string{"192.168.122.100", "192.168.122.200"}
	out, _ = MergeLibvirtNetwork(string(x), *lv)
	for _, keep := range []string{"<nat>", "<port start='1024' end='65535'/>", "<mac address='52:54:00:f0:3d:10'/>", "netmask='255.255.255.0'", "connections='1'"} {
		if !strings.Contains(out, keep) {
			t.Errorf("merge dropped %s:\n%s", keep, out)
		}
	}
	if !strings.Contains(out, "start='192.168.122.100' end='192.168.122.200'") {
		t.Errorf("range not updated:\n%s", out)
	}
	lv.Forward = "isolated"
	out, _ = MergeLibvirtNetwork(string(x), *lv)
	if strings.Contains(out, "<forward") {
		t.Errorf("isolated keeps forward:\n%s", out)
	}
}

func TestLibvirtXMLRender(t *testing.T) {
	x := RenderLibvirtNetwork("amxtest0", api.LibvirtNetwork{Bridge: "amxtbr5", Forward: "isolated", CIDR: "10.250.5.1/24", DHCPRange: []string{"10.250.5.10", "10.250.5.99"}})
	golden(t, "libvirt_new.golden.xml", x)
	lv, created, err := ParseLibvirtNetwork(x)
	if err != nil || !created {
		t.Fatalf("render must carry the archmox marker: %v %v", created, err)
	}
	if lv.Forward != "isolated" || lv.Bridge != "amxtbr5" || lv.CIDR != "10.250.5.1/24" {
		t.Fatalf("round trip: %+v", lv)
	}
	nat := RenderLibvirtNetwork("amxtest1", api.LibvirtNetwork{Forward: "nat", CIDR: "10.250.6.1/24"})
	if !strings.Contains(nat, "<forward mode='nat'/>") {
		t.Fatalf("nat: %s", nat)
	}
}
