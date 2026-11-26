// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package host

// DNS PUT is unit-tested against a fake root and a fake command runner
// only: on the development host (NetworkManager + systemd-resolved +
// Tailscale MagicDNS) a real change could break the uplink's DNS.

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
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
	"archmox.dev/archmox/internal/events"
	"archmox.dev/archmox/internal/server"
	"archmox.dev/archmox/internal/store"
	"archmox.dev/archmox/internal/tasks"
)

type dnsRunner struct {
	mu        sync.Mutex
	nm        bool
	failNmcli bool
	calls     []string
	out       map[string]string
}

func (r *dnsRunner) run(_ context.Context, name string, args ...string) ([]byte, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	cmd := strings.Join(append([]string{name}, args...), " ")
	r.calls = append(r.calls, cmd)
	switch {
	case strings.HasPrefix(cmd, "systemctl is-active NetworkManager"):
		if r.nm {
			return []byte("active\n"), nil
		}
		return []byte("inactive\n"), errors.New("exit status 3")
	case strings.HasPrefix(cmd, "nmcli general reload") && r.failNmcli:
		return []byte("Error: reload failed"), errors.New("exit status 1")
	}
	if o, ok := r.out[cmd]; ok {
		return []byte(o), nil
	}
	return nil, nil
}

func dnsHarness(t *testing.T, files map[string]string, symlinkResolved bool, r *dnsRunner) (*Module, func(method, body string) *httptest.ResponseRecorder) {
	t.Helper()
	root := writeTree(t, files)
	if symlinkResolved {
		_ = os.MkdirAll(filepath.Join(root, "run/systemd/resolve"), 0o755)
		_ = os.WriteFile(filepath.Join(root, "run/systemd/resolve/stub-resolv.conf"), []byte("nameserver 127.0.0.53\n"), 0o644)
		_ = os.MkdirAll(filepath.Join(root, "etc"), 0o755)
		if err := os.Symlink("../run/systemd/resolve/stub-resolv.conf", filepath.Join(root, "etc/resolv.conf")); err != nil {
			t.Fatal(err)
		}
	}
	cfg := config.Defaults()
	cfg.Node.Name = "n1"
	cfg.Paths.StateDir = t.TempDir()
	st := store.NewMemory()
	tm, err := tasks.Open(tasks.Options{Dir: t.TempDir(), Node: "n1", Store: st, Log: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { tm.Close(context.Background()) })
	m := NewModule()
	m.Run, m.RunSlow, m.NoLoop = r.run, r.run, true
	m.FS = ProcFS{Root: root}
	acc := access.NewModule()
	srv := server.New(&server.Deps{Config: cfg, Node: "n1", Store: st, Tasks: tm, Events: events.NewBus(), RBAC: acc, Log: slog.New(slog.DiscardHandler)}, acc, m)
	if err := srv.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	return m, func(method, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "/api/v1/nodes/n1/dns", strings.NewReader(body))
		req = req.WithContext(server.WithConnInfo(req.Context(), auth.ConnInfo{PeerUID: 0}))
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		return rec
	}
}

func TestDNSNetworkManager(t *testing.T) {
	r := &dnsRunner{nm: true, out: map[string]string{
		"nmcli -t -f IP4.DNS,IP6.DNS,IP4.DOMAIN device show": "IP4.DNS[1]:192.168.88.1\nIP4.DOMAIN[1]:lan\nIP4.DNS[1]:192.168.88.1\nIP6.DNS[1]:fd00::1\n",
	}}
	m, do := dnsHarness(t, map[string]string{}, true, r)
	rec := do("GET", "")
	var c DNSConfig
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &c) != nil || c.Backend != "networkmanager" || c.DNS1 != "192.168.88.1" || c.DNS2 != "fd00::1" || c.Search != "lan" {
		t.Fatalf("GET effective: %d %s", rec.Code, rec.Body)
	}
	for _, bad := range []string{`{"dns1":"not-an-ip"}`, `{"dns1":"1.1.1.1","search":"bad_domain!"}`} {
		if rec := do("PUT", bad); rec.Code != 422 {
			t.Errorf("%s: %d", bad, rec.Code)
		}
	}
	rec = do("PUT", `{"dns1":"100.100.100.100","dns2":"9.9.9.9","dns3":"9.9.9.9","search":"example.org tailnet.ts.net"}`)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"changed":true`) {
		t.Fatalf("PUT: %d %s", rec.Code, rec.Body)
	}
	b, err := os.ReadFile(m.path(nmDropIn))
	if err != nil {
		t.Fatal(err)
	}
	want := "[global-dns]\nsearches=example.org,tailnet.ts.net\n\n[global-dns-domain-*]\nservers=100.100.100.100,9.9.9.9\n"
	if !strings.HasSuffix(string(b), want) {
		t.Fatalf("drop-in:\n%s", b)
	}
	if !strings.Contains(strings.Join(r.calls, "\n"), "nmcli general reload conf dns-full") {
		t.Fatalf("no reload: %v", r.calls)
	}
	// No NM connection profile is ever modified.
	for _, c := range r.calls {
		if strings.Contains(c, "connection modify") || strings.Contains(c, "con mod") {
			t.Fatalf("touched a connection: %s", c)
		}
	}
	rec = do("GET", "")
	c = DNSConfig{}
	_ = json.Unmarshal(rec.Body.Bytes(), &c)
	if c.DNS1 != "100.100.100.100" || c.DNS2 != "9.9.9.9" || c.DNS3 != "" || c.Search != "example.org tailnet.ts.net" {
		t.Fatalf("GET drop-in: %s", rec.Body)
	}
	if rec := do("PUT", `{"dns1":"100.100.100.100","dns2":"9.9.9.9","search":"example.org tailnet.ts.net"}`); !strings.Contains(rec.Body.String(), `"changed":false`) {
		t.Fatalf("idempotent PUT: %s", rec.Body)
	}
	// A failing reload restores the previous drop-in.
	r.failNmcli = true
	if rec := do("PUT", `{"dns1":"1.1.1.1"}`); rec.Code == 200 {
		t.Fatal("reload failure not reported")
	}
	if b2, _ := os.ReadFile(m.path(nmDropIn)); string(b2) != string(b) {
		t.Fatalf("not restored:\n%s", b2)
	}
	// Empty body: back to automatic DNS (drop-in removed).
	r.failNmcli = false
	if rec := do("PUT", `{}`); rec.Code != 200 || !strings.Contains(rec.Body.String(), `"changed":true`) {
		t.Fatalf("reset: %d %s", rec.Code, rec.Body)
	}
	if _, err := os.Stat(m.path(nmDropIn)); !os.IsNotExist(err) {
		t.Fatal("drop-in not removed")
	}
}

func TestDNSResolvedAndFile(t *testing.T) {
	r := &dnsRunner{out: map[string]string{
		"resolvectl dns":    "Global:\nLink 2 (enp86s0): 192.168.88.1\nLink 5 (tailscale0): 100.100.100.100\n",
		"resolvectl domain": "Global:\nLink 2 (enp86s0): lan\nLink 5 (tailscale0): tail.ts.net ~.\n",
	}}
	m, do := dnsHarness(t, map[string]string{}, true, r)
	rec := do("GET", "")
	var c DNSConfig
	if json.Unmarshal(rec.Body.Bytes(), &c) != nil || c.Backend != "resolved" || c.DNS1 != "192.168.88.1" || c.DNS2 != "100.100.100.100" || c.Search != "lan tail.ts.net" {
		t.Fatalf("resolved GET: %s", rec.Body)
	}
	if rec := do("PUT", `{"dns1":"1.1.1.1","search":"corp"}`); rec.Code != 200 {
		t.Fatalf("PUT: %d %s", rec.Code, rec.Body)
	}
	b, _ := os.ReadFile(m.path(resolvedDropIn))
	if !strings.HasSuffix(string(b), "[Resolve]\nDNS=1.1.1.1\nDomains=corp\n") || !strings.Contains(strings.Join(r.calls, "\n"), "systemctl try-reload-or-restart systemd-resolved.service") {
		t.Fatalf("resolved drop-in:\n%s\n%v", b, r.calls)
	}

	// Static file: nameserver/search rewritten, options kept.
	r2 := &dnsRunner{}
	m2, do2 := dnsHarness(t, map[string]string{"etc/resolv.conf": "# static\noptions edns0\nnameserver 8.8.8.8\nsearch old\n"}, false, r2)
	if rec := do2("PUT", `{"dns1":"1.1.1.1","dns2":"2606:4700:4700::1111","search":"new.example"}`); rec.Code != 200 {
		t.Fatalf("file PUT: %d %s", rec.Code, rec.Body)
	}
	b, _ = os.ReadFile(m2.path("etc/resolv.conf"))
	if string(b) != "# static\noptions edns0\nsearch new.example\nnameserver 1.1.1.1\nnameserver 2606:4700:4700::1111\n" {
		t.Fatalf("resolv.conf:\n%s", b)
	}
	if rec := do2("PUT", `{}`); rec.Code != 422 {
		t.Fatalf("a static resolv.conf needs a server: %d", rec.Code)
	}
}

func TestParseCheckupdates(t *testing.T) {
	out := "qemu-base 11.1.2-1 -> 11.2.0-1\nlinux 7.2.15-1 -> 7.2.16-1\nlibvirt 12.8.0-1 -> 12.9.0-1\nchromium 155-1 -> 158-3\n" +
		"lxcfs 6.0-1 -> 6.1-1\narchmox 0.3-1 -> 0.4-1\nlinux-firmware 1-1 -> 2-1\n==> WARNING: noise\n"
	ups := ParseCheckupdates(out)
	got := map[string]string{}
	for _, u := range ups {
		got[u.Name] = u.Affects
	}
	want := map[string]string{"qemu-base": "qemu", "linux": "kernel", "libvirt": "libvirt", "chromium": "", "lxcfs": "lxc", "archmox": "archmox", "linux-firmware": ""}
	if len(got) != len(want) {
		t.Fatalf("%v", ups)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s: %q want %q", k, got[k], v)
		}
	}
	if ParseCheckupdates("") == nil {
		t.Fatal("no updates must be an empty list, not null")
	}
}

func TestUpdatesEndpoints(t *testing.T) {
	r := &dnsRunner{out: map[string]string{}}
	m, _ := dnsHarness(t, map[string]string{}, false, r)
	calls := 0
	m.RunSlow = func(_ context.Context, name string, args ...string) ([]byte, error) {
		calls++
		if name != "env" || !strings.HasPrefix(args[0], "CHECKUPDATES_DB=") || args[1] != "checkupdates" {
			t.Errorf("unexpected command %s %v", name, args)
		}
		if calls == 1 {
			return []byte("qemu-base 11.1.2-1 -> 11.2.0-1\n"), nil
		}
		return nil, errors.New("exit status 2") // "no updates"
	}
	ch := m.deps.Events.Subscribe(context.Background(), func(e api.Event) bool { return e.Type == "node.updates" })
	c, err := m.checkUpdates(context.Background())
	if err != nil || len(c.Updates) != 1 || c.Updates[0].Affects != "qemu" {
		t.Fatalf("%+v %v", c, err)
	}
	ev := <-ch
	if !strings.Contains(string(ev.Data), `"new":1`) || !strings.Contains(string(ev.Data), `"affects":["qemu"]`) {
		t.Fatalf("event %s", ev.Data)
	}
	c, err = m.checkUpdates(context.Background())
	if err != nil || len(c.Updates) != 0 {
		t.Fatalf("no updates: %+v %v", c, err)
	}
}
