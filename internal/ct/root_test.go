// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

//go:build root

// Real LXC tests (WORKPLAN WP-ct acceptance). They need root, the lxc and
// lxcfs packages, libvirt (for an isolated test network), dnsmasq and
// network access to images.linuxcontainers.org. Run as:
//
//	go test -c -tags root -o /tmp/ct.test ./internal/ct
//	sudo ARCHMOX_IT=1 /tmp/ct.test -test.v -test.run Real
//
// Everything is throwaway: VMIDs 9101..9199, storage under
// /var/lib/archmox-test/ct, lxc path /var/lib/archmox-test/ct/lxc,
// a transient isolated libvirt network "amxtest-ct" on bridge "amxtbr-ct",
// and a root range in /etc/subuid and /etc/subgid while the test runs.
package ct

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/apply"
	"archmox.dev/archmox/internal/auth"
	"archmox.dev/archmox/internal/config"
	"archmox.dev/archmox/internal/events"
	"archmox.dev/archmox/internal/network"
	"archmox.dev/archmox/internal/server"
	"archmox.dev/archmox/internal/store"
	"archmox.dev/archmox/internal/tasks"
)

const (
	rtBase    = "/var/lib/archmox-test/ct"
	rtNet     = "amxtest-ct"
	rtBridge  = "amxtbr-ct"
	rtSubnet  = "10.251.91"
	rtTmplDir = "/var/lib/archmox-test/ct/storage/local/template/cache"
)

type rtResolver struct{}

func (rtResolver) Resolve(ctx context.Context, id string) (network.Attachment, error) {
	if id != rtNet {
		return network.Attachment{}, api.NotFound("network %s", id)
	}
	return network.Attachment{Kind: "network", Bridge: rtBridge, LibvirtNetwork: rtNet}, nil
}
func (rtResolver) FindByBridge(context.Context, string) (string, bool, error) { return "", false, nil }
func (rtResolver) FindByLibvirtNetwork(context.Context, string) (string, bool, error) {
	return "", false, nil
}
func (rtResolver) RegisterLibvirt(context.Context, string, string) (api.NetworkConfig, error) {
	return api.NetworkConfig{}, nil
}

func sh(t *testing.T, name string, args ...string) string {
	t.Helper()
	out, err := exec.Command(name, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("%s %v: %v\n%s", name, args, err, out)
	}
	return string(out)
}

// startDHCPServer runs dnsmasq in a throwaway network namespace attached
// to the test bridge by a veth pair. ufw drops DHCP from new bridges to
// the host (INPUT), and archmox tests must not change ufw; traffic into
// the namespace never passes the host's INPUT chain. Bridged traffic is
// not filtered here (br_netfilter is not loaded).
func startDHCPServer(t *testing.T) {
	const ns, hv, nv = "amxtest-dhcp", "amxtv-dhcp", "amxtv-dhcp-ns"
	exec.Command("ip", "netns", "del", ns).Run()
	sh(t, "ip", "netns", "add", ns)
	t.Cleanup(func() { exec.Command("ip", "netns", "del", ns).Run() })
	sh(t, "ip", "link", "add", hv, "type", "veth", "peer", "name", nv)
	t.Cleanup(func() { exec.Command("ip", "link", "del", hv).Run() })
	sh(t, "ip", "link", "set", nv, "netns", ns)
	sh(t, "ip", "link", "set", hv, "master", rtBridge, "up")
	sh(t, "ip", "-n", ns, "addr", "add", rtSubnet+".2/24", "dev", nv)
	sh(t, "ip", "-n", ns, "link", "set", nv, "up")
	sh(t, "ip", "-n", ns, "link", "set", "lo", "up")
	dir := t.TempDir()
	os.Chmod(dir, 0o777)
	cmd := exec.Command("ip", "netns", "exec", ns, "dnsmasq", "--keep-in-foreground", "--conf-file=/dev/null",
		"--port=0", "--interface="+nv, "--bind-interfaces", "--pid-file=",
		"--dhcp-range="+rtSubnet+".150,"+rtSubnet+".160,1h", "--dhcp-leasefile="+filepath.Join(dir, "leases"))
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
}

func ensureTestNetwork(t *testing.T) {
	if exec.Command("virsh", "-c", "qemu:///system", "net-info", rtNet).Run() == nil {
		return
	}
	xml := fmt.Sprintf(`<network>
  <name>%s</name>
  <bridge name='%s' stp='on' delay='0'/>
  <ip address='%s.1' netmask='255.255.255.0'>
    <dhcp><range start='%s.100' end='%s.200'/></dhcp>
  </ip>
</network>`, rtNet, rtBridge, rtSubnet, rtSubnet, rtSubnet)
	f := filepath.Join(t.TempDir(), "net.xml")
	os.WriteFile(f, []byte(xml), 0o644)
	sh(t, "virsh", "-c", "qemu:///system", "net-create", f) // transient: gone on destroy
	t.Cleanup(func() { exec.Command("virsh", "-c", "qemu:///system", "net-destroy", rtNet).Run() })
}

type realHarness struct {
	*harness
	units *systemdUnits
}

func newRealHarness(t *testing.T) *realHarness {
	if os.Getenv("ARCHMOX_IT") != "1" || os.Geteuid() != 0 {
		t.Skip("needs root and ARCHMOX_IT=1")
	}
	if _, err := os.Stat("/usr/bin/lxc-start"); err != nil {
		t.Skip("lxc not installed")
	}
	for _, d := range []string{rtBase + "/lxc", rtTmplDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	ensureTestNetwork(t)
	startDHCPServer(t)
	dir := t.TempDir()
	os.Chmod(dir, 0o755)
	// lxc-start maps ids with newuidmap, which needs a root range in the
	// real /etc/subuid and /etc/subgid. The module adds one if missing
	// (never overlapping); the test restores the files afterwards.
	for _, f := range []string{"/etc/subuid", "/etc/subgid"} {
		orig, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			cur, _ := os.ReadFile(f)
			if bytes.HasPrefix(cur, orig) && !bytes.Equal(cur, orig) {
				os.WriteFile(f, orig, 0o644)
			}
		})
	}
	st := store.NewMemory()
	tm, err := tasks.Open(tasks.Options{Dir: filepath.Join(dir, "tasks"), Node: "n1", Store: st})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { tm.Close(context.Background()) })
	stor := &fakeStorage{Base: rtBase + "/storage"}
	units := &systemdUnits{LXCPath: rtBase + "/lxc"}
	m := NewModule(stor, rtResolver{}, nil).WithOptions(Options{
		Runner: ExecRunner{}, Units: units, LXCPath: rtBase + "/lxc",
		SubUID: "/etc/subuid", SubGID: "/etc/subgid",
	})
	cfg := config.Defaults()
	deps := &server.Deps{Config: cfg, Node: "n1", Store: st, Tasks: tm, Events: events.NewBus(), RBAC: allowAll{}, Apply: apply.NewRegistry()}
	srv := server.New(deps, rootAuthn{}, m)
	if err := srv.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Stop(context.Background()) })
	return &realHarness{harness: &harness{t: t, m: m, srv: srv, st: st, tm: tm, stor: stor, dir: dir}, units: units}
}

// template downloads (or reuses) the newest default image of os/release.
func (h *realHarness) template(osName, release string) string {
	h.t.Helper()
	ctx := context.Background()
	all, err := h.m.templates.list(ctx)
	if err != nil {
		h.t.Fatal(err)
	}
	var pick api.CTTemplate
	for _, x := range all {
		if x.OS == osName && x.Version == release && strings.Contains(x.Name, "-default_") {
			pick = x
		}
	}
	if pick.Name == "" {
		h.t.Fatalf("no %s %s template in the index", osName, release)
	}
	// Reuse any already-downloaded build of this release.
	if old, _ := filepath.Glob(filepath.Join(rtTmplDir, fmt.Sprintf("%s-%s-default_*", osName, release))); len(old) > 0 {
		return "local:vztmpl/" + filepath.Base(old[len(old)-1])
	}
	want, err := h.m.templates.fetchSHA256(ctx, pick.URL)
	if err != nil {
		h.t.Fatal(err)
	}
	if err := h.m.templates.download(ctx, pick.URL, filepath.Join(rtTmplDir, pick.Name), want, logfLogger(h.t.Logf)); err != nil {
		h.t.Fatal(err)
	}
	return "local:vztmpl/" + pick.Name
}

func (h *realHarness) cleanupCT(vmid int) {
	if os.Getenv("ARCHMOX_KEEP") != "" {
		return
	}
	h.t.Cleanup(func() {
		id := fmt.Sprint(vmid)
		exec.Command("lxc-stop", "-n", id, "-P", rtBase+"/lxc", "-k").Run()
		exec.Command("systemctl", "stop", UnitName(api.VMID(vmid))).Run()
		exec.Command("systemctl", "reset-failed", UnitName(api.VMID(vmid))).Run()
		os.RemoveAll(filepath.Join(rtBase, "lxc", id))
		os.RemoveAll(filepath.Join(rtBase, "storage", "local", "private", id))
	})
}

func (h *realHarness) exec(vmid int, argv ...string) (string, int) {
	h.t.Helper()
	var out, errb bytes.Buffer
	code, err := h.m.driver.Exec(context.Background(), api.VMID(vmid), argv, nil, &out, &errb)
	if err != nil {
		h.t.Fatalf("exec %v: %v %s", argv, err, errb.String())
	}
	return out.String(), code
}

func (h *realHarness) waitIP(vmid int) string {
	h.t.Helper()
	deadline := time.Now().Add(90 * time.Second)
	for time.Now().Before(deadline) {
		var st api.CTStatus
		h.do("GET", fmt.Sprintf("/nodes/n1/lxc/%d/status/current", vmid), nil, &st)
		for _, ip := range st.IPs {
			if strings.HasPrefix(ip, rtSubnet+".") {
				return ip
			}
		}
		time.Sleep(time.Second)
	}
	h.t.Fatalf("CT %d got no address on %s", vmid, rtNet)
	return ""
}

// consoleSees opens the console WebSocket and waits for want in the output.
func (h *realHarness) consoleSees(vmid int, mode, want string) {
	h.t.Helper()
	var tk ConsoleTicketResponse
	if code := h.do("POST", fmt.Sprintf("/nodes/n1/lxc/%d/termproxy", vmid), map[string]any{"mode": mode}, &tk); code != 200 {
		h.t.Fatalf("ticket: %d", code)
	}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.srv.Handler().ServeHTTP(w, r.WithContext(server.WithConnInfo(r.Context(), auth.ConnInfo{PeerUID: 0})))
	}))
	defer ts.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(ts.URL, "http")+tk.WSPath+"?vncticket="+url.QueryEscape(tk.Ticket), &websocket.DialOptions{Subprotocols: []string{"binary"}})
	if err != nil {
		h.t.Fatal(err)
	}
	defer c.Close(websocket.StatusNormalClosure, "")
	c.Write(ctx, websocket.MessageText, []byte(`{"type":"resize","cols":120,"rows":40}`))
	go func() {
		for i := 0; i < 10 && ctx.Err() == nil; i++ {
			c.Write(ctx, websocket.MessageBinary, []byte("\r"))
			time.Sleep(time.Second)
		}
	}()
	var seen strings.Builder
	for {
		_, data, err := c.Read(ctx)
		if err != nil {
			h.t.Fatalf("console: no %q in output: %v\n%q", want, err, seen.String())
		}
		seen.Write(data)
		if strings.Contains(seen.String(), want) {
			return
		}
	}
}

// checkCT runs the per-container acceptance checks on a running CT.
func (h *realHarness) checkCT(t *testing.T, vmid int, name string) {
	h.t = t
	if out, code := h.exec(vmid, "cat", "/etc/hostname"); code != 0 || strings.TrimSpace(out) != name {
		t.Fatalf("hostname %q (exit %d)", out, code)
	}
	if st, _ := h.units.ActiveState(context.Background(), api.VMID(vmid)); st != "active" {
		t.Fatalf("unit %s is %s", UnitName(api.VMID(vmid)), st)
	}
	// uid 0 inside is the mapped host uid outside.
	in, _ := h.m.lxc.info(context.Background(), api.VMID(vmid))
	if st, err := os.Stat(fmt.Sprintf("/proc/%d", in.PID)); err != nil {
		t.Fatal(err)
	} else if o, _ := statOwner(st); o[0] == 0 {
		t.Fatalf("init of an unprivileged CT runs as host root")
	}
	// Memory limit visible in the cgroup.
	dir, err := cgroupDir(in.PID, api.VMID(vmid))
	if err != nil {
		t.Fatal(err)
	}
	if v, _ := readInt(filepath.Join(dir, "memory.max")); v != 256<<20 {
		t.Fatalf("memory.max = %d in %s", v, dir)
	}
	t.Logf("CT %d cgroup %s", vmid, dir)
	var st api.CTStatus
	h.do("GET", fmt.Sprintf("/nodes/n1/lxc/%d/status/current", vmid), nil, &st)
	if st.Status != api.StatusRunning || st.Mem <= 0 || st.MaxMem != 256<<20 {
		t.Fatalf("status %+v", st)
	}
	h.consoleSees(vmid, "console", "login:")
	h.consoleSees(vmid, "shell", "#")

	// Live memory change.
	var upd ConfigUpdate
	h.do("PUT", fmt.Sprintf("/nodes/n1/lxc/%d/config", vmid), map[string]any{"memory": 384}, &upd)
	if v, _ := readInt(filepath.Join(dir, "memory.max")); v != 384<<20 || strings.Join(upd.AppliedLive, ",") != "memory" {
		t.Fatalf("live memory.max = %d (%+v)", v, upd)
	}
	h.do("PUT", fmt.Sprintf("/nodes/n1/lxc/%d/config", vmid), map[string]any{"memory": 256}, &upd)

	// Snapshot + rollback restores a file.
	h.exec(vmid, "sh", "-c", "echo before > /root/marker")
	h.task("POST", fmt.Sprintf("/nodes/n1/lxc/%d/snapshot", vmid), map[string]any{"name": "s1"})
	h.exec(vmid, "sh", "-c", "echo after > /root/marker")
	h.task("POST", fmt.Sprintf("/nodes/n1/lxc/%d/snapshot/s1/rollback", vmid), map[string]any{"start": true})
	if out, _ := h.exec(vmid, "cat", "/root/marker"); strings.TrimSpace(out) != "before" {
		t.Fatalf("after rollback marker = %q", out)
	}
	h.task("DELETE", fmt.Sprintf("/nodes/n1/lxc/%d/snapshot/s1", vmid), nil)
}

func (h *realHarness) shutdown(t *testing.T, vmid int) {
	h.t = t
	start := time.Now()
	h.task("POST", fmt.Sprintf("/nodes/n1/lxc/%d/status/shutdown", vmid), map[string]any{"timeout": 30})
	t.Logf("clean shutdown of %d took %s", vmid, time.Since(start).Round(time.Millisecond))
	if st, _ := h.units.ActiveState(context.Background(), api.VMID(vmid)); st == "active" {
		t.Fatalf("unit still active after shutdown")
	}
}

// TestRealContainers is the WP-ct acceptance run: alpine with a static
// address, debian over DHCP (served from a namespace, see startDHCPServer).
func TestRealContainers(t *testing.T) {
	h := newRealHarness(t)
	alpine := h.template("alpine", "3.22")
	debian := h.template("debian", "trixie")
	for _, id := range []int{9101, 9102, 9103} {
		h.cleanupCT(id)
	}
	create := func(t *testing.T, vmid int, tmpl string, nic map[string]any) {
		h.t = t
		h.task("POST", "/nodes/n1/lxc", map[string]any{
			"vmid": vmid, "hostname": fmt.Sprintf("amxtest-%d", vmid), "ostemplate": tmpl, "memory": 256, "swap": 0,
			"rootfs": map[string]any{"volume": "local:2"}, "nets": map[string]any{"net0": nic}, "password": "amxtest-pw",
		})
		if c := h.config(vmid); !c.Unprivileged {
			t.Fatalf("%+v", c)
		}
		h.task("POST", fmt.Sprintf("/nodes/n1/lxc/%d/status/start", vmid), nil)
	}

	ok := t.Run("alpine-static", func(t *testing.T) {
		create(t, 9102, alpine, map[string]any{"network": rtNet, "ip": rtSubnet + ".12/24", "gw": rtSubnet + ".1"})
		if c := h.config(9102); c.OSType != "alpine" {
			t.Fatal(c.OSType)
		}
		if ip := h.waitIP(9102); ip != rtSubnet+".12" {
			t.Fatalf("static ip %s", ip)
		}
	})
	if !ok {
		t.FailNow()
	}
	ok = t.Run("debian-dhcp", func(t *testing.T) {
		create(t, 9101, debian, map[string]any{"network": rtNet, "ip": "dhcp"})
		if c := h.config(9101); c.OSType != "debian" {
			t.Fatal(c.OSType)
		}
		ip := h.waitIP(9101)
		t.Logf("debian got %s over DHCP", ip)
		if out, code := h.exec(9102, "ping", "-c", "1", "-W", "3", ip); code != 0 {
			t.Fatalf("alpine can't reach debian at %s: %s", ip, out)
		}
	})
	if !ok {
		t.FailNow()
	}
	t.Run("debian-checks", func(t *testing.T) { h.checkCT(t, 9101, "amxtest-9101"); h.shutdown(t, 9101) })
	t.Run("alpine-checks", func(t *testing.T) { h.checkCT(t, 9102, "amxtest-9102"); h.shutdown(t, 9102) })

	// Linked clone of a template boots.
	t.Run("linked-clone", func(t *testing.T) {
		h.t = t
		h.task("POST", "/nodes/n1/lxc/9101/template", nil)
		h.task("POST", "/nodes/n1/lxc/9101/clone", map[string]any{"newid": 9103, "name": "amxtest-9103"})
		h.task("POST", "/nodes/n1/lxc/9103/status/start", nil)
		if out, code := h.exec(9103, "cat", "/etc/hostname"); code != 0 || strings.TrimSpace(out) != "amxtest-9103" {
			t.Fatalf("clone hostname %q", out)
		}
		// The CT survives the daemon: its init is not a descendant of this
		// process, and a fresh D-Bus connection (as after `systemctl
		// restart archmoxd`) still sees the unit running.
		in, _ := h.m.lxc.info(context.Background(), 9103)
		if in.PID <= 0 || isDescendant(in.PID, os.Getpid()) {
			t.Fatalf("container init %d is a child of the daemon process", in.PID)
		}
		h.units.Close()
		if st, err := h.units.ActiveState(context.Background(), 9103); err != nil || st != "active" {
			t.Fatalf("after reconnect: %s %v", st, err)
		}
		h.task("DELETE", "/nodes/n1/lxc/9103?force=1", nil)
	})

	t.Run("delete", func(t *testing.T) {
		h.t = t
		for _, id := range []int{9101, 9102} {
			c := h.config(id)
			root := h.rootfs(c)
			h.task("DELETE", fmt.Sprintf("/nodes/n1/lxc/%d", id), nil)
			if _, err := os.Stat(root); !os.IsNotExist(err) {
				t.Fatalf("rootfs %s left behind", root)
			}
			if _, err := os.Stat(filepath.Join(rtBase, "lxc", fmt.Sprint(id))); !os.IsNotExist(err) {
				t.Fatal("lxc dir left behind")
			}
		}
	})
}

// isDescendant reports whether pid has ancestor among its parents.
func isDescendant(pid, ancestor int) bool {
	for pid > 1 {
		b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
		if err != nil {
			return false
		}
		s := string(b)
		f := strings.Fields(s[strings.LastIndexByte(s, ')')+1:])
		var ppid int
		fmt.Sscan(f[1], &ppid)
		if ppid == ancestor {
			return true
		}
		pid = ppid
	}
	return false
}
