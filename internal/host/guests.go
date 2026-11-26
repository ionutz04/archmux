// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package host

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
	"time"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/server"
	"archmox.dev/archmox/internal/store"
	"archmox.dev/archmox/internal/tasks"
)

// VMDriver is the part of hypervisor.Driver the host module uses.
type VMDriver interface {
	Status(ctx context.Context, vmid api.VMID) (api.VMStatus, error)
	Start(ctx context.Context, vmid api.VMID) error
	Shutdown(ctx context.Context, vmid api.VMID, timeout time.Duration, forceStop bool) error
}

// CTDriver is the part of container.Driver the host module uses.
type CTDriver interface {
	Status(ctx context.Context, vmid api.VMID) (api.CTStatus, error)
	Start(ctx context.Context, vmid api.VMID) error
	Shutdown(ctx context.Context, vmid api.VMID, timeout time.Duration, forceStop bool) error
}

// StorageStatuser lists the status of the storages of this node
// (storage.LocalManager).
type StorageStatuser interface {
	NodeStatus(ctx context.Context) ([]api.StorageStatus, error)
}

// SetGuests wires the guest and storage back ends used by the stats
// collector and by startall/stopall. Any argument may be nil.
func (m *Module) SetGuests(vms VMDriver, cts CTDriver, st StorageStatuser) {
	m.vms, m.cts, m.stor = vms, cts, st
}

// guestEntry is what startall/stopall and the sampler need from a guest
// config document.
type guestEntry struct {
	Type     api.GuestType
	VMID     api.VMID
	Name     string
	Template bool
	Adopted  bool
	OnBoot   bool
	Startup  api.StartupOrder
}

// localGuests lists the guests placed on this node (store config docs).
func (m *Module) localGuests(ctx context.Context) ([]guestEntry, error) {
	if m.deps == nil || m.deps.Store == nil {
		return nil, nil
	}
	var out []guestEntry
	for _, gt := range []api.GuestType{api.GuestQEMU, api.GuestLXC} {
		ents, err := m.deps.Store.List(ctx, store.PrefixGuests+string(gt)+"/")
		if err != nil {
			return nil, err
		}
		for _, e := range ents {
			if !strings.HasSuffix(e.Key, "/config") {
				continue
			}
			var d struct {
				VMID     api.VMID `json:"vmid"`
				Name     string   `json:"name"`
				Hostname string   `json:"hostname"`
				Node     string   `json:"node"`
				Template bool     `json:"template"`
				Boot     struct {
					OnBoot  bool             `json:"onboot"`
					Startup api.StartupOrder `json:"startup"`
				} `json:"boot"`
				OnBoot  bool             `json:"onboot"`
				Startup api.StartupOrder `json:"startup"`
				Libvirt struct {
					Adopted bool `json:"adopted"`
				} `json:"libvirt"`
			}
			if json.Unmarshal(e.Value, &d) != nil || d.VMID == 0 || d.Node != m.deps.Node {
				continue
			}
			g := guestEntry{Type: gt, VMID: d.VMID, Name: d.Name, Template: d.Template, Adopted: d.Libvirt.Adopted}
			if g.Name == "" {
				g.Name = d.Hostname
			}
			if gt == api.GuestQEMU {
				g.OnBoot, g.Startup = d.Boot.OnBoot, d.Boot.Startup
			} else {
				g.OnBoot, g.Startup = d.OnBoot, d.Startup
			}
			out = append(out, g)
		}
	}
	return out, nil
}

func (g guestEntry) label() string {
	return fmt.Sprintf("%s %d (%s)", g.Type, g.VMID, g.Name)
}

func (g guestEntry) order() int {
	if g.Startup.Order <= 0 {
		return math.MaxInt // unordered guests come last
	}
	return g.Startup.Order
}

// sortStartOrder sorts by startup order ascending, then VMID.
func sortStartOrder(gs []guestEntry) {
	sort.SliceStable(gs, func(i, j int) bool {
		if gs[i].order() != gs[j].order() {
			return gs[i].order() < gs[j].order()
		}
		return gs[i].VMID < gs[j].VMID
	})
}

func (m *Module) running(ctx context.Context, g guestEntry) (bool, error) {
	switch g.Type {
	case api.GuestQEMU:
		if m.vms == nil {
			return false, fmt.Errorf("no VM driver")
		}
		s, err := m.vms.Status(ctx, g.VMID)
		return s.Status == api.StatusRunning || s.Status == api.StatusPaused, err
	default:
		if m.cts == nil {
			return false, fmt.Errorf("no container driver")
		}
		s, err := m.cts.Status(ctx, g.VMID)
		return s.Status == api.StatusRunning || s.Status == api.StatusPaused, err
	}
}

func (m *Module) startGuest(ctx context.Context, g guestEntry) error {
	if g.Type == api.GuestQEMU {
		if m.vms == nil {
			return fmt.Errorf("no VM driver")
		}
		return m.vms.Start(ctx, g.VMID)
	}
	if m.cts == nil {
		return fmt.Errorf("no container driver")
	}
	return m.cts.Start(ctx, g.VMID)
}

func (m *Module) shutdownGuest(ctx context.Context, g guestEntry, timeout time.Duration) error {
	if g.Type == api.GuestQEMU {
		if m.vms == nil {
			return fmt.Errorf("no VM driver")
		}
		return m.vms.Shutdown(ctx, g.VMID, timeout, true)
	}
	if m.cts == nil {
		return fmt.Errorf("no container driver")
	}
	return m.cts.Shutdown(ctx, g.VMID, timeout, true)
}

func sleepCtx(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

// DefaultShutdownTimeout is used when a guest has no startup.down.
const DefaultShutdownTimeout = 180 * time.Second

// StartAll starts the guests of this node in startup order. With only
// empty it honours onboot (onboot=true) or takes every guest
// (onboot=false); with only set it starts exactly those VMIDs. Templates
// and guests that already run are skipped. Adopted VMs are left to
// libvirt (autostart / libvirt-guests, DECISIONS 3) unless named in only.
// After a guest with startup.up > 0 the next one waits that many seconds.
// A failing guest does not stop the others; the error lists the failures.
func (m *Module) StartAll(ctx context.Context, log tasks.Logger, onboot bool, only map[api.VMID]bool) error {
	all, err := m.localGuests(ctx)
	if err != nil {
		return err
	}
	var todo []guestEntry
	for _, g := range all {
		switch {
		case g.Template:
			continue
		case only != nil && !only[g.VMID]:
			continue
		case only == nil && g.Adopted:
			log.Printf("skip %s: adopted guests are started by libvirt, not archmox", g.label())
			continue
		case only == nil && onboot && !g.OnBoot:
			continue
		}
		todo = append(todo, g)
	}
	sortStartOrder(todo)
	if len(todo) == 0 {
		log.Printf("no guests to start")
		return nil
	}
	var failed []string
	for i, g := range todo {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		run, err := m.running(ctx, g)
		if err != nil {
			log.Printf("%s: status: %v", g.label(), err)
			failed = append(failed, fmt.Sprint(g.VMID))
			continue
		}
		if run {
			log.Printf("%s: already running", g.label())
			continue
		}
		log.Printf("starting %s", g.label())
		if err := m.startGuest(ctx, g); err != nil {
			log.Printf("%s: start failed: %v", g.label(), err)
			failed = append(failed, fmt.Sprint(g.VMID))
			continue
		}
		if up := g.Startup.Up; up > 0 && i < len(todo)-1 {
			log.Printf("waiting %d s before the next guest", up)
			m.sleep(ctx, time.Duration(up)*time.Second)
		}
	}
	if len(failed) > 0 {
		return fmt.Errorf("failed to start: %s", strings.Join(failed, ", "))
	}
	return nil
}

// StopAll shuts down the running guests of this node in reverse startup
// order. Guests of one order are stopped in parallel; each gets its
// startup.down (default 180 s) before it is forced off. Adopted VMs are
// left to libvirt-guests.
func (m *Module) StopAll(ctx context.Context, log tasks.Logger) error {
	all, err := m.localGuests(ctx)
	if err != nil {
		return err
	}
	var todo []guestEntry
	for _, g := range all {
		if g.Template {
			continue
		}
		if g.Adopted {
			log.Printf("skip %s: adopted guests are stopped by libvirt-guests, not archmox", g.label())
			continue
		}
		run, err := m.running(ctx, g)
		if err != nil || !run {
			continue
		}
		todo = append(todo, g)
	}
	sortStartOrder(todo)
	// reverse, then group by order
	for i, j := 0, len(todo)-1; i < j; i, j = i+1, j-1 {
		todo[i], todo[j] = todo[j], todo[i]
	}
	var (
		mu     sync.Mutex
		failed []string
	)
	for i := 0; i < len(todo); {
		j := i
		for j < len(todo) && todo[j].order() == todo[i].order() {
			j++
		}
		var wg sync.WaitGroup
		for _, g := range todo[i:j] {
			wg.Add(1)
			go func() {
				defer wg.Done()
				to := DefaultShutdownTimeout
				if g.Startup.Down > 0 {
					to = time.Duration(g.Startup.Down) * time.Second
				}
				log.Printf("shutting down %s (timeout %s)", g.label(), to)
				if err := m.shutdownGuest(ctx, g, to); err != nil {
					log.Printf("%s: shutdown failed: %v", g.label(), err)
					mu.Lock()
					failed = append(failed, fmt.Sprint(g.VMID))
					mu.Unlock()
				}
			}()
		}
		wg.Wait()
		i = j
	}
	if len(failed) > 0 {
		return fmt.Errorf("failed to stop: %s", strings.Join(failed, ", "))
	}
	return nil
}

func (m *Module) startAllHandler(req *server.Request) (any, error) {
	var in struct {
		OnBoot *bool `json:"onboot"`
		VMs    []int `json:"vms"`
	}
	if req.HTTP.ContentLength != 0 {
		if err := req.Decode(&in); err != nil && !isEOF(err) {
			return nil, err
		}
	}
	onboot := in.OnBoot == nil || *in.OnBoot
	var only map[api.VMID]bool
	if len(in.VMs) > 0 {
		only = map[api.VMID]bool{}
		for _, v := range in.VMs {
			id := api.VMID(v)
			if id < api.MinVMID || id > api.MaxVMID {
				return nil, api.Validation(map[string]string{"vms": fmt.Sprintf("invalid VMID %d", v)})
			}
			only[id] = true
		}
	}
	upid, err := m.deps.Tasks.Start(req.Context(), tasks.Spec{Type: "startall", ID: req.Node, User: req.Principal.ID()},
		func(ctx context.Context, log tasks.Logger) error { return m.StartAll(ctx, log, onboot, only) })
	if err != nil {
		return nil, err
	}
	return api.TaskRef{UPID: upid}, nil
}

func (m *Module) stopAllHandler(req *server.Request) (any, error) {
	upid, err := m.deps.Tasks.Start(req.Context(), tasks.Spec{Type: "stopall", ID: req.Node, User: req.Principal.ID()},
		func(ctx context.Context, log tasks.Logger) error { return m.StopAll(ctx, log) })
	if err != nil {
		return nil, err
	}
	return api.TaskRef{UPID: upid}, nil
}

func isEOF(err error) bool { return strings.Contains(err.Error(), "EOF") }

// ---------------------------------------------------------------- sampling

type counters struct {
	t                                time.Time
	netIn, netOut, diskRead, diskWrt int64
}

func rate(cur, prev int64, dt float64) float64 {
	if cur < prev || dt <= 0 {
		return 0 // counter reset (guest restarted)
	}
	return float64(cur-prev) / dt
}

// SampleGuests records one sample for every running guest of this node
// and (every sixth call, i.e. once a minute) for every storage.
func (m *Module) SampleGuests(ctx context.Context, now time.Time) {
	m.sampleMu.Lock()
	m.sampleN++
	n := m.sampleN
	m.sampleMu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()

	guests, err := m.localGuests(ctx)
	if err != nil {
		return
	}
	keep := map[string]bool{}
	var wg sync.WaitGroup
	sem := make(chan struct{}, 8)
	for _, g := range guests {
		key := fmt.Sprintf("%s/%d", g.Type, g.VMID)
		keep[key] = true
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			m.sampleGuest(ctx, now, key, g)
		}()
	}
	wg.Wait()

	if m.stor != nil && n%6 == 1 {
		if list, err := m.stor.NodeStatus(ctx); err == nil {
			for _, s := range list {
				key := "storage/" + s.Storage
				keep[key] = true
				if !s.Active {
					continue
				}
				m.guestRRD.Add(key, now, map[string]float64{"total": float64(s.Total), "used": float64(s.Used), "avail": float64(s.Avail)})
			}
		}
	}
	if n%360 == 0 && m.stor != nil {
		// hourly: forget archives of deleted guests and storages (kept
		// for a week). keep also holds every configured storage.
		if list, err := m.stor.NodeStatus(ctx); err == nil {
			for _, s := range list {
				keep["storage/"+s.Storage] = true
			}
			m.guestRRD.Prune(keep, now, 7*24*time.Hour)
		}
	}
}

func (m *Module) sampleGuest(ctx context.Context, now time.Time, key string, g guestEntry) {
	var (
		v map[string]float64
		c counters
	)
	switch g.Type {
	case api.GuestQEMU:
		if m.vms == nil {
			return
		}
		s, err := m.vms.Status(ctx, g.VMID)
		if err != nil || s.Status != api.StatusRunning {
			m.forgetCounters(key)
			return
		}
		v = map[string]float64{"cpu": s.CPU, "maxcpu": float64(s.CPUs), "mem": float64(s.Mem), "maxmem": float64(s.MaxMem), "disk": float64(s.Disk), "maxdisk": float64(s.MaxDisk)}
		c = counters{t: now, netIn: s.NetIn, netOut: s.NetOut, diskRead: s.DiskRead, diskWrt: s.DiskWrite}
	default:
		if m.cts == nil {
			return
		}
		s, err := m.cts.Status(ctx, g.VMID)
		if err != nil || s.Status != api.StatusRunning {
			m.forgetCounters(key)
			return
		}
		v = map[string]float64{"cpu": s.CPU, "maxcpu": float64(s.CPUs), "mem": float64(s.Mem), "maxmem": float64(s.MaxMem), "disk": float64(s.Disk), "maxdisk": float64(s.MaxDisk)}
		c = counters{t: now, netIn: s.NetIn, netOut: s.NetOut}
	}
	m.sampleMu.Lock()
	prev, ok := m.prevCounters[key]
	m.prevCounters[key] = c
	m.sampleMu.Unlock()
	if !ok {
		return // first sample only primes the counters
	}
	dt := c.t.Sub(prev.t).Seconds()
	v["netin"] = rate(c.netIn, prev.netIn, dt)
	v["netout"] = rate(c.netOut, prev.netOut, dt)
	if g.Type == api.GuestQEMU {
		v["diskread"] = rate(c.diskRead, prev.diskRead, dt)
		v["diskwrite"] = rate(c.diskWrt, prev.diskWrt, dt)
	}
	m.guestRRD.Add(key, now, v)
}

func (m *Module) forgetCounters(key string) {
	m.sampleMu.Lock()
	delete(m.prevCounters, key)
	m.sampleMu.Unlock()
}

// ---------------------------------------------------------------- rrddata

func (m *Module) guestRRDData(gt api.GuestType) server.Handler {
	return func(req *server.Request) (any, error) {
		vmid, err := req.VMID()
		if err != nil {
			return nil, err
		}
		exists, err := m.guestExists(req.Context(), gt, vmid)
		if err != nil {
			return nil, err
		}
		if !exists {
			return nil, api.NotFound("%s %d does not exist on this node", gt, vmid)
		}
		return m.series(fmt.Sprintf("%s/%d", gt, vmid), req)
	}
}

func (m *Module) guestExists(ctx context.Context, gt api.GuestType, vmid api.VMID) (bool, error) {
	key := store.KeyVM(int(vmid))
	if gt == api.GuestLXC {
		key = store.KeyCT(int(vmid))
	}
	if m.deps.Store == nil {
		return false, nil
	}
	e, err := m.deps.Store.Get(ctx, key)
	if err != nil {
		if api.IsCode(err, api.CodeNotFound) {
			return false, nil
		}
		return false, err
	}
	var d struct {
		Node string `json:"node"`
	}
	_ = json.Unmarshal(e.Value, &d)
	return d.Node == m.deps.Node, nil
}

func (m *Module) storageRRDData(req *server.Request) (any, error) {
	id := req.PathValue("storage")
	if m.deps.Store != nil {
		if _, err := m.deps.Store.Get(req.Context(), store.KeyStorage(id)); err != nil {
			if api.IsCode(err, api.CodeNotFound) {
				return nil, api.NotFound("storage %q does not exist", id)
			}
			return nil, err
		}
	}
	return m.series("storage/"+id, req)
}

func (m *Module) series(key string, req *server.Request) (any, error) {
	tf := req.HTTP.URL.Query().Get("timeframe")
	rows, ok := m.guestRRD.Series(key, tf, time.Now())
	if !ok {
		return nil, api.Validation(map[string]string{"timeframe": "must be hour, day, week, month or year"})
	}
	return rows, nil
}
