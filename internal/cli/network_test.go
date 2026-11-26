// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package cli

import (
	"context"
	"encoding/json"
	"log/slog"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"archmox.dev/archmox/internal/access"
	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/auth"
	"archmox.dev/archmox/internal/firewall"
	"archmox.dev/archmox/internal/network"
	"archmox.dev/archmox/internal/server"
	"archmox.dev/archmox/internal/store"
	"archmox.dev/archmox/internal/system"
	"archmox.dev/archmox/internal/tasks"
)

type nopBackend struct{ applied []api.NetworkConfig }

func (*nopBackend) Name() string                                           { return "fake" }
func (*nopBackend) Available(context.Context) bool                         { return true }
func (b *nopBackend) Current(context.Context) ([]api.NetworkConfig, error) { return b.applied, nil }
func (*nopBackend) Diff(context.Context, []api.NetworkConfig) (string, error) {
	return "", nil
}
func (b *nopBackend) Apply(_ context.Context, d []api.NetworkConfig, _ network.ApplyOptions) (network.Checkpoint, error) {
	b.applied = d
	return network.Checkpoint{Backend: "fake"}, nil
}
func (*nopBackend) Restore(context.Context, network.Checkpoint) error { return nil }
func (*nopBackend) Commit(context.Context, network.Checkpoint) error  { return nil }

type noLibvirt struct{}

func (noLibvirt) ListNetworks(context.Context) ([]network.LVNet, error) { return nil, nil }
func (noLibvirt) GetNetwork(_ context.Context, n string) (network.LVNet, error) {
	return network.LVNet{}, api.NotFound("libvirt network %s not found", n)
}
func (noLibvirt) DefineNetwork(context.Context, string) error             { return api.NotSupported("no libvirt") }
func (noLibvirt) StartNetwork(context.Context, string) error              { return nil }
func (noLibvirt) StopNetwork(context.Context, string) error               { return nil }
func (noLibvirt) UndefineNetwork(context.Context, string) error           { return nil }
func (noLibvirt) SetNetworkAutostart(context.Context, string, bool) error { return nil }
func (noLibvirt) Leases(context.Context, string) ([]network.Lease, error) { return nil, nil }

type nopRunner struct{}

func (nopRunner) Run(context.Context, []byte, string, ...string) ([]byte, error) { return nil, nil }

// startNetDaemon serves the real network and firewall modules as root.
func startNetDaemon(t *testing.T) string {
	t.Helper()
	st := store.NewMemory()
	tm, err := tasks.Open(tasks.Options{Dir: t.TempDir(), Node: "n1", Store: st, Log: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { tm.Close(context.Background()) })
	on := true
	nm := network.NewModuleWith(network.Options{Backend: &nopBackend{}, Libvirt: noLibvirt{}, Runner: nopRunner{}, StateDir: t.TempDir()})
	fw := firewall.NewModuleWith(firewall.Options{Table: "archmox_test", Runner: nopRunner{}, Enabled: &on, ManagementCIDRs: []string{"100.64.0.0/10"}})
	acc := access.NewModule()
	srv := server.New(&server.Deps{Node: "n1", Store: st, Tasks: tm, RBAC: acc, Log: slog.New(slog.DiscardHandler)}, acc, system.NewModule(), nm, fw)
	if err := srv.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(t.TempDir(), "d.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	hs := &http.Server{Handler: srv.Handler(), ConnContext: func(ctx context.Context, _ net.Conn) context.Context {
		return server.WithConnInfo(ctx, auth.ConnInfo{PeerUID: 0})
	}}
	go hs.Serve(ln)
	t.Cleanup(func() { hs.Close() })
	return sock
}

func TestNetworkCLI(t *testing.T) {
	sock := startNetDaemon(t)
	if code, _, errs := run(t, sock, "network", "create", "amxtbr0", "bridge", "method=static", "cidr=10.250.0.1/24"); code != 0 {
		t.Fatalf("create: %d %s", code, errs)
	}
	code, out, _ := run(t, sock, "network", "diff")
	if code != 0 || !strings.Contains(out, "+ amxtbr0") {
		t.Fatalf("diff: %d %q", code, out)
	}
	code, out, _ = run(t, sock, "network", "list", "--type", "bridge", "-o", "json")
	var l []api.NetworkConfig
	if code != 0 || json.Unmarshal([]byte(out), &l) != nil || len(l) != 1 || !l[0].Pending {
		t.Fatalf("list: %d %q", code, out)
	}
	code, _, errs := run(t, sock, "network", "apply", "--timeout", "30")
	if code != 0 || !strings.Contains(errs, "applied and confirmed") {
		t.Fatalf("apply: %d %q", code, errs)
	}
	code, out, _ = run(t, sock, "network", "get", "amxtbr0", "-o", "json")
	var c api.NetworkConfig
	if code != 0 || json.Unmarshal([]byte(out), &c) != nil || c.Pending || c.CIDR != "10.250.0.1/24" {
		t.Fatalf("get: %d %q", code, out)
	}
	if code, _, errs := run(t, sock, "network", "set", "amxtbr0", "comments=lab"); code != 0 {
		t.Fatalf("set: %s", errs)
	}
	if code, _, _ := run(t, sock, "network", "revert"); code != 0 {
		t.Fatal("revert")
	}
	if code, _, errs := run(t, sock, "network", "confirm", "nope"); code != 1 || !strings.Contains(errs, "not awaiting") {
		t.Fatalf("confirm: %d %s", code, errs)
	}
}

func TestFirewallCLI(t *testing.T) {
	sock := startNetDaemon(t)
	steps := [][]string{
		{"firewall", "ipset", "create", "trusted"},
		{"firewall", "ipset", "add", "trusted", "192.168.88.0/24"},
		{"firewall", "group", "create", "web"},
		{"firewall", "rules", "add", "--group", "web", "type=in", "action=ACCEPT", "macro=Web"},
		{"firewall", "rules", "add", "type=in", "action=ACCEPT", "macro=SSH", "source=+trusted"},
		{"firewall", "rules", "add", "--node", "n1", "type=in", "action=DROP", "proto=tcp", "dport=8080", "log=info"},
		{"firewall", "rules", "set", "0", "comment=ssh", "enable=false"},
		{"firewall", "options", "enable=true"},
	}
	for _, s := range steps {
		if code, _, errs := run(t, sock, s...); code != 0 {
			t.Fatalf("%v: %d %s", s, code, errs)
		}
	}
	code, out, _ := run(t, sock, "firewall", "rules", "list", "-o", "json")
	var rules []api.FirewallRule
	if code != 0 || json.Unmarshal([]byte(out), &rules) != nil || len(rules) != 1 || rules[0].Comment != "ssh" || rules[0].Enable {
		t.Fatalf("rules: %d %q", code, out)
	}
	code, out, _ = run(t, sock, "firewall", "ruleset")
	if code != 0 || !strings.Contains(out, "table inet archmox_test {") || !strings.Contains(out, "tcp dport 8080") {
		t.Fatalf("ruleset: %d %q", code, out)
	}
	if code, _, errs := run(t, sock, "firewall", "ipset", "delete", "trusted"); code != 1 || !strings.Contains(errs, "used by") {
		t.Fatalf("delete referenced ipset: %d %s", code, errs)
	}
	code, out, _ = run(t, sock, "firewall", "options")
	if code != 0 || !strings.Contains(out, "true") {
		t.Fatalf("options: %q", out)
	}
}
