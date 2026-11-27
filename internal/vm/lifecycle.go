// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package vm

import (
	"context"
	"fmt"
	"time"

	"github.com/digitalocean/go-libvirt"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/server"
	"archmox.dev/archmox/internal/tasks"
)

// powerBlockingLocks: power operations don't take the guest lock but
// refuse to run while these are held (docs/ARCHITECTURE.md §5.5).
var powerBlockingLocks = map[string]bool{api.LockCreate: true, api.LockAdopt: true, api.LockRollback: true, api.LockMigrate: true}

func (m *Module) startTask(r *server.Request, typ string, vmid api.VMID, lock string, fn tasks.WorkerFunc) (any, error) {
	if m.deps.Tasks == nil {
		return nil, api.Unavailable("task manager not configured")
	}
	upid, err := m.deps.Tasks.Start(r.Context(), tasks.Spec{Type: typ, ID: vmid.String(), User: r.Principal.ID(), Lock: lock, VMID: vmid}, fn)
	if err != nil {
		return nil, err
	}
	return api.TaskRef{UPID: upid}, nil
}

type powerReq struct {
	Timeout   int  `json:"timeout,omitempty"`
	ForceStop bool `json:"force_stop,omitempty"`
	ToDisk    bool `json:"todisk,omitempty"`
}

func (m *Module) hPower(r *server.Request) (any, error) {
	cfg, _, err := m.vmFromRequest(r)
	if err != nil {
		return nil, err
	}
	var req powerReq
	if r.HTTP.ContentLength != 0 {
		if err := r.Decode(&req); err != nil {
			return nil, err
		}
	}
	action := r.PathValue("action")
	if powerBlockingLocks[cfg.Lock] {
		return nil, api.Locked("VM %d is locked (%s)", cfg.VMID, cfg.Lock)
	}
	var fn func(ctx context.Context, log tasks.Logger) error
	switch action {
	case "start":
		fn = func(ctx context.Context, log tasks.Logger) error { return m.start(ctx, cfg, log) }
	case "stop":
		fn = func(ctx context.Context, log tasks.Logger) error { return m.stop(ctx, cfg) }
	case "shutdown":
		fn = func(ctx context.Context, log tasks.Logger) error {
			return m.shutdown(ctx, cfg, time.Duration(req.Timeout)*time.Second, req.ForceStop, log)
		}
	case "reboot":
		fn = func(ctx context.Context, log tasks.Logger) error {
			return m.reboot(ctx, cfg, time.Duration(req.Timeout)*time.Second, log)
		}
	case "reset":
		fn = func(ctx context.Context, log tasks.Logger) error { return m.reset(ctx, cfg) }
	case "suspend":
		if req.ToDisk {
			return nil, api.NotSupported("suspend to disk is not implemented")
		}
		fn = func(ctx context.Context, log tasks.Logger) error { return m.suspend(ctx, cfg) }
	case "resume":
		fn = func(ctx context.Context, log tasks.Logger) error { return m.resume(ctx, cfg) }
	default:
		return nil, api.BadRequest("unknown action %q", action)
	}
	return m.startTask(r, "qm"+action, cfg.VMID, "", fn)
}

// start cold-starts a guest: the persistent definition is brought in line
// with the config (pending changes apply now), cloud-init is refreshed if
// its inputs changed, then the domain is created.
func (m *Module) start(ctx context.Context, cfg *api.VMConfig, log tasks.Logger) error {
	if cfg.Template {
		return api.Conflict("VM %d is a template and cannot be started", cfg.VMID)
	}
	st, err := m.domainState(ctx, cfg)
	if err != nil {
		return err
	}
	if st == libvirt.DomainPaused {
		return m.resume(ctx, cfg)
	}
	if isActive(st) {
		log.Printf("VM %d is already running", cfg.VMID)
		return nil
	}
	if cfg.CloudInit != nil && m.Storage != nil {
		if changed, err := m.ensureCloudInit(ctx, cfg, false); err != nil {
			log.Printf("warning: cloud-init ISO not regenerated: %v", err)
		} else if changed {
			log.Printf("cloud-init ISO regenerated")
		}
	}
	if _, err := m.define(ctx, cfg); err != nil {
		return err
	}
	// QEMU runs unprivileged and must reach the images (storage "local" is under 0700 /var/lib/archmox).
	if err := m.access.grant(ctx, diskPaths(cfg, m.env()), log); err != nil {
		return err
	}
	l, d, err := m.lv.domain(ctx, cfg.Libvirt.DomainName)
	if err != nil {
		return err
	}
	if err := l.DomainCreate(d); err != nil {
		return lvErr(err)
	}
	if err := m.savePending(ctx, cfg.VMID, nil); err != nil {
		log.Printf("warning: clearing pending changes: %v", err)
	}
	log.Printf("VM %d started", cfg.VMID)
	m.publish(EventGuestStatus, cfg.VMID, map[string]any{"vmid": cfg.VMID, "status": api.StatusRunning})
	return nil
}

func (m *Module) stop(ctx context.Context, cfg *api.VMConfig) error {
	l, d, err := m.lv.domain(ctx, cfg.Libvirt.DomainName)
	if err != nil {
		return err
	}
	st, _, _ := l.DomainGetState(d, 0)
	if !isActive(libvirt.DomainState(st)) {
		return nil
	}
	if err := l.DomainDestroyFlags(d, libvirt.DomainDestroyDefault); err != nil {
		return lvErr(err)
	}
	m.publish(EventGuestStatus, cfg.VMID, map[string]any{"vmid": cfg.VMID, "status": api.StatusStopped})
	return nil
}

func (m *Module) shutdownTimeout(cfg *api.VMConfig, timeout time.Duration) time.Duration {
	if timeout > 0 {
		return timeout
	}
	if cfg.Boot.Startup.Down > 0 {
		return time.Duration(cfg.Boot.Startup.Down) * time.Second
	}
	return 180 * time.Second
}

func (m *Module) shutdown(ctx context.Context, cfg *api.VMConfig, timeout time.Duration, force bool, log tasks.Logger) error {
	l, d, err := m.lv.domain(ctx, cfg.Libvirt.DomainName)
	if err != nil {
		return err
	}
	st, _, _ := l.DomainGetState(d, 0)
	if !isActive(libvirt.DomainState(st)) {
		return nil
	}
	if libvirt.DomainState(st) == libvirt.DomainPaused {
		if err := l.DomainResume(d); err != nil {
			return lvErr(err)
		}
	}
	if err := l.DomainShutdownFlags(d, libvirt.DomainShutdownDefault); err != nil {
		return lvErr(err)
	}
	timeout = m.shutdownTimeout(cfg, timeout)
	log.Printf("shutdown requested, waiting up to %s", timeout)
	if m.waitState(ctx, cfg.Libvirt.DomainName, timeout, func(s libvirt.DomainState) bool { return !isActive(s) }) {
		m.publish(EventGuestStatus, cfg.VMID, map[string]any{"vmid": cfg.VMID, "status": api.StatusStopped})
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if !force {
		return api.Errorf(500, api.CodeInternal, "VM %d did not shut down within %s", cfg.VMID, timeout)
	}
	log.Printf("timeout; forcing stop")
	return m.stop(ctx, cfg)
}

func (m *Module) reboot(ctx context.Context, cfg *api.VMConfig, timeout time.Duration, log tasks.Logger) error {
	l, d, err := m.lv.domain(ctx, cfg.Libvirt.DomainName)
	if err != nil {
		return err
	}
	st, _, _ := l.DomainGetState(d, 0)
	if !isActive(libvirt.DomainState(st)) {
		return m.start(ctx, cfg, log)
	}
	if err := l.DomainReboot(d, libvirt.DomainRebootDefault); err != nil {
		return lvErr(err)
	}
	log.Printf("reboot requested")
	return nil
}

func (m *Module) reset(ctx context.Context, cfg *api.VMConfig) error {
	l, d, err := m.lv.domain(ctx, cfg.Libvirt.DomainName)
	if err != nil {
		return err
	}
	return lvErr(l.DomainReset(d, 0))
}

func (m *Module) suspend(ctx context.Context, cfg *api.VMConfig) error {
	l, d, err := m.lv.domain(ctx, cfg.Libvirt.DomainName)
	if err != nil {
		return err
	}
	if err := l.DomainSuspend(d); err != nil {
		return lvErr(err)
	}
	m.publish(EventGuestStatus, cfg.VMID, map[string]any{"vmid": cfg.VMID, "status": api.StatusPaused})
	return nil
}

func (m *Module) resume(ctx context.Context, cfg *api.VMConfig) error {
	l, d, err := m.lv.domain(ctx, cfg.Libvirt.DomainName)
	if err != nil {
		return err
	}
	if err := l.DomainResume(d); err != nil {
		return lvErr(err)
	}
	m.publish(EventGuestStatus, cfg.VMID, map[string]any{"vmid": cfg.VMID, "status": api.StatusRunning})
	return nil
}

// waitState polls the domain state until cond holds or timeout passes.
func (m *Module) waitState(ctx context.Context, name string, timeout time.Duration, cond func(libvirt.DomainState) bool) bool {
	deadline := time.Now().Add(timeout)
	for {
		st, err := m.lv.state(ctx, name)
		if err != nil && api.IsCode(err, api.CodeNotFound) {
			return cond(libvirt.DomainShutoff)
		}
		if err == nil && cond(st) {
			return true
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			return false
		}
		if !sleepCtx(ctx, 500*time.Millisecond) {
			return false
		}
	}
}

func (m *Module) hUnlock(r *server.Request) (any, error) {
	cfg, rev, err := m.vmFromRequest(r)
	if err != nil {
		return nil, err
	}
	if cfg.Lock == "" {
		return nil, nil
	}
	cfg.Lock = ""
	if _, err := m.saveConfig(r.Context(), cfg, rev); err != nil {
		return nil, err
	}
	m.log.Info("lock cleared", "vm", cfg.VMID, "by", r.Principal.ID())
	return nil, nil
}

// requireStopped returns a conflict error unless the guest is shut off.
func (m *Module) requireStopped(ctx context.Context, cfg *api.VMConfig, what string) error {
	st, err := m.domainState(ctx, cfg)
	if err != nil {
		return err
	}
	if isActive(st) {
		return api.Conflict("VM %d must be stopped to %s", cfg.VMID, what)
	}
	return nil
}

func taskErr(format string, args ...any) error { return fmt.Errorf(format, args...) }
