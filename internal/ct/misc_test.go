// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package ct

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"archmox.dev/archmox/internal/api"
)

func TestSubIDEnsure(t *testing.T) {
	dir := t.TempDir()
	uidf, gidf := filepath.Join(dir, "subuid"), filepath.Join(dir, "subgid")
	os.WriteFile(uidf, []byte("ionutz:100000:65536"), 0o644) // no trailing newline
	os.WriteFile(gidf, []byte("ionutz:100000:65536\nroot:300000:65536\n"), 0o644)
	s := &subIDs{UIDFile: uidf, GIDFile: gidf}
	if _, ok := s.Lookup(); ok {
		t.Fatal("root has no uid range yet")
	}
	im, err := s.Ensure()
	if err != nil {
		t.Fatal(err)
	}
	// uid: first free 65536-aligned block not overlapping 100000..165535.
	if im.UIDBase != 196608 || im.GIDBase != 300000 || im.Count != 65536 {
		t.Fatalf("%+v", im)
	}
	b, _ := os.ReadFile(uidf)
	if string(b) != "ionutz:100000:65536\nroot:196608:65536\n" {
		t.Fatalf("%q", b)
	}
	// Idempotent.
	im2, err := s.Ensure()
	if err != nil || im2 != im {
		t.Fatalf("%+v %v", im2, err)
	}
	if got, ok := s.Lookup(); !ok || got != im {
		t.Fatal(got)
	}
	if got := freeRange(nil); got != 131072 {
		t.Fatal(got)
	}
}

func TestParseIndex(t *testing.T) {
	idx := `alpine;3.22;amd64;default;20261117_13:00;/images/alpine/3.22/amd64/default/20261117_13:00/
alpine;3.22;arm64;default;20261117_13:00;/images/alpine/3.22/arm64/default/20261117_13:00/
debian;trixie;amd64;default;20261118_05:24;/images/debian/trixie/amd64/default/20261118_05:24/
bad;line
evil;1;amd64;default;x;/../../etc/
`
	got := parseIndex(strings.NewReader(idx), "https://images.example.org", "amd64")
	if len(got) != 2 {
		t.Fatalf("%+v", got)
	}
	want := api.CTTemplate{Name: "alpine-3.22-default_20261117_amd64.tar.xz", OS: "alpine", Version: "3.22", Arch: "amd64",
		URL: "https://images.example.org/images/alpine/3.22/amd64/default/20261117_13:00/rootfs.tar.xz", Source: "lxc-images"}
	if got[0] != want {
		t.Fatalf("%+v", got[0])
	}
	if got[1].Name != "debian-trixie-default_20261118_amd64.tar.xz" {
		t.Fatal(got[1].Name)
	}
}

func TestParseLXCInfo(t *testing.T) {
	in := parseLXCInfo("State:          RUNNING\nPID:            4242\nIP:             10.250.0.5\nIP:             fd00::5\n")
	if in.State != "RUNNING" || in.PID != 4242 || !reflect.DeepEqual(in.IPs, []string{"10.250.0.5", "fd00::5"}) {
		t.Fatalf("%+v", in)
	}
	for state, want := range map[string]api.GuestStatus{"RUNNING": api.StatusRunning, "FROZEN": api.StatusPaused, "STOPPED": api.StatusStopped, "ABORTING": api.StatusUnknown} {
		if g := guestStatus(state); g != want {
			t.Errorf("%s: %s", state, g)
		}
	}
}

func TestParseSize(t *testing.T) {
	for s, want := range map[string]int64{"10G": 10 << 30, "512M": 512 << 20, "1.5G": 3 << 29, "4096": 4096, "1T": 1 << 40} {
		n, delta, err := parseSize(s)
		if err != nil || delta || n != want {
			t.Errorf("%s: %d %v %v", s, n, delta, err)
		}
	}
	if n, delta, err := parseSize("+2G"); err != nil || !delta || n != 2<<30 {
		t.Fatal(n, delta, err)
	}
	if _, _, err := parseSize("-1G"); err == nil {
		t.Fatal("negative size accepted")
	}
	if st, size, ok := parseNewVolume("local:8"); !ok || st != "local" || size != 8<<30 {
		t.Fatal(st, size, ok)
	}
	if _, _, ok := parseNewVolume("local:9101/subvol-9101-disk-0"); ok {
		t.Fatal("existing volid parsed as new volume")
	}
}

func TestPayloadCgroup(t *testing.T) {
	cases := map[string]string{
		"/lxc.payload.9101/init.scope":                               "/lxc.payload.9101",
		"/system.slice/archmox-ct@9101.service/lxc.payload.9101/x/y": "/system.slice/archmox-ct@9101.service/lxc.payload.9101",
		"/lxc.payload.9101":                                          "/lxc.payload.9101",
		"/other":                                                     "/other",
	}
	for in, want := range cases {
		if got := payloadCgroup(in, 9101); got != want {
			t.Errorf("%s: %s", in, got)
		}
	}
}

func baseCT() api.CTConfig {
	return api.CTConfig{
		VMID: 9101, Hostname: "a", Node: "n1", Unprivileged: true, MemoryMiB: 512, SwapMiB: 512, Cores: 1,
		RootFS: api.MountPoint{Volume: "local:9101/subvol-9101-disk-0", Path: "/"},
		Nets: map[string]api.CTNICConfig{
			"net0": {Name: "eth0", Network: "br0", MAC: "02:00:00:00:00:01", IP: "dhcp"},
			"net1": {Name: "eth1", Network: "br1", MAC: "02:00:00:00:00:02"},
		},
	}
}

func TestMergeUpdateAndDiff(t *testing.T) {
	cur := baseCT()
	body := map[string]json.RawMessage{
		"memory": json.RawMessage(`1024`),
		"nets":   json.RawMessage(`{"net1":null,"net2":{"name":"eth2","network":"br2"}}`),
	}
	got, err := mergeUpdate(cur, body, []string{"swap"})
	if err != nil {
		t.Fatal(err)
	}
	if got.MemoryMiB != 1024 || got.SwapMiB != 0 || got.Hostname != "a" {
		t.Fatalf("%+v", got)
	}
	if _, ok := got.Nets["net1"]; ok {
		t.Fatal("net1 not removed")
	}
	if got.Nets["net0"].MAC != "02:00:00:00:00:01" || got.Nets["net2"].Network != "br2" {
		t.Fatalf("%+v", got.Nets)
	}
	if d := diffKeys(cur, got); strings.Join(d, ",") != "memory,net1,net2,swap" {
		t.Fatal(d)
	}
	// delete of a slot, unknown keys rejected
	if g, err := mergeUpdate(cur, nil, []string{"net0"}); err != nil || len(g.Nets) != 1 {
		t.Fatal(g.Nets, err)
	}
	if _, err := mergeUpdate(cur, map[string]json.RawMessage{"bogus": json.RawMessage(`1`)}, nil); err == nil {
		t.Fatal("unknown key accepted")
	}
	// revert puts current values back
	rev, err := revertKeys(got, cur, []string{"memory", "net1", "net2"})
	if err != nil {
		t.Fatal(err)
	}
	if d := diffKeys(cur, rev); strings.Join(d, ",") != "swap" {
		t.Fatal(d)
	}
}

func TestNormalize(t *testing.T) {
	c := api.CTConfig{VMID: 9101, Nets: map[string]api.CTNICConfig{"net0": {Network: "br0"}}}
	if err := normalize(&c); err != nil {
		t.Fatal(err)
	}
	if c.Hostname != "CT9101" || c.Arch != "amd64" || c.Nets["net0"].Name != "eth0" || !macRe.MatchString(c.Nets["net0"].MAC) {
		t.Fatalf("%+v", c)
	}
	bad := api.CTConfig{VMID: 9101, Hostname: "-x", MemoryMiB: 4,
		Nets:        map[string]api.CTNICConfig{"eth0": {Network: "br0"}, "net1": {Network: "br0", MAC: "zz", VLAN: 5000}},
		MountPoints: map[string]api.MountPoint{"mp0": {Volume: "local:1", Path: "/"}}}
	err := normalize(&bad)
	e := api.AsError(err)
	for _, k := range []string{"hostname", "memory", "nets.eth0", "nets.net1.hwaddr", "nets.net1.tag", "mountpoints.mp0.mp"} {
		if _, ok := e.Fields[k]; !ok {
			t.Errorf("missing validation error for %s: %v", k, e.Fields)
		}
	}
}

func TestTickets(t *testing.T) {
	s := newTicketStore()
	tok := s.issue("alice@pam", 9101, "console")
	if _, ok := s.redeem(tok, "bob@pam", 9101); ok {
		t.Fatal("ticket accepted for another user")
	}
	// one-time: a failed redeem consumes it too
	if _, ok := s.redeem(tok, "alice@pam", 9101); ok {
		t.Fatal("ticket reused")
	}
	tok = s.issue("alice@pam", 9101, "shell")
	if _, ok := s.redeem(tok, "alice@pam", 9102); ok {
		t.Fatal("ticket accepted for another vmid")
	}
	tok = s.issue("alice@pam", 9101, "shell")
	if tk, ok := s.redeem(tok, "alice@pam", 9101); !ok || tk.mode != "shell" {
		t.Fatal("valid ticket refused")
	}
	tok = s.issue("alice@pam", 9101, "shell")
	s.mu.Lock()
	x := s.m[tok]
	x.expires = time.Now().Add(-time.Second)
	s.m[tok] = x
	s.mu.Unlock()
	if _, ok := s.redeem(tok, "alice@pam", 9101); ok {
		t.Fatal("expired ticket accepted")
	}
}

// archmoxd runs with ProtectSystem=full: /etc/subuid and /etc/subgid are
// writable, /etc is not. Ensure must not need to create files next to them.
func TestSubIDEnsureInReadOnlyDir(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	dir := t.TempDir()
	uidf, gidf := filepath.Join(dir, "subuid"), filepath.Join(dir, "subgid")
	os.WriteFile(uidf, []byte("ionutz:100000:65536\n"), 0o644)
	os.WriteFile(gidf, []byte("ionutz:100000:65536\n"), 0o644)
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o755) })
	im, err := (&subIDs{UIDFile: uidf, GIDFile: gidf}).Ensure()
	if err != nil {
		t.Fatalf("Ensure with a read-only directory: %v", err)
	}
	b, _ := os.ReadFile(uidf)
	if want := "ionutz:100000:65536\nroot:196608:65536\n"; string(b) != want || im.UIDBase != 196608 {
		t.Fatalf("%q %+v", b, im)
	}
}
