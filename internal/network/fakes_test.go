// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package network

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"archmox.dev/archmox/internal/api"
)

// fakeSys builds a sysfs/procfs tree: enp86s0 (physical, default route),
// wlo1 (wireless), amxtest1/amxtest2 (virtual) and the given extra links.
func fakeSys(t *testing.T, extra ...string) *HostInfo {
	t.Helper()
	root := t.TempDir()
	sys := filepath.Join(root, "sys")
	proc := filepath.Join(root, "proc")
	mk := func(name string, files map[string]string, dirs ...string) {
		d := filepath.Join(sys, name)
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		for k, v := range files {
			os.WriteFile(filepath.Join(d, k), []byte(v+"\n"), 0o644)
		}
		for _, sub := range dirs {
			os.MkdirAll(filepath.Join(d, sub), 0o755)
		}
	}
	mk("lo", map[string]string{"operstate": "unknown", "flags": "0x9", "mtu": "65536"})
	mk("enp86s0", map[string]string{"operstate": "up", "address": "88:ae:dd:66:fa:e0", "mtu": "1500"}, "device")
	mk("wlo1", map[string]string{"operstate": "down", "mtu": "1500"}, "device", "wireless")
	mk("virbr0", map[string]string{"operstate": "up", "mtu": "1500"}, "bridge")
	for _, n := range append([]string{"amxtest1", "amxtest2"}, extra...) {
		mk(n, map[string]string{"operstate": "unknown", "flags": "0x1003", "mtu": "1500", "ifindex": "50", "iflink": "50"})
	}
	os.MkdirAll(proc, 0o755)
	os.WriteFile(filepath.Join(proc, "route"), []byte("Iface\tDestination\tGateway \tFlags\tRefCnt\tUse\tMetric\tMask\t\tMTU\tWindow\tIRTT\nenp86s0\t00000000\t0158A8C0\t0003\t0\t0\t100\t00000000\t0\t0\t0\n"), 0o644)
	os.WriteFile(filepath.Join(proc, "ipv6_route"), nil, 0o644)
	return &HostInfo{SysClassNet: sys, ProcNet: proc, Addrs: func(name string) []string {
		if name == "enp86s0" {
			return []string{"192.168.88.20/24"}
		}
		return nil
	}}
}

// fakeBackend records applies and restores.
type fakeBackend struct {
	mu       sync.Mutex
	current  []api.NetworkConfig
	applies  int
	restores int
	commits  int
	failNext error
}

func (b *fakeBackend) Name() string                   { return "fake" }
func (b *fakeBackend) Available(context.Context) bool { return true }
func (b *fakeBackend) Current(context.Context) ([]api.NetworkConfig, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]api.NetworkConfig(nil), b.current...), nil
}
func (b *fakeBackend) Diff(_ context.Context, d []api.NetworkConfig) (string, error) {
	return fmt.Sprintf("fake: %d interfaces\n", len(d)), nil
}
func (b *fakeBackend) Apply(_ context.Context, d []api.NetworkConfig, _ ApplyOptions) (Checkpoint, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	prev := fmt.Sprint(len(b.current))
	cp := Checkpoint{ID: "cp", Backend: "fake", Data: []byte(prev)}
	if b.failNext != nil {
		err := b.failNext
		b.failNext = nil
		return cp, err
	}
	b.applies++
	b.current = append([]api.NetworkConfig(nil), d...)
	return cp, nil
}
func (b *fakeBackend) Restore(context.Context, Checkpoint) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.restores++
	return nil
}
func (b *fakeBackend) Commit(context.Context, Checkpoint) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.commits++
	return nil
}

func (b *fakeBackend) counts() (int, int, int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.applies, b.restores, b.commits
}

// fakeLibvirt keeps networks in memory.
type fakeLibvirt struct {
	mu   sync.Mutex
	nets map[string]*LVNet
}

func newFakeLibvirt(t *testing.T) *fakeLibvirt {
	f := &fakeLibvirt{nets: map[string]*LVNet{}}
	for _, n := range []string{"default", "sportradar"} {
		x, err := os.ReadFile(filepath.Join("testdata", n+".xml"))
		if err != nil {
			t.Fatal(err)
		}
		f.nets[n] = &LVNet{Name: n, Active: true, Autostart: true, Persistent: true, XML: string(x), InactiveXML: string(x)}
	}
	return f
}

func (f *fakeLibvirt) ListNetworks(context.Context) ([]LVNet, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []LVNet
	for _, k := range sortedKeys(f.nets) {
		out = append(out, *f.nets[k])
	}
	return out, nil
}
func (f *fakeLibvirt) GetNetwork(_ context.Context, name string) (LVNet, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	n, ok := f.nets[name]
	if !ok {
		return LVNet{}, api.NotFound("libvirt network %s not found", name)
	}
	return *n, nil
}
func (f *fakeLibvirt) DefineNetwork(_ context.Context, x string) error {
	lv, _, err := ParseLibvirtNetwork(x)
	if err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if n, ok := f.nets[lv.Name]; ok {
		n.InactiveXML = x
		if !n.Active {
			n.XML = x
		}
		return nil
	}
	f.nets[lv.Name] = &LVNet{Name: lv.Name, Persistent: true, XML: x, InactiveXML: x}
	return nil
}
func (f *fakeLibvirt) with(name string, fn func(n *LVNet)) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	n, ok := f.nets[name]
	if !ok {
		return api.NotFound("libvirt network %s not found", name)
	}
	fn(n)
	return nil
}
func (f *fakeLibvirt) StartNetwork(_ context.Context, name string) error {
	return f.with(name, func(n *LVNet) { n.Active, n.XML = true, n.InactiveXML })
}
func (f *fakeLibvirt) StopNetwork(_ context.Context, name string) error {
	return f.with(name, func(n *LVNet) { n.Active = false; n.XML = n.InactiveXML })
}
func (f *fakeLibvirt) UndefineNetwork(_ context.Context, name string) error {
	if strings.HasPrefix(name, "default") || name == "sportradar" {
		panic("test touched a protected libvirt network")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.nets, name)
	return nil
}
func (f *fakeLibvirt) SetNetworkAutostart(_ context.Context, name string, on bool) error {
	return f.with(name, func(n *LVNet) { n.Autostart = on })
}
func (f *fakeLibvirt) Leases(_ context.Context, name string) ([]Lease, error) {
	if _, err := f.GetNetwork(context.Background(), name); err != nil {
		return nil, err
	}
	return []Lease{{MAC: "52:54:00:27:d7:c8", IP: "192.168.122.179", Hostname: "ubuntu2204"}}, nil
}

// fakeIPTables simulates `iptables -S/-I/-D DOCKER-USER` and records calls.
type fakeIPTables struct {
	mu    sync.Mutex
	rules []string // "-A DOCKER-USER ..." lines
	calls []string
	chain bool
}

func newFakeIPTables() *fakeIPTables {
	return &fakeIPTables{chain: true, rules: []string{
		"-A DOCKER-USER -j ufw-user-forward",
		"-A DOCKER-USER -i docker0 -o docker0 -j ACCEPT",
		"-A DOCKER-USER -j RETURN",
	}}
}

func (f *fakeIPTables) Run(_ context.Context, _ []byte, name string, args ...string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, name+" "+strings.Join(args, " "))
	if name != "iptables" {
		return nil, fmt.Errorf("%s: not available", name)
	}
	if len(args) >= 2 && args[0] == "-w" {
		args = args[2:]
	}
	if !f.chain {
		return nil, fmt.Errorf("No chain/target/match by that name")
	}
	quote := func(a []string) string {
		var out []string
		for i, s := range a {
			if i > 0 && a[i-1] == "--comment" {
				s = `"` + s + `"`
			}
			out = append(out, s)
		}
		return strings.Join(out, " ")
	}
	switch args[0] {
	case "-S":
		return []byte("-N DOCKER-USER\n" + strings.Join(f.rules, "\n") + "\n"), nil
	case "-I":
		f.rules = append([]string{"-A DOCKER-USER " + quote(args[2:])}, f.rules...)
	case "-D":
		want := "-A DOCKER-USER " + quote(args[2:])
		for i, r := range f.rules {
			if r == want {
				f.rules = append(f.rules[:i], f.rules[i+1:]...)
				return nil, nil
			}
		}
		return nil, fmt.Errorf("rule not found: %s", want)
	}
	return nil, nil
}

func (f *fakeIPTables) snapshot() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.rules...)
}
