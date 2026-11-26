// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package storage

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	sddbus "github.com/coreos/go-systemd/v22/dbus"
	"github.com/coreos/go-systemd/v22/unit"
	godbus "github.com/godbus/dbus/v5"

	"archmox.dev/archmox/internal/api"
)

// archmoxd has a private mount namespace (ProtectSystem=full), so a
// mount(2) in the daemon would be invisible to libvirt/QEMU. Mounts are
// made by systemd (PID 1, host namespace) as transient .mount units and
// propagate into the daemon's namespace (ARCHITECTURE §11.4).

// MountUnitName returns the systemd unit name for a mount point.
func MountUnitName(where string) string {
	return unit.UnitNamePathEscape(filepath.Clean(where)) + ".mount"
}

// waitJob waits for a systemd job result.
func waitJob(ctx context.Context, ch <-chan string, what string) error {
	select {
	case res := <-ch:
		if res != "done" {
			return fmt.Errorf("%s: systemd job result %q", what, res)
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(90 * time.Second):
		return fmt.Errorf("%s: timed out waiting for systemd", what)
	}
}

// MountTransient mounts what on where with a transient systemd mount unit
// (lives until unmounted or reboot). It is a no-op if where is already a
// mount point.
func MountTransient(ctx context.Context, what, where, fstype, options, desc string) error {
	if ok, _ := isMountPoint(where); ok {
		return nil
	}
	if err := os.MkdirAll(where, 0o755); err != nil {
		return err
	}
	conn, err := sddbus.NewSystemConnectionContext(ctx)
	if err != nil {
		return api.Unavailable("systemd D-Bus: %v", err)
	}
	defer conn.Close()
	name := MountUnitName(where)
	_ = conn.ResetFailedUnitContext(ctx, name)
	props := []sddbus.Property{
		sddbus.PropDescription(desc),
		{Name: "What", Value: godbus.MakeVariant(what)},
		{Name: "Type", Value: godbus.MakeVariant(fstype)},
	}
	if options != "" {
		props = append(props, sddbus.Property{Name: "Options", Value: godbus.MakeVariant(options)})
	}
	ch := make(chan string, 1)
	if _, err := conn.StartTransientUnitContext(ctx, name, "fail", props, ch); err != nil {
		if !strings.Contains(err.Error(), "already exists") && !strings.Contains(err.Error(), "UnitExists") {
			return fmt.Errorf("start %s: %w", name, err)
		}
		// A loaded (inactive) unit of the same name: start it as is.
		if _, err := conn.StartUnitContext(ctx, name, "replace", ch); err != nil {
			return fmt.Errorf("start %s: %w", name, err)
		}
	}
	if err := waitJob(ctx, ch, "mount "+where); err != nil {
		return err
	}
	// Propagation into our namespace is asynchronous.
	if !waitFor(ctx, 5*time.Second, func() bool { ok, _ := isMountPoint(where); return ok }) {
		return fmt.Errorf("%s: mount unit active but not visible in the daemon's namespace", where)
	}
	return nil
}

// UnmountTransient stops the mount unit of where (no-op if not mounted).
func UnmountTransient(ctx context.Context, where string) error {
	conn, err := sddbus.NewSystemConnectionContext(ctx)
	if err != nil {
		return api.Unavailable("systemd D-Bus: %v", err)
	}
	defer conn.Close()
	name := MountUnitName(where)
	ch := make(chan string, 1)
	if _, err := conn.StopUnitContext(ctx, name, "replace", ch); err != nil {
		if strings.Contains(err.Error(), "not loaded") || strings.Contains(err.Error(), "NoSuchUnit") {
			return nil
		}
		return fmt.Errorf("stop %s: %w", name, err)
	}
	if err := waitJob(ctx, ch, "unmount "+where); err != nil {
		return err
	}
	_ = conn.ResetFailedUnitContext(ctx, name)
	waitFor(ctx, 5*time.Second, func() bool { ok, _ := isMountPoint(where); return !ok })
	return nil
}

func nfsWhat(cfg *api.StorageConfig) string {
	srv := cfg.Server
	if strings.Contains(srv, ":") && !strings.HasPrefix(srv, "[") {
		srv = "[" + srv + "]" // IPv6
	}
	return srv + ":" + cfg.Export
}

func nfsMount(ctx context.Context, cfg *api.StorageConfig) error {
	if !have("mount.nfs") {
		return api.Unavailable("nfs storage %s: mount.nfs not found (install nfs-utils)", cfg.ID)
	}
	return MountTransient(ctx, nfsWhat(cfg), basePath(cfg), "nfs", cfg.Options, "archmox storage "+cfg.ID)
}

func nfsUnmount(ctx context.Context, cfg *api.StorageConfig) error {
	return UnmountTransient(ctx, basePath(cfg))
}

// NFSExport is one entry of GET /nodes/{node}/scan/nfs.
type NFSExport struct {
	Path    string `json:"path"`
	Options string `json:"options"`
}

// ScanNFS lists the exports of server (showmount -e).
func ScanNFS(ctx context.Context, server string) ([]NFSExport, error) {
	if server == "" || strings.HasPrefix(server, "-") || strings.ContainsAny(server, " \t\n/") {
		return nil, api.BadRequest("invalid server %q", server)
	}
	if !have("showmount") {
		return nil, api.Unavailable("showmount not found (install nfs-utils)")
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	out, err := run(ctx, "showmount", "--no-headers", "-e", server)
	if err != nil {
		return nil, api.Unavailable("%v", err)
	}
	return parseShowmount(string(out)), nil
}

func parseShowmount(s string) []NFSExport {
	out := []NFSExport{}
	for _, line := range strings.Split(s, "\n") {
		f := strings.Fields(line)
		if len(f) == 0 {
			continue
		}
		e := NFSExport{Path: f[0]}
		if len(f) > 1 {
			e.Options = strings.Join(f[1:], ",")
		}
		out = append(out, e)
	}
	return out
}
