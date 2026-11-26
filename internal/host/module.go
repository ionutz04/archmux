// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

// Package host serves node-level endpoints: /nodes, /nodes/{node}/status,
// prerequisites, services, journal, DNS/time, power and stats/RRD. Owned
// by WP-core. Host shell (termproxy), startall/stopall and updates come
// with their milestones (M3/M5/M7).
package host

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/auth"
	"archmox.dev/archmox/internal/server"
	"archmox.dev/archmox/internal/tasks"
	"archmox.dev/archmox/internal/version"
)

// Runner executes a host command and returns its combined output.
type Runner func(ctx context.Context, name string, args ...string) ([]byte, error)

func execRunner(ctx context.Context, name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = append(os.Environ(), "LC_ALL=C", "SYSTEMD_PAGER=", "SYSTEMD_COLORS=0")
	return cmd.CombinedOutput()
}

// slowRunner is execRunner without the 30 s limit (the caller's context
// bounds it), for checkupdates.
func slowRunner(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	return cmd.CombinedOutput()
}

type Module struct {
	server.NopModule
	deps *server.Deps

	// Overridable for tests.
	FS  ProcFS
	Run Runner
	// RunSlow runs long commands (checkupdates); the caller sets a timeout.
	RunSlow Runner
	Env     Env
	NoLoop  bool // don't start the collector goroutine

	// LookupUser and ShellArgv are overridable for tests (host shell).
	LookupUser func(name string) (*user.User, error)
	ShellArgv  func(unixUser string) []string

	vms  VMDriver
	cts  CTDriver
	stor StorageStatuser

	sleep   func(ctx context.Context, d time.Duration)
	tickets shellTickets

	sampleMu     sync.Mutex
	sampleN      int
	prevCounters map[string]counters
	guestRRD     *RRDSet

	rrd       *RRD
	collector *Collector
	cancel    context.CancelFunc
	wg        sync.WaitGroup

	verOnce  sync.Once
	versions map[string]string
}

func NewModule() *Module {
	return &Module{NopModule: server.NopModule{ModName: "host"}, FS: ProcFS{Root: "/"}, Run: execRunner, RunSlow: slowRunner, Env: HostEnv(),
		LookupUser: user.Lookup, ShellArgv: defaultShellArgv, sleep: sleepCtx, prevCounters: map[string]counters{}, guestRRD: NewRRDSet()}
}

func (m *Module) Init(_ context.Context, d *server.Deps) error {
	m.deps = d
	m.rrd = NewRRD()
	if d.Config != nil {
		m.rrd = LoadRRD(m.rrdPath())
		m.guestRRD = LoadRRDSet(m.guestRRDPath())
	}
	disk := "/"
	if d.Config != nil {
		disk = d.Config.Paths.StateDir
		if _, err := os.Stat(disk); err != nil {
			disk = "/"
		}
	}
	m.collector = NewCollector(m.FS, m.rrd, disk)
	m.collector.OnSample = func(now time.Time) { m.SampleGuests(context.Background(), now) }
	return nil
}

func (m *Module) rrdPath() string {
	if m.deps == nil || m.deps.Config == nil {
		return ""
	}
	return filepath.Join(m.deps.Config.StateFile("rrd"), "node-"+m.deps.Node+".json")
}

func (m *Module) guestRRDPath() string {
	if m.deps == nil || m.deps.Config == nil {
		return ""
	}
	return filepath.Join(m.deps.Config.StateFile("rrd"), "guests-"+m.deps.Node+".json")
}

func (m *Module) save() {
	if p := m.rrdPath(); p != "" {
		if err := m.rrd.Save(p); err != nil {
			server.Logger(m.deps).Warn("saving stats", "err", err)
		}
	}
	if p := m.guestRRDPath(); p != "" {
		if err := m.guestRRD.Save(p); err != nil {
			server.Logger(m.deps).Warn("saving guest stats", "err", err)
		}
	}
}

func (m *Module) Start(ctx context.Context) error {
	if m.NoLoop {
		return nil
	}
	cctx, cancel := context.WithCancel(context.Background())
	m.cancel = cancel
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		m.collector.Run(cctx, m.save, 5*time.Minute)
	}()
	return nil
}

func (m *Module) Stop(context.Context) error {
	if m.cancel != nil {
		m.cancel()
		m.wg.Wait()
		m.save()
	}
	return nil
}

// Collector exposes the stats collector (tests, other sources).
func (m *Module) Collector() *Collector { return m.collector }

func (m *Module) Routes(r server.Router) {
	audit := func(p auth.Priv) server.Perm { return server.Perm{Path: "/nodes/{node}", Privs: []auth.Priv{p}} }
	r.Add(server.Route{Method: "GET", Pattern: "/nodes", Summary: "cluster nodes", Handler: m.listNodes})
	r.Add(server.Route{Method: "GET", Pattern: "/nodes/{node}/status", NodeLocal: true, Perm: audit(auth.SysAudit), Summary: "node status", Handler: m.status})
	r.Add(server.Route{Method: "POST", Pattern: "/nodes/{node}/status", NodeLocal: true, Perm: audit(auth.SysPowerMgmt), Summary: "reboot or shut down the node", Handler: m.power})
	r.Add(server.Route{Method: "GET", Pattern: "/nodes/{node}/prereqs", NodeLocal: true, Perm: audit(auth.SysAudit), Summary: "host prerequisite checks", Handler: m.prereqs})
	r.Add(server.Route{Method: "GET", Pattern: "/nodes/{node}/rrddata", NodeLocal: true, Perm: audit(auth.SysAudit), Summary: "node statistics", Handler: m.rrddata})
	r.Add(server.Route{Method: "POST", Pattern: "/nodes/{node}/startall", NodeLocal: true, Perm: audit(auth.SysPowerMgmt), Summary: "start guests in startup order (onboot)", Handler: m.startAllHandler})
	r.Add(server.Route{Method: "POST", Pattern: "/nodes/{node}/stopall", NodeLocal: true, Perm: audit(auth.SysPowerMgmt), Summary: "shut down all guests in reverse startup order", Handler: m.stopAllHandler})
	r.Add(server.Route{Method: "POST", Pattern: "/nodes/{node}/termproxy", NodeLocal: true, Perm: audit(auth.SysConsole), Summary: "host shell ticket", Handler: m.shellTicket})
	r.Add(server.Route{Method: "GET", Pattern: "/nodes/{node}/termproxy/ws", NodeLocal: true, Raw: true, Summary: "host shell WebSocket (one-time ticket)", Handler: m.shellWS})
	vm := func(p auth.Priv) server.Perm { return server.Perm{Path: "/vms/{vmid}", Privs: []auth.Priv{p}} }
	r.Add(server.Route{Method: "GET", Pattern: "/nodes/{node}/qemu/{vmid}/rrddata", NodeLocal: true, Perm: vm(auth.VMAudit), Summary: "VM statistics", Handler: m.guestRRDData(api.GuestQEMU)})
	r.Add(server.Route{Method: "GET", Pattern: "/nodes/{node}/lxc/{vmid}/rrddata", NodeLocal: true, Perm: vm(auth.VMAudit), Summary: "container statistics", Handler: m.guestRRDData(api.GuestLXC)})
	r.Add(server.Route{Method: "GET", Pattern: "/nodes/{node}/storage/{storage}/rrddata", NodeLocal: true,
		Perm: server.Perm{Path: "/storage/{storage}", Privs: []auth.Priv{auth.DatastoreAudit}}, Summary: "storage statistics", Handler: m.storageRRDData})
	r.Add(server.Route{Method: "GET", Pattern: "/nodes/{node}/services", NodeLocal: true, Perm: audit(auth.SysAudit), Summary: "state of relevant units", Handler: m.services})
	r.Add(server.Route{Method: "POST", Pattern: "/nodes/{node}/services/{service}/{action}", NodeLocal: true, Perm: audit(auth.SysModify), Summary: "start/stop/restart/reload an allow-listed unit", Handler: m.serviceAction})
	r.Add(server.Route{Method: "GET", Pattern: "/nodes/{node}/journal", NodeLocal: true, Perm: audit(auth.SysSyslog), Summary: "journal lines", Handler: m.journal})
	r.Add(server.Route{Method: "GET", Pattern: "/nodes/{node}/dns", NodeLocal: true, Perm: audit(auth.SysAudit), Summary: "resolver configuration", Handler: m.dns})
	r.Add(server.Route{Method: "PUT", Pattern: "/nodes/{node}/dns", NodeLocal: true, Perm: audit(auth.SysModify), Summary: "set the resolver configuration (backend drop-in)", Handler: m.setDNS})
	r.Add(server.Route{Method: "GET", Pattern: "/nodes/{node}/updates", NodeLocal: true, Perm: audit(auth.SysAudit), Summary: "pending pacman updates (checkupdates)", Handler: m.listUpdates})
	r.Add(server.Route{Method: "POST", Pattern: "/nodes/{node}/updates", NodeLocal: true, Perm: audit(auth.SysModify), Summary: "refresh the update list (never upgrades)", Handler: m.refreshUpdates})
	r.Add(server.Route{Method: "GET", Pattern: "/nodes/{node}/updates/changelog", NodeLocal: true, Perm: audit(auth.SysAudit), Summary: "packaging history of a package", Handler: m.changelog})
	r.Add(server.Route{Method: "GET", Pattern: "/nodes/{node}/time", NodeLocal: true, Perm: audit(auth.SysAudit), Summary: "time zone and NTP state", Handler: m.getTime})
	r.Add(server.Route{Method: "PUT", Pattern: "/nodes/{node}/time", NodeLocal: true, Perm: audit(auth.SysModify), Summary: "set the time zone", Handler: m.setTimezone})
}

// ---------------------------------------------------------------- status

func (m *Module) tool(name string, args ...string) string {
	out, err := m.Run(context.Background(), name, args...)
	if err != nil {
		return ""
	}
	line, _, _ := strings.Cut(strings.TrimSpace(string(out)), "\n")
	return line
}

var verRe = regexp.MustCompile(`\d+\.\d+(\.\d+)?`)

func (m *Module) toolVersions() map[string]string {
	m.verOnce.Do(func() {
		m.versions = map[string]string{
			"qemu":    verRe.FindString(m.tool("qemu-system-x86_64", "--version")),
			"libvirt": verRe.FindString(m.tool("libvirtd", "--version")),
			"lxc":     verRe.FindString(m.tool("lxc-start", "--version")),
		}
	})
	return m.versions
}

func (m *Module) nodeID() string {
	if m.deps == nil || m.deps.Config == nil {
		return ""
	}
	b, err := os.ReadFile(m.deps.Config.StateFile("node.json"))
	if err != nil {
		return ""
	}
	var n struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(b, &n)
	return n.ID
}

// LocalNode returns the status of this node.
func (m *Module) LocalNode() api.Node {
	memTotal, memUsed, _, _, _ := m.FS.memInfo()
	n := api.Node{
		Name: m.deps.Node, ID: m.nodeID(), Status: api.NodeOnline, Local: true, Version: version.Version,
		MaxCPU: runtime.NumCPU(), Mem: memUsed, MaxMem: memTotal, Uptime: m.FS.uptime(), Kernel: m.FS.kernel(),
	}
	if last := m.collector.Last(); last != nil {
		n.CPU = last["cpu"]
	}
	v := m.toolVersions()
	n.QEMUVersion, n.LibvirtVersion, n.LXCVersion = v["qemu"], v["libvirt"], v["lxc"]
	return n
}

func (m *Module) status(*server.Request) (any, error) { return m.LocalNode(), nil }

func (m *Module) listNodes(req *server.Request) (any, error) {
	ctx := req.Context()
	local := m.LocalNode()
	if req.Check("/nodes/"+local.Name, auth.SysAudit) != nil {
		local = api.Node{Name: local.Name, ID: local.ID, Status: local.Status, Local: true, Version: local.Version}
	}
	out := []api.Node{local}
	if m.deps.Store != nil {
		ents, err := m.deps.Store.List(ctx, "/cluster/nodes/")
		if err != nil {
			return nil, err
		}
		for _, e := range ents {
			var cn api.ClusterNode
			if json.Unmarshal(e.Value, &cn) != nil || cn.Name == "" || cn.Name == local.Name {
				continue
			}
			st := api.NodeOffline
			if cn.Online {
				st = api.NodeOnline
			}
			out = append(out, api.Node{Name: cn.Name, ID: cn.ID, Status: st, Version: cn.Version, TailscaleIP: cn.TailscaleIP, TailscaleDNS: cn.TailscaleDNS})
		}
	}
	return out, nil
}

// Resources is a system.ResourceSource for the local node row.
func (m *Module) Resources(context.Context) ([]api.Resource, error) {
	n := m.LocalNode()
	r := api.Resource{ID: "node/" + n.Name, Type: "node", Node: n.Name, Name: n.Name, Status: string(n.Status),
		CPU: n.CPU, MaxCPU: n.MaxCPU, Mem: n.Mem, MaxMem: n.MaxMem, Uptime: n.Uptime}
	if last := m.collector.Last(); last != nil {
		r.Disk, r.MaxDisk = int64(last["rootused"]), int64(last["roottotal"])
	}
	return []api.Resource{r}, nil
}

func (m *Module) power(req *server.Request) (any, error) {
	var in struct {
		Command string `json:"command"`
	}
	if err := req.Decode(&in); err != nil {
		return nil, err
	}
	var verb, typ string
	switch in.Command {
	case "reboot":
		verb, typ = "reboot", "srvreboot"
	case "shutdown":
		verb, typ = "poweroff", "srvshutdown"
	default:
		return nil, api.Validation(map[string]string{"command": "must be reboot or shutdown"})
	}
	upid, err := m.deps.Tasks.Start(req.Context(), tasks.Spec{Type: typ, ID: req.Node, User: req.Principal.ID()}, func(ctx context.Context, log tasks.Logger) error {
		log.Printf("systemctl %s", verb)
		out, err := m.Run(ctx, "systemctl", verb)
		if len(out) > 0 {
			log.Printf("%s", strings.TrimSpace(string(out)))
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	return api.TaskRef{UPID: upid}, nil
}

func (m *Module) prereqs(*server.Request) (any, error) {
	return Prereqs(m.deps.Config, m.Env), nil
}

func (m *Module) rrddata(req *server.Request) (any, error) {
	tf := req.HTTP.URL.Query().Get("timeframe")
	rows, ok := m.rrd.Series(tf, time.Now())
	if !ok {
		return nil, api.Validation(map[string]string{"timeframe": "must be hour, day, week, month or year"})
	}
	return rows, nil
}

// ---------------------------------------------------------------- services

// ListedUnits are shown by GET /services.
var ListedUnits = []string{
	"archmoxd.service", "archmox-proxy.service", "archmox-serve.service", "archmox-guests.service",
	"libvirtd.service", "virtqemud.service", "virtlogd.service", "virtlockd.service",
	"tailscaled.service", "lxcfs.service", "NetworkManager.service", "systemd-networkd.service",
	"systemd-resolved.service", "systemd-timesyncd.service", "chronyd.service",
	"docker.service", "ufw.service", "nftables.service",
}

// ActionUnits may be started/stopped/restarted/reloaded through the API.
// Everything that affects networking, Tailscale, Docker or the firewall of
// the host is deliberately absent (host safety), as are units whose stop
// stops guests (archmox-guests, lxcfs).
var ActionUnits = []string{"archmox-proxy.service", "libvirtd.service", "virtqemud.service", "virtlogd.service"}

// Service is one row of GET /services.
type Service struct {
	Name    string `json:"name"`
	Desc    string `json:"desc"`
	Active  string `json:"active"`
	Sub     string `json:"sub"`
	Enabled string `json:"enabled"`
}

func parseShow(out []byte) []Service {
	var res []Service
	var cur Service
	flush := func() {
		if cur.Name != "" {
			res = append(res, cur)
		}
		cur = Service{}
	}
	sc := bufio.NewScanner(strings.NewReader(string(out)))
	for sc.Scan() {
		line := sc.Text()
		if line == "" {
			flush()
			continue
		}
		k, v, _ := strings.Cut(line, "=")
		switch k {
		case "Id":
			cur.Name = v
		case "Description":
			cur.Desc = v
		case "ActiveState":
			cur.Active = v
		case "SubState":
			cur.Sub = v
		case "UnitFileState":
			cur.Enabled = v
		}
	}
	flush()
	return res
}

func (m *Module) services(req *server.Request) (any, error) {
	args := append([]string{"show", "--property=Id,Description,ActiveState,SubState,UnitFileState", "--"}, ListedUnits...)
	out, err := m.Run(req.Context(), "systemctl", args...)
	if err != nil && len(out) == 0 {
		return nil, api.Unavailable("systemctl: %v", err)
	}
	all := parseShow(out)
	res := []Service{}
	for _, s := range all {
		// Units that don't exist on this host show LoadState=not-found and an
		// empty UnitFileState; keep only installed ones.
		if s.Enabled == "" && s.Active == "inactive" {
			continue
		}
		res = append(res, s)
	}
	return res, nil
}

func (m *Module) serviceAction(req *server.Request) (any, error) {
	unit, action := req.PathValue("service"), req.PathValue("action")
	if !strings.Contains(unit, ".") {
		unit += ".service"
	}
	switch action {
	case "start", "stop", "restart", "reload":
	default:
		return nil, api.Validation(map[string]string{"action": "must be start, stop, restart or reload"})
	}
	if !slices.Contains(ActionUnits, unit) {
		return nil, api.Forbidden("unit %s is not in the allow-list (%s)", unit, strings.Join(ActionUnits, ", "))
	}
	upid, err := m.deps.Tasks.Start(req.Context(), tasks.Spec{Type: "srv" + action, ID: strings.TrimSuffix(unit, ".service"), User: req.Principal.ID()},
		func(ctx context.Context, log tasks.Logger) error {
			log.Printf("systemctl %s %s", action, unit)
			out, err := m.Run(ctx, "systemctl", action, "--", unit)
			if s := strings.TrimSpace(string(out)); s != "" {
				log.Printf("%s", s)
			}
			return err
		})
	if err != nil {
		return nil, err
	}
	return api.TaskRef{UPID: upid}, nil
}

// ---------------------------------------------------------------- journal

var unitRe = regexp.MustCompile(`^[A-Za-z0-9@_.:\\-]{1,128}$`)

func (m *Module) journal(req *server.Request) (any, error) {
	q := req.HTTP.URL.Query()
	n := 500
	if v := q.Get("lastentries"); v != "" {
		x, err := strconv.Atoi(v)
		if err != nil || x < 1 || x > 50000 {
			return nil, api.Validation(map[string]string{"lastentries": "1..50000"})
		}
		n = x
	}
	args := []string{"--no-pager", "--output=short-iso", "--lines=" + strconv.Itoa(n)}
	if u := q.Get("unit"); u != "" {
		if !unitRe.MatchString(u) {
			return nil, api.Validation(map[string]string{"unit": "invalid unit name"})
		}
		args = append(args, "--unit="+u)
	}
	for _, k := range []string{"since", "until"} {
		if v := q.Get(k); v != "" {
			if strings.ContainsAny(v, "\n\x00") || len(v) > 64 {
				return nil, api.Validation(map[string]string{k: "invalid time"})
			}
			args = append(args, "--"+k+"="+v)
		}
	}
	out, err := m.Run(req.Context(), "journalctl", args...)
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if msg == "" {
			msg = err.Error()
		}
		return nil, api.BadRequest("journalctl: %s", msg)
	}
	lines := strings.Split(strings.TrimRight(string(out), "\n"), "\n")
	if len(lines) == 1 && lines[0] == "" {
		lines = []string{}
	}
	return lines, nil
}

// ---------------------------------------------------------------- DNS, time

// DNSConfig is the body of GET /nodes/{node}/dns (OpenAPI DNSConfig).
type DNSConfig struct {
	Search  string `json:"search,omitempty"`
	DNS1    string `json:"dns1,omitempty"`
	DNS2    string `json:"dns2,omitempty"`
	DNS3    string `json:"dns3,omitempty"`
	Backend string `json:"backend"`
}

func ParseResolvConf(b []byte) DNSConfig {
	var c DNSConfig
	var ns []string
	sc := bufio.NewScanner(strings.NewReader(string(b)))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) < 2 || strings.HasPrefix(f[0], "#") {
			continue
		}
		switch f[0] {
		case "nameserver":
			ns = append(ns, f[1])
		case "search", "domain":
			c.Search = strings.Join(f[1:], " ")
		}
	}
	for i, p := range []*string{&c.DNS1, &c.DNS2, &c.DNS3} {
		if i < len(ns) {
			*p = ns[i]
		}
	}
	return c
}

// TimeInfo is the body of GET /nodes/{node}/time.
type TimeInfo struct {
	Timezone  string    `json:"timezone"`
	Localtime time.Time `json:"localtime"`
	NTPSynced bool      `json:"ntp_synced"`
}

func (m *Module) getTime(req *server.Request) (any, error) {
	ti := TimeInfo{Localtime: time.Now()}
	if out, err := m.Run(req.Context(), "timedatectl", "show", "--property=Timezone,NTPSynchronized"); err == nil {
		for _, l := range strings.Split(string(out), "\n") {
			k, v, _ := strings.Cut(l, "=")
			switch k {
			case "Timezone":
				ti.Timezone = v
			case "NTPSynchronized":
				ti.NTPSynced = v == "yes"
			}
		}
	}
	if ti.Timezone == "" {
		if t, err := os.Readlink("/etc/localtime"); err == nil {
			_, ti.Timezone, _ = strings.Cut(t, "zoneinfo/")
		}
	}
	return ti, nil
}

var tzRe = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_+-]*(/[A-Za-z0-9_+-]+)*$`)

func (m *Module) setTimezone(req *server.Request) (any, error) {
	var in struct {
		Timezone string `json:"timezone"`
	}
	if err := req.Decode(&in); err != nil {
		return nil, err
	}
	if !tzRe.MatchString(in.Timezone) || strings.Contains(in.Timezone, "..") {
		return nil, api.Validation(map[string]string{"timezone": "invalid time zone"})
	}
	if _, err := os.Stat(filepath.Join("/usr/share/zoneinfo", in.Timezone)); err != nil {
		return nil, api.Validation(map[string]string{"timezone": "unknown time zone " + in.Timezone})
	}
	cur, _ := m.getTime(req)
	if ti, ok := cur.(TimeInfo); ok && ti.Timezone == in.Timezone {
		return api.Updated{Changed: false}, nil
	}
	if out, err := m.Run(req.Context(), "timedatectl", "set-timezone", "--", in.Timezone); err != nil {
		return nil, fmt.Errorf("timedatectl: %s", strings.TrimSpace(string(out)))
	}
	return api.Updated{Changed: true}, nil
}

func itoa(i int) string { return strconv.Itoa(i) }
