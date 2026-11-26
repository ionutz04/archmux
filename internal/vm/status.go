// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package vm

import (
	"context"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/digitalocean/go-libvirt"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/auth"
	"archmox.dev/archmox/internal/server"
)

func (m *Module) hList(r *server.Request) (any, error) {
	cfgs, err := m.listConfigs(r.Context(), m.deps.Node)
	if err != nil {
		return nil, err
	}
	states := m.allStates(r.Context())
	out := make([]api.VMStatus, 0, len(cfgs))
	for _, cfg := range cfgs {
		if err := r.Check("/vms/"+cfg.VMID.String(), auth.VMAudit); err != nil {
			continue
		}
		st := api.VMStatus{VMID: cfg.VMID, Name: cfg.Name, Status: api.StatusStopped, CPUs: cfg.CPU.Sockets * cfg.CPU.Cores,
			MaxMem: int64(cfg.Memory.SizeMiB) << 20, Lock: cfg.Lock, Agent: cfg.Agent.Enabled, MaxDisk: maxDisk(cfg)}
		if s, ok := states[cfg.Libvirt.DomainName]; ok {
			st.Status = guestStatus(s)
		} else if states == nil {
			st.Status = api.StatusUnknown
		}
		out = append(out, st)
	}
	return out, nil
}

// allStates returns domain name -> state for every libvirt domain (nil
// when libvirt is unreachable).
func (m *Module) allStates(ctx context.Context) map[string]libvirt.DomainState {
	l, err := m.lv.get(ctx)
	if err != nil {
		return nil
	}
	doms, _, err := l.ConnectListAllDomains(1, 0)
	if err != nil {
		return nil
	}
	out := map[string]libvirt.DomainState{}
	for _, d := range doms {
		st, _, err := l.DomainGetState(d, 0)
		if err == nil {
			out[d.Name] = libvirt.DomainState(st)
		}
	}
	return out
}

func maxDisk(cfg *api.VMConfig) int64 {
	var n int64
	for _, d := range cfg.Disks {
		if d.Media != "cdrom" {
			n += d.SizeB
		}
	}
	return n
}

func (m *Module) hStatus(r *server.Request) (any, error) {
	cfg, _, err := m.vmFromRequest(r)
	if err != nil {
		return nil, err
	}
	return m.status(r.Context(), cfg)
}

// status builds the runtime view of a guest.
func (m *Module) status(ctx context.Context, cfg *api.VMConfig) (api.VMStatus, error) {
	st := api.VMStatus{VMID: cfg.VMID, Name: cfg.Name, Status: api.StatusStopped, CPUs: cfg.CPU.Sockets * cfg.CPU.Cores,
		MaxMem: int64(cfg.Memory.SizeMiB) << 20, Lock: cfg.Lock, MaxDisk: maxDisk(cfg)}
	hasPending := false
	if p, err := m.loadPending(ctx, cfg.VMID); err == nil && len(p.Live) > 0 {
		hasPending = true
	}
	l, d, err := m.lv.domain(ctx, cfg.Libvirt.DomainName)
	if err != nil {
		if api.IsCode(err, api.CodeNotFound) {
			return st, nil
		}
		st.Status = api.StatusUnknown
		return st, nil
	}
	state, maxMem, mem, vcpus, cpuTime, err := l.DomainGetInfo(d)
	if err != nil {
		return st, lvErr(err)
	}
	st.Status = guestStatus(libvirt.DomainState(state))
	if !isActive(libvirt.DomainState(state)) {
		return st, nil
	}
	st.NeedsRestart = hasPending // pending cold-plug changes (cleared at the next cold start)
	st.MaxMem = int64(maxMem) << 10
	st.Mem = int64(mem) << 10
	st.CPUs = int(vcpus)
	st.CPU = m.cpuFraction(cfg.VMID, cpuTime, int(vcpus))
	if pid := domainPID(cfg.Libvirt.DomainName); pid > 0 {
		st.PID = pid
		st.Uptime = processUptime(pid)
		if nr, err := qemuNeedsRestart(pid); err == nil && nr {
			st.NeedsRestart = true
		}
	}
	if live, err := m.lv.xmlLive(ctx, cfg.Libvirt.DomainName); err == nil {
		if n, err := ParseXML(live); err == nil {
			st.Agent = agentConnected(n)
		}
	}
	m.fillStats(l, d, &st)
	if st.Agent {
		st.IPs = m.agentIPs(l, d)
	}
	return st, nil
}

func agentConnected(live *Node) bool {
	for _, c := range live.Child("devices").Children("channel") {
		t := c.Child("target")
		if t.Attr("name") == "org.qemu.guest_agent.0" && t.Attr("state") == "connected" {
			return true
		}
	}
	return false
}

// cpuFraction derives usage (0..1 of the allocated vCPUs) from consecutive
// cpuTime samples.
func (m *Module) cpuFraction(vmid api.VMID, cpuTime uint64, vcpus int) float64 {
	now := time.Now()
	m.cpuMu.Lock()
	defer m.cpuMu.Unlock()
	prev, ok := m.cpuSamples[vmid]
	m.cpuSamples[vmid] = cpuSample{cpuTime: cpuTime, at: now, vcpus: vcpus}
	if !ok || cpuTime < prev.cpuTime || vcpus == 0 {
		return 0
	}
	dt := now.Sub(prev.at).Seconds()
	if dt <= 0 {
		return 0
	}
	f := float64(cpuTime-prev.cpuTime) / 1e9 / dt / float64(vcpus)
	if f > 1 {
		f = 1
	}
	return f
}

// fillStats adds block and interface counters from GetAllDomainStats.
func (m *Module) fillStats(l *libvirt.Libvirt, d libvirt.Domain, st *api.VMStatus) {
	recs, err := l.ConnectGetAllDomainStats([]libvirt.Domain{d}, uint32(libvirt.DomainStatsBlock|libvirt.DomainStatsInterface), uint32(libvirt.ConnectGetAllDomainsStatsNowait))
	if err != nil {
		return
	}
	for _, rec := range recs {
		for _, p := range rec.Params {
			v := typedInt(p.Value)
			switch {
			case strings.HasPrefix(p.Field, "net.") && strings.HasSuffix(p.Field, ".rx.bytes"):
				st.NetIn += v
			case strings.HasPrefix(p.Field, "net.") && strings.HasSuffix(p.Field, ".tx.bytes"):
				st.NetOut += v
			case strings.HasPrefix(p.Field, "block.") && strings.HasSuffix(p.Field, ".rd.bytes"):
				st.DiskRead += v
			case strings.HasPrefix(p.Field, "block.") && strings.HasSuffix(p.Field, ".wr.bytes"):
				st.DiskWrite += v
			}
		}
	}
}

func typedInt(v libvirt.TypedParamValue) int64 {
	switch x := v.I.(type) {
	case int32:
		return int64(x)
	case uint32:
		return int64(x)
	case int64:
		return x
	case uint64:
		return int64(x)
	case float64:
		return int64(x)
	}
	return 0
}

// agentIPs asks the guest agent for its addresses (loopback excluded).
func (m *Module) agentIPs(l *libvirt.Libvirt, d libvirt.Domain) []string {
	ifaces, err := l.DomainInterfaceAddresses(d, uint32(libvirt.DomainInterfaceAddressesSrcAgent), 0)
	if err != nil {
		return nil
	}
	var out []string
	for _, i := range ifaces {
		if i.Name == "lo" {
			continue
		}
		for _, a := range i.Addrs {
			if strings.HasPrefix(a.Addr, "127.") || strings.HasPrefix(a.Addr, "fe80:") || a.Addr == "::1" {
				continue
			}
			out = append(out, a.Addr)
		}
	}
	return out
}

// processUptime returns seconds since the process started (0 if unknown).
func processUptime(pid int) int64 {
	start := processStart(pid)
	if start.IsZero() {
		return 0
	}
	return int64(time.Since(start).Seconds())
}

// processStart reads the start time of a process from /proc.
func processStart(pid int) time.Time {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return time.Time{}
	}
	s := string(b)
	// field 22 (starttime) follows the ")" that ends the comm field
	i := strings.LastIndexByte(s, ')')
	if i < 0 {
		return time.Time{}
	}
	fields := strings.Fields(s[i+1:])
	if len(fields) < 20 {
		return time.Time{}
	}
	ticks, err := strconv.ParseInt(fields[19], 10, 64)
	if err != nil {
		return time.Time{}
	}
	btime := bootTime()
	if btime.IsZero() {
		return time.Time{}
	}
	return btime.Add(time.Duration(ticks) * time.Second / 100)
}

func bootTime() time.Time {
	b, err := os.ReadFile("/proc/stat")
	if err != nil {
		return time.Time{}
	}
	for _, line := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(line, "btime ") {
			v, err := strconv.ParseInt(strings.TrimSpace(strings.TrimPrefix(line, "btime ")), 10, 64)
			if err == nil {
				return time.Unix(v, 0)
			}
		}
	}
	return time.Time{}
}
