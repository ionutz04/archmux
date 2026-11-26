// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

// Package container is the consumer contract for the LXC layer (used by
// backup and the console proxy). Implemented by internal/ct (WP-ct) by
// driving the lxc-* tools (lxc-start, lxc-stop, lxc-attach, lxc-info,
// lxc-freeze, lxc-unfreeze, lxc-console) with configs generated under
// /var/lib/lxc/<vmid>/config.
package container

import (
	"context"
	"io"
	"time"

	"archmox.dev/archmox/internal/api"
)

type Driver interface {
	Status(ctx context.Context, vmid api.VMID) (api.CTStatus, error)
	Start(ctx context.Context, vmid api.VMID) error
	Shutdown(ctx context.Context, vmid api.VMID, timeout time.Duration, forceStop bool) error
	Stop(ctx context.Context, vmid api.VMID) error
	Freeze(ctx context.Context, vmid api.VMID) error
	Unfreeze(ctx context.Context, vmid api.VMID) error
	// Exec runs argv inside the container (lxc-attach --clear-env).
	Exec(ctx context.Context, vmid api.VMID, argv []string, stdin io.Reader, stdout, stderr io.Writer) (exitCode int, err error)
	// RootfsPath returns the host path of the mounted rootfs (for backup).
	RootfsPath(ctx context.Context, vmid api.VMID) (string, error)
}
