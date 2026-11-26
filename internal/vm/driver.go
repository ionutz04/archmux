// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package vm

import (
	"context"
	"strings"
	"time"

	"github.com/digitalocean/go-libvirt"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/hypervisor"
	"archmox.dev/archmox/internal/tasks"
)

// driver implements hypervisor.Driver for the adoption and backup modules.
type driver struct{ m *Module }

var _ hypervisor.Driver = (*driver)(nil)

func (d *driver) ready() error {
	if d.m.deps == nil || d.m.lv == nil {
		return api.Unavailable("vm module not initialised")
	}
	return nil
}

func (d *driver) Domains(ctx context.Context) ([]hypervisor.DomainInfo, error) {
	if err := d.ready(); err != nil {
		return nil, err
	}
	l, err := d.m.lv.get(ctx)
	if err != nil {
		return nil, err
	}
	doms, _, err := l.ConnectListAllDomains(1, 0)
	if err != nil {
		return nil, lvErr(err)
	}
	out := make([]hypervisor.DomainInfo, 0, len(doms))
	for _, dom := range doms {
		info := hypervisor.DomainInfo{Name: dom.Name, UUID: uuidString(dom.UUID)}
		if st, _, err := l.DomainGetState(dom, 0); err == nil {
			info.State = guestStatus(libvirt.DomainState(st))
		}
		if p, err := l.DomainIsPersistent(dom); err == nil {
			info.Persistent = p == 1
		}
		if a, err := l.DomainGetAutostart(dom); err == nil {
			info.Autostart = a == 1
		}
		if x, err := l.DomainGetXMLDesc(dom, libvirt.DomainXMLInactive); err == nil {
			if n, err := ParseXML(x); err == nil {
				info.VMID = metadataVMID(n)
			}
		}
		out = append(out, info)
	}
	return out, nil
}

func (d *driver) DomainXML(ctx context.Context, name string, inactive bool) (string, error) {
	if err := d.ready(); err != nil {
		return "", err
	}
	if inactive {
		return d.m.lv.xmlInactive(ctx, name)
	}
	return d.m.lv.xmlLive(ctx, name)
}

func (d *driver) ParseXML(xml string) (*api.VMConfig, []string, error) {
	return ParseDomainXML(xml)
}

// SetMetadata writes only the archmox <metadata> element
// (virDomainSetMetadata ELEMENT, CONFIG|LIVE): no device is touched.
func (d *driver) SetMetadata(ctx context.Context, name string, vmid api.VMID) error {
	if err := d.ready(); err != nil {
		return err
	}
	l, dom, err := d.m.lv.domain(ctx, name)
	if err != nil {
		return err
	}
	cfg := &api.VMConfig{VMID: vmid, Node: d.m.deps.Node, Libvirt: api.LibvirtBinding{Adopted: true}}
	if stored, _, err := d.m.loadConfig(ctx, vmid); err == nil {
		cfg = stored
	}
	el := metadataElement(cfg, d.m.env())
	el.DelAttr(mdXMLNS)
	xml := setMetadataXML(el.String())
	flags := libvirt.DomainAffectConfig
	if st, _, err := l.DomainGetState(dom, 0); err == nil && isActive(libvirt.DomainState(st)) {
		flags |= libvirt.DomainAffectLive
	}
	err = l.DomainSetMetadata(dom, int32(libvirt.DomainMetadataElement), libvirt.OptString{xml}, libvirt.OptString{mdPrefix}, libvirt.OptString{hypervisor.MetadataNS}, flags)
	return lvErr(err)
}

// setMetadataXML turns the rendered <archmox:guest> element into the form
// virDomainSetMetadata accepts: no namespace declaration and no prefixes.
// libvirt puts the element into the namespace given as uri and prefixes it
// (and its children) with key itself; an element that declares the
// namespace fails with "failed to create a new XML namespace" (libvirt
// 12.8), and prefixes without a declaration are not well-formed.
func setMetadataXML(rendered string) string {
	r := strings.NewReplacer("<"+mdPrefix+":", "<", "</"+mdPrefix+":", "</")
	return r.Replace(rendered)
}

func (d *driver) RemoveMetadata(ctx context.Context, name string) error {
	if err := d.ready(); err != nil {
		return err
	}
	l, dom, err := d.m.lv.domain(ctx, name)
	if err != nil {
		return err
	}
	flags := libvirt.DomainAffectConfig
	if st, _, err := l.DomainGetState(dom, 0); err == nil && isActive(libvirt.DomainState(st)) {
		flags |= libvirt.DomainAffectLive
	}
	err = l.DomainSetMetadata(dom, int32(libvirt.DomainMetadataElement), nil, libvirt.OptString{mdPrefix}, libvirt.OptString{hypervisor.MetadataNS}, flags)
	if err != nil && api.IsCode(lvErr(err), api.CodeNotFound) {
		return nil
	}
	return lvErr(err)
}

func (d *driver) SetAutostart(ctx context.Context, name string, on bool) error {
	if err := d.ready(); err != nil {
		return err
	}
	l, dom, err := d.m.lv.domain(ctx, name)
	if err != nil {
		return err
	}
	v := int32(0)
	if on {
		v = 1
	}
	return lvErr(l.DomainSetAutostart(dom, v))
}

func (d *driver) cfg(ctx context.Context, vmid api.VMID) (*api.VMConfig, error) {
	if err := d.ready(); err != nil {
		return nil, err
	}
	cfg, _, err := d.m.loadConfig(ctx, vmid)
	return cfg, err
}

func (d *driver) Status(ctx context.Context, vmid api.VMID) (api.VMStatus, error) {
	cfg, err := d.cfg(ctx, vmid)
	if err != nil {
		return api.VMStatus{}, err
	}
	return d.m.status(ctx, cfg)
}

func (d *driver) Start(ctx context.Context, vmid api.VMID) error {
	cfg, err := d.cfg(ctx, vmid)
	if err != nil {
		return err
	}
	return d.m.start(ctx, cfg, nopLogger{})
}

func (d *driver) Shutdown(ctx context.Context, vmid api.VMID, timeout time.Duration, forceStop bool) error {
	cfg, err := d.cfg(ctx, vmid)
	if err != nil {
		return err
	}
	return d.m.shutdown(ctx, cfg, timeout, forceStop, nopLogger{})
}

func (d *driver) Stop(ctx context.Context, vmid api.VMID) error {
	cfg, err := d.cfg(ctx, vmid)
	if err != nil {
		return err
	}
	return d.m.stop(ctx, cfg)
}

func (d *driver) Suspend(ctx context.Context, vmid api.VMID) error {
	cfg, err := d.cfg(ctx, vmid)
	if err != nil {
		return err
	}
	return d.m.suspend(ctx, cfg)
}

func (d *driver) Resume(ctx context.Context, vmid api.VMID) error {
	cfg, err := d.cfg(ctx, vmid)
	if err != nil {
		return err
	}
	return d.m.resume(ctx, cfg)
}

func (d *driver) AgentPing(ctx context.Context, vmid api.VMID) error {
	cfg, err := d.cfg(ctx, vmid)
	if err != nil {
		return err
	}
	_, err = d.m.agent(ctx, cfg, "guest-ping", nil)
	return err
}

func (d *driver) FSFreeze(ctx context.Context, vmid api.VMID) error {
	cfg, err := d.cfg(ctx, vmid)
	if err != nil {
		return err
	}
	_, err = d.m.agent(ctx, cfg, "guest-fsfreeze-freeze", nil)
	return err
}

func (d *driver) FSThaw(ctx context.Context, vmid api.VMID) error {
	cfg, err := d.cfg(ctx, vmid)
	if err != nil {
		return err
	}
	_, err = d.m.agent(ctx, cfg, "guest-fsfreeze-thaw", nil)
	return err
}

func (d *driver) QEMUNeedsRestart(ctx context.Context, vmid api.VMID) (bool, error) {
	cfg, err := d.cfg(ctx, vmid)
	if err != nil {
		return false, err
	}
	pid := domainPID(cfg.Libvirt.DomainName)
	if pid == 0 {
		return false, nil
	}
	return qemuNeedsRestart(pid)
}

// ---------------------------------------------------------------- adoption helpers (additive)

// Register stores the config and base XML of an adopted domain without
// touching libvirt (WP-migrate calls SetMetadata separately; see
// docs/ARCHITECTURE.md §15.3). cfg.Libvirt.Adopted is forced on.
func (d *driver) Register(ctx context.Context, cfg *api.VMConfig, baseXML string) error {
	if err := d.ready(); err != nil {
		return err
	}
	if cfg.VMID == 0 || cfg.Libvirt.DomainName == "" {
		return api.BadRequest("vmid and libvirt.domain are required")
	}
	now := time.Now().UTC()
	cfg.Libvirt.Adopted = true
	if cfg.Libvirt.AdoptedAt == nil {
		cfg.Libvirt.AdoptedAt = &now
	}
	if cfg.Node == "" {
		cfg.Node = d.m.deps.Node
	}
	if cfg.ManagedBy == "" {
		cfg.ManagedBy = api.ManagedByAdopt
	}
	if _, err := ParseXML(baseXML); err != nil {
		return api.BadRequest("base XML: %v", err)
	}
	if err := d.m.saveBase(ctx, cfg.VMID, baseXML); err != nil {
		return err
	}
	if _, err := d.m.saveConfig(ctx, cfg, 0); err != nil {
		return err
	}
	d.m.publish(EventGuestConfig, cfg.VMID, cfg)
	return nil
}

// Forget removes the archmox documents of a guest (adoption release). The
// libvirt domain is left as it is.
func (d *driver) Forget(ctx context.Context, vmid api.VMID) error {
	if err := d.ready(); err != nil {
		return err
	}
	if err := d.m.deleteGuestKeys(ctx, vmid); err != nil {
		return err
	}
	d.m.publish(EventGuestConfig, vmid, map[string]any{"vmid": vmid, "deleted": true})
	return nil
}

// Config returns the stored config of a guest.
func (d *driver) Config(ctx context.Context, vmid api.VMID) (*api.VMConfig, error) {
	return d.cfg(ctx, vmid)
}

type nopLogger struct{}

func (nopLogger) Printf(string, ...any) {}
func (nopLogger) Progress(float64)      {}

var _ tasks.Logger = nopLogger{}
