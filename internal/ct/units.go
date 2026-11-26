// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package ct

import (
	"context"
	"fmt"
	"os"
	"sync"

	sddbus "github.com/coreos/go-systemd/v22/dbus"
	godbus "github.com/godbus/dbus/v5"

	"archmox.dev/archmox/internal/api"
)

// Units supervises containers as systemd services. Each container runs as
// archmox-ct@<vmid>.service (`lxc-start -F`, Delegate=yes), so it lives in
// its own unit, survives `systemctl restart archmoxd`, and is not a child
// of the daemon.
type Units interface {
	// Start starts the unit and waits for the job to finish.
	Start(ctx context.Context, vmid api.VMID) error
	// ActiveState returns systemd's ActiveState ("active", "inactive", "failed", ...).
	ActiveState(ctx context.Context, vmid api.VMID) (string, error)
}

// UnitName is the service name of a container.
func UnitName(vmid api.VMID) string { return fmt.Sprintf("archmox-ct@%d.service", vmid) }

// templateUnitPaths are where the packaged archmox-ct@.service can live.
var templateUnitPaths = []string{
	"/etc/systemd/system/archmox-ct@.service",
	"/usr/lib/systemd/system/archmox-ct@.service",
}

// systemdUnits talks to systemd over D-Bus. If the packaged template unit
// is installed (and lxc.path is the packaged /var/lib/lxc) it starts an
// instance of it; otherwise (development, custom lxc.path) it starts a
// transient unit with the same name and settings.
type systemdUnits struct {
	LXCPath string
	mu      sync.Mutex
	conn    *sddbus.Conn
}

func (u *systemdUnits) get(ctx context.Context) (*sddbus.Conn, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.conn != nil && u.conn.Connected() {
		return u.conn, nil
	}
	c, err := sddbus.NewSystemConnectionContext(ctx)
	if err != nil {
		return nil, api.Unavailable("systemd D-Bus: %v", err)
	}
	u.conn = c
	return c, nil
}

func (u *systemdUnits) Close() {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.conn != nil {
		u.conn.Close()
		u.conn = nil
	}
}

func templateInstalled() bool {
	for _, p := range templateUnitPaths {
		if _, err := os.Stat(p); err == nil {
			return true
		}
	}
	return false
}

func (u *systemdUnits) useTemplate() bool {
	return u.LXCPath == "/var/lib/lxc" && templateInstalled()
}

// unit is the unit name of a container: the template instance, or, for a
// transient unit next to an installed template (a development daemon with
// its own lxc.path), "archmox-ct-<vmid>.service": systemd refuses a
// transient unit named like an instance of an existing template.
func (u *systemdUnits) unit(vmid api.VMID) string {
	if !u.useTemplate() && templateInstalled() {
		return fmt.Sprintf("archmox-ct-%d.service", vmid)
	}
	return UnitName(vmid)
}

func (u *systemdUnits) Start(ctx context.Context, vmid api.VMID) error {
	c, err := u.get(ctx)
	if err != nil {
		return err
	}
	name := u.unit(vmid)
	_ = c.ResetFailedUnitContext(ctx, name)
	ch := make(chan string, 1)
	if u.useTemplate() {
		_, err = c.StartUnitContext(ctx, name, "replace", ch)
	} else {
		id := vmid.String()
		stop := sddbus.PropExecStart([]string{"/usr/bin/lxc-stop", "-n", id, "-P", u.LXCPath, "-t", "60"}, false)
		stop.Name = "ExecStop"
		props := []sddbus.Property{
			sddbus.PropDescription("archmox container " + id),
			sddbus.PropType("simple"),
			sddbus.PropExecStart([]string{"/usr/bin/lxc-start", "-F", "-n", id, "-P", u.LXCPath}, true),
			stop,
			{Name: "Delegate", Value: godbus.MakeVariant(true)},
			{Name: "KillMode", Value: godbus.MakeVariant("mixed")},
			{Name: "TimeoutStopUSec", Value: godbus.MakeVariant(uint64(90_000_000))},
			{Name: "CollectMode", Value: godbus.MakeVariant("inactive-or-failed")},
			sddbus.PropAfter("lxcfs.service", "network-online.target"),
		}
		_, err = c.StartTransientUnitContext(ctx, name, "replace", props, ch)
	}
	if err != nil {
		return fmt.Errorf("start %s: %w", name, err)
	}
	select {
	case res := <-ch:
		if res != "done" {
			return fmt.Errorf("start %s: job %s (see journalctl -u %s)", name, res, name)
		}
	case <-ctx.Done():
		return ctx.Err()
	}
	return nil
}

func (u *systemdUnits) ActiveState(ctx context.Context, vmid api.VMID) (string, error) {
	c, err := u.get(ctx)
	if err != nil {
		return "", err
	}
	p, err := c.GetUnitPropertyContext(ctx, u.unit(vmid), "ActiveState")
	if err != nil {
		return "", err
	}
	s, _ := p.Value.Value().(string)
	return s, nil
}
