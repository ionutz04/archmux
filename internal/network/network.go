// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

// Package network: host networking (bridges, bonds, VLANs) and libvirt
// networks. Owned by WP-net.
//
// Two kinds of networks can carry guest NICs:
//   - "libvirt" networks (NAT/route/isolated with dnsmasq), managed through
//     libvirt's network API. The host's "default" and "sportradar" are adopted.
//   - Linux "bridge"s, written through a host Backend: NetworkManager (when
//     NM is active, as on omarchyhq) or systemd-networkd. archmox only ever
//     touches connections/files it created (prefix "archmox-").
package network

import (
	"context"

	"archmox.dev/archmox/internal/api"
)

// Attachment tells the VM/CT layers how to plug a NIC into a network.
type Attachment struct {
	Kind           string // "bridge" (<interface type='bridge'>) | "network" (<interface type='network'>)
	Bridge         string // host bridge device (also set for libvirt networks; LXC needs it)
	LibvirtNetwork string // libvirt network name for Kind == "network"
	VLANAware      bool
	MTU            int
}

// Resolver is the consumer contract used by vm, ct and adopt.
type Resolver interface {
	// Resolve maps a network ID on the local node.
	Resolve(ctx context.Context, id string) (Attachment, error)
	FindByBridge(ctx context.Context, bridge string) (id string, ok bool, err error)
	FindByLibvirtNetwork(ctx context.Context, name string) (id string, ok bool, err error)
	// RegisterLibvirt records an existing libvirt network (adoption): stores
	// its XML as base XML and creates the NetworkConfig. No libvirt change.
	RegisterLibvirt(ctx context.Context, name string, baseXML string) (api.NetworkConfig, error)
}

// Backend writes host bridge/bond/vlan config.
type Backend interface {
	Name() string // networkmanager | networkd
	Available(ctx context.Context) bool
	// Current reads host interfaces (physical, bridge, bond, vlan).
	Current(ctx context.Context) ([]api.NetworkConfig, error)
	// Diff renders the change desired vs current as text (no side effects).
	Diff(ctx context.Context, desired []api.NetworkConfig) (string, error)
	// Apply makes the host match desired for archmox-owned interfaces and
	// returns a Checkpoint to restore on timeout/failure.
	Apply(ctx context.Context, desired []api.NetworkConfig) (Checkpoint, error)
	Restore(ctx context.Context, cp Checkpoint) error
}

// Checkpoint is backend-specific rollback state (NM: Checkpoint D-Bus API;
// networkd: copies of the previous .netdev/.network files).
type Checkpoint struct {
	ID      string
	Backend string
	Data    []byte
}
