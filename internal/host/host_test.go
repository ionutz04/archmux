// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package host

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
	"time"

	"archmox.dev/archmox/internal/access"
	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/auth"
	"archmox.dev/archmox/internal/config"
	"archmox.dev/archmox/internal/server"
	"archmox.dev/archmox/internal/store"
	"archmox.dev/archmox/internal/tasks"
)

func writeTree(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for p, c := range files {
		full := filepath.Join(root, p)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func procTree(t *testing.T, cpuBusy, cpuIdle, rx, rdSectors int) map[string]string {
	return map[string]string{
		"proc/stat":                 "cpu  " + itoa(cpuBusy) + " 0 0 " + itoa(cpuIdle) + " 0 0 0 0 0 0\ncpu0 1 2 3 4\n",
		"proc/meminfo":              "MemTotal:       16000000 kB\nMemFree:         1000000 kB\nMemAvailable:    6000000 kB\nSwapTotal: 1000 kB\nSwapFree: 500 kB\n",
		"proc/uptime":               "12345.67 999.00\n",
		"proc/loadavg":              "0.50 0.40 0.30 1/100 42\n",
		"proc/sys/kernel/osrelease": "7.2.15-test\n",
		"proc/net/dev": "Inter-|   Receive\n face |bytes packets errs drop fifo frame compressed multicast|bytes\n" +
			"    lo: 999 0 0 0 0 0 0 0 999 0 0 0 0 0 0 0\n" +
			"enp1s0: " + itoa(rx) + " 0 0 0 0 0 0 0 2000 0 0 0 0 0 0 0\n" +
			"vnet0: 5000 0 0 0 0 0 0 0 5000 0 0 0 0 0 0 0\n",
		"proc/diskstats": "   8       0 nvme0n1 10 0 " + itoa(rdSectors) + " 0 10 0 200 0 0 0 0\n" +
			"   8       1 nvme0n1p1 10 0 99999 0 10 0 99999 0 0 0 0\n",
		"sys/block/nvme0n1/stat": "",
	}
}

func TestProcFSAndCollector(t *testing.T) {
	root := writeTree(t, procTree(t, 100, 900, 1000, 0))
	fs := ProcFS{Root: root}
	total, used, _, swapUsed, err := fs.memInfo()
	if err != nil || total != 16000000*1024 || used != 10000000*1024 || swapUsed != 500*1024 {
		t.Fatalf("meminfo %d %d %d %v", total, used, swapUsed, err)
	}
	if fs.uptime() != 12345 || fs.kernel() != "7.2.15-test" || fs.loadavg() != 0.5 {
		t.Fatal("uptime/kernel/loadavg")
	}
	if rx, tx := fs.netBytes(); rx != 1000 || tx != 2000 {
		t.Fatalf("net %d %d", rx, tx)
	}
	rrd := NewRRD()
	c := NewCollector(fs, rrd, root)
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	c.Sample(t0)
	if rows, _ := rrd.Series("hour", t0); len(rows) != 0 {
		t.Fatal("first sample only primes counters")
	}
	// 10 s later: 300 busy / 1000 total jiffies, 10000 bytes in, 100 sectors read
	for p, s := range procTree(t, 400, 1600, 11000, 100) {
		_ = os.WriteFile(filepath.Join(root, p), []byte(s), 0o644)
	}
	v := c.Sample(t0.Add(10 * time.Second))
	if v["cpu"] != 0.3 || v["netin"] != 1000 || v["diskread"] != 100*512/10 {
		t.Fatalf("rates: %v", v)
	}
	rows, ok := rrd.Series("hour", t0.Add(10*time.Second))
	if !ok || len(rows) != 1 || rows[0]["time"] != t0.Add(10*time.Second).Unix() || rows[0]["cpu"] != 0.3 {
		t.Fatalf("hour series: %v", rows)
	}
	if _, ok := rrd.Series("decade", t0); ok {
		t.Fatal("unknown timeframe accepted")
	}
}

func TestRRDAveragingAndRing(t *testing.T) {
	r := NewRRD()
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	r.Add(t0, map[string]float64{"cpu": 1})
	r.Add(t0.Add(10*time.Second), map[string]float64{"cpu": 0})
	r.Add(t0.Add(20*time.Second), map[string]float64{"cpu": 0.5})
	day, _ := r.Series("day", t0.Add(time.Minute))
	if len(day) != 1 || day[0]["cpu"] != 0.5 {
		t.Fatalf("1-minute average: %v", day)
	}
	hour, _ := r.Series("hour", t0.Add(time.Minute))
	if len(hour) != 3 {
		t.Fatalf("10s points: %v", hour)
	}
	for i := 0; i < 400; i++ {
		r.Add(t0.Add(time.Duration(i)*SampleInterval), map[string]float64{"cpu": 1})
	}
	if n := len(r.Tiers[0].Points); n != 360 {
		t.Fatalf("ring size %d", n)
	}
	// persistence
	p := filepath.Join(t.TempDir(), "rrd", "node.json")
	if err := r.Save(p); err != nil {
		t.Fatal(err)
	}
	l := LoadRRD(p)
	if len(l.Tiers[0].Points) != 360 || len(l.Tiers[1].Points) != len(r.Tiers[1].Points) {
		t.Fatal("reload lost points")
	}
}

func TestParsers(t *testing.T) {
	s := parseShow([]byte("Id=libvirtd.service\nDescription=libvirt\nActiveState=active\nSubState=running\nUnitFileState=enabled\n\nId=foo.service\nDescription=foo\nActiveState=inactive\nSubState=dead\nUnitFileState=\n"))
	if len(s) != 2 || s[0].Name != "libvirtd.service" || s[0].Enabled != "enabled" || s[1].Active != "inactive" {
		t.Fatalf("parseShow %+v", s)
	}
	d := ParseResolvConf([]byte("# x\nnameserver 127.0.0.53\noptions edns0\nsearch tailf118d9.ts.net lan\nnameserver 1.1.1.1\n"))
	if d.DNS1 != "127.0.0.53" || d.DNS2 != "1.1.1.1" || d.Search != "tailf118d9.ts.net lan" {
		t.Fatalf("resolv %+v", d)
	}
}

func TestPrereqs(t *testing.T) {
	cfg := config.Defaults()
	cfg.Node.Name = "n1"
	present := map[string]bool{"/dev/kvm": true, "/run/libvirt/libvirt-sock": true, "/usr/share/edk2/x64/OVMF_CODE.4m.fd": true}
	env := Env{
		Stat: func(p string) (os.FileInfo, error) {
			if present[p] {
				return nil, nil
			}
			return nil, os.ErrNotExist
		},
		LookPath: func(n string) (string, error) {
			if n == "qemu-system-x86_64" || n == "ufw" {
				return "/usr/bin/" + n, nil
			}
			return "", errors.New("not found")
		},
		ReadFile: func(string) ([]byte, error) { return []byte("root:100000:65536\n"), nil },
		FSType:   func(string) (int64, error) { return btrfsMagic, nil },
	}
	got := map[string]Check{}
	for _, c := range Prereqs(cfg, env) {
		got[c.ID] = c
	}
	want := map[string]string{"kvm": CheckOK, "libvirt": CheckOK, "qemu": CheckOK, "ovmf": CheckOK, "swtpm": CheckWarning,
		"subuid": CheckOK, "btrfs-nocow": CheckWarning, "tailscale": CheckWarning, "ufw-8007": CheckWarning}
	for id, st := range want {
		if got[id].Status != st {
			t.Errorf("%s: %q want %q (%s)", id, got[id].Status, st, got[id].Message)
		}
	}
	if !strings.Contains(got["ufw-8007"].Fix, "port 8007") {
		t.Errorf("ufw fix: %q", got["ufw-8007"].Fix)
	}
}

type fakeRunner struct {
	mu    sync.Mutex
	calls [][]string
}

func (f *fakeRunner) run(_ context.Context, name string, args ...string) ([]byte, error) {
	f.mu.Lock()
	f.calls = append(f.calls, append([]string{name}, args...))
	f.mu.Unlock()
	switch name {
	case "systemctl":
		if args[0] == "show" {
			return []byte("Id=libvirtd.service\nDescription=libvirt\nActiveState=active\nSubState=running\nUnitFileState=enabled\n"), nil
		}
		return nil, nil
	case "journalctl":
		return []byte("2026-11-26T10:00:00+0000 host a\n2026-11-26T10:00:01+0000 host b\n"), nil
	case "timedatectl":
		return []byte("Timezone=Europe/Bucharest\nNTPSynchronized=yes\n"), nil
	}
	return nil, errors.New("not found")
}

func TestHostRoutes(t *testing.T) {
	fr := &fakeRunner{}
	cfg := config.Defaults()
	cfg.Node.Name = "n1"
	cfg.Paths.StateDir = t.TempDir()
	st := store.NewMemory()
	tm, err := tasks.Open(tasks.Options{Dir: t.TempDir(), Node: "n1", Store: st, Log: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	defer tm.Close(context.Background())
	m := NewModule()
	m.Run = fr.run
	m.NoLoop = true
	m.FS = ProcFS{Root: writeTree(t, procTree(t, 1, 1, 1, 1))}
	acc := access.NewModule()
	srv := server.New(&server.Deps{Config: cfg, Node: "n1", Store: st, Tasks: tm, RBAC: acc, Log: slog.New(slog.DiscardHandler)}, acc, m)
	if err := srv.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	do := func(method, path string, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "/api/v1"+path, strings.NewReader(body))
		req = req.WithContext(server.WithConnInfo(req.Context(), auth.ConnInfo{PeerUID: 0}))
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		return rec
	}
	rec := do("GET", "/nodes/n1/status", "")
	var n api.Node
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &n) != nil || n.Name != "n1" || n.Kernel != "7.2.15-test" || n.MaxMem == 0 {
		t.Fatalf("status: %d %s", rec.Code, rec.Body)
	}
	if rec := do("GET", "/nodes", ""); rec.Code != 200 || !strings.Contains(rec.Body.String(), `"node":"n1"`) {
		t.Fatalf("nodes: %s", rec.Body)
	}
	if rec := do("GET", "/nodes/other/status", ""); rec.Code != 404 {
		t.Fatalf("foreign node without cluster: %d", rec.Code)
	}
	if rec := do("GET", "/nodes/n1/services", ""); rec.Code != 200 || !strings.Contains(rec.Body.String(), "libvirtd.service") {
		t.Fatalf("services: %s", rec.Body)
	}
	if rec := do("POST", "/nodes/n1/services/docker/restart", ""); rec.Code != 403 {
		t.Fatalf("docker restart must be refused: %d", rec.Code)
	}
	if rec := do("POST", "/nodes/n1/services/tailscaled/stop", ""); rec.Code != 403 {
		t.Fatalf("tailscaled stop must be refused: %d", rec.Code)
	}
	rec = do("POST", "/nodes/n1/services/virtlogd/restart", "")
	if rec.Code != 202 {
		t.Fatalf("virtlogd restart: %d %s", rec.Code, rec.Body)
	}
	var ref api.TaskRef
	_ = json.Unmarshal(rec.Body.Bytes(), &ref)
	if tk, err := tm.Wait(context.Background(), ref.UPID); err != nil || tk.Status != api.TaskOK {
		t.Fatalf("task %+v %v", tk, err)
	}
	rec = do("GET", "/nodes/n1/journal?lastentries=2&unit=archmoxd.service&since=-1h", "")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "host b") {
		t.Fatalf("journal: %s", rec.Body)
	}
	if rec := do("GET", "/nodes/n1/journal?unit=x%20y", ""); rec.Code != 422 {
		t.Fatalf("bad unit: %d", rec.Code)
	}
	if rec := do("GET", "/nodes/n1/rrddata?timeframe=hour", ""); rec.Code != 200 || rec.Body.String() != "[]\n" {
		t.Fatalf("rrd: %s", rec.Body)
	}
	if rec := do("GET", "/nodes/n1/rrddata?timeframe=x", ""); rec.Code != 422 {
		t.Fatalf("rrd bad timeframe: %d", rec.Code)
	}
	if rec := do("GET", "/nodes/n1/time", ""); rec.Code != 200 || !strings.Contains(rec.Body.String(), "Europe/Bucharest") {
		t.Fatalf("time: %s", rec.Body)
	}
	if rec := do("PUT", "/nodes/n1/time", `{"timezone":"../../etc/passwd"}`); rec.Code != 422 {
		t.Fatalf("bad tz: %d", rec.Code)
	}
	if rec := do("POST", "/nodes/n1/status", `{"command":"selfdestruct"}`); rec.Code != 422 {
		t.Fatalf("bad power command: %d", rec.Code)
	}
	fr.mu.Lock()
	defer fr.mu.Unlock()
	for _, c := range fr.calls {
		if c[0] == "journalctl" {
			j := strings.Join(c, " ")
			if !strings.Contains(j, "--lines=2") || !strings.Contains(j, "--unit=archmoxd.service") || !strings.Contains(j, "--since=-1h") {
				t.Errorf("journalctl args: %v", c)
			}
		}
		if c[0] == "systemctl" && (c[1] == "reboot" || c[1] == "poweroff") {
			t.Fatalf("power command executed: %v", c)
		}
	}
}
