// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package adopt

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	golibvirt "github.com/digitalocean/go-libvirt"
	"github.com/digitalocean/go-libvirt/socket/dialers"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/network"
)

// Pool is a libvirt storage pool (backup and scan only; archmox does not
// use libvirt pools).
type Pool struct {
	Name   string
	Active bool
	XML    string
	Path   string // <target><path> of dir/fs pools
}

// Host is the read-only libvirt view adoption needs beyond hypervisor.Driver:
// networks (backup, registration), pools (backup, scan) and the snapshot
// tree of a domain (blocker check). Nothing in it changes libvirt.
type Host interface {
	Networks(ctx context.Context) ([]network.LVNet, error)
	Pools(ctx context.Context) ([]Pool, error)
	// Snapshots returns the number of snapshots of a domain and whether
	// any of them is external.
	Snapshots(ctx context.Context, domain string) (n int, external bool, err error)
}

// lvHost implements Host on go-libvirt with a lazy (re)connection.
type lvHost struct {
	socket string
	nets   network.Libvirt
	mu     sync.Mutex
	l      *golibvirt.Libvirt
}

// NewHost connects lazily to the libvirt socket ("" = autodetect).
func NewHost(socket string) Host {
	return &lvHost{socket: socket, nets: network.NewLibvirt(socket)}
}

func (h *lvHost) conn() (*golibvirt.Libvirt, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.l != nil && h.l.IsConnected() {
		return h.l, nil
	}
	sock := h.socket
	if sock == "" {
		for _, s := range []string{"/run/libvirt/libvirt-sock", "/run/libvirt/virtqemud-sock"} {
			if _, err := os.Stat(s); err == nil {
				sock = s
				break
			}
		}
	}
	if sock == "" {
		return nil, api.Unavailable("libvirt socket not found")
	}
	l := golibvirt.NewWithDialer(dialers.NewLocal(dialers.WithSocket(sock), dialers.WithLocalTimeout(5*time.Second)))
	if err := l.ConnectToURI(golibvirt.QEMUSystem); err != nil {
		return nil, api.Unavailable("libvirt: %v", err)
	}
	h.l = l
	return l, nil
}

func (h *lvHost) Networks(ctx context.Context) ([]network.LVNet, error) {
	return h.nets.ListNetworks(ctx)
}

func (h *lvHost) Pools(ctx context.Context) ([]Pool, error) {
	l, err := h.conn()
	if err != nil {
		return nil, err
	}
	pools, _, err := l.ConnectListAllStoragePools(1, 0)
	if err != nil {
		return nil, fmt.Errorf("libvirt: %w", err)
	}
	var out []Pool
	for _, p := range pools {
		x, err := l.StoragePoolGetXMLDesc(p, 0)
		if err != nil {
			continue
		}
		pl := Pool{Name: p.Name, XML: x, Path: poolPath(x)}
		if a, err := l.StoragePoolIsActive(p); err == nil {
			pl.Active = a == 1
		}
		out = append(out, pl)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func (h *lvHost) Snapshots(ctx context.Context, domain string) (int, bool, error) {
	l, err := h.conn()
	if err != nil {
		return 0, false, err
	}
	dom, err := l.DomainLookupByName(domain)
	if err != nil {
		var le golibvirt.Error
		if errors.As(err, &le) && le.Code == uint32(golibvirt.ErrNoDomain) {
			return 0, false, api.NotFound("libvirt domain %s not found", domain)
		}
		return 0, false, fmt.Errorf("libvirt: %w", err)
	}
	snaps, _, err := l.DomainListAllSnapshots(dom, 1, 0)
	if err != nil {
		return 0, false, fmt.Errorf("libvirt: %w", err)
	}
	external := false
	for _, s := range snaps {
		x, err := l.DomainSnapshotGetXMLDesc(s, 0)
		if err == nil && (strings.Contains(x, "snapshot='external'") || strings.Contains(x, `snapshot="external"`)) {
			external = true
		}
	}
	return len(snaps), external, nil
}

// poolPath extracts <target><path> from a pool definition.
func poolPath(x string) string {
	i := strings.Index(x, "<target>")
	if i < 0 {
		return ""
	}
	rest := x[i:]
	a := strings.Index(rest, "<path>")
	b := strings.Index(rest, "</path>")
	if a < 0 || b < a {
		return ""
	}
	return strings.TrimSpace(rest[a+len("<path>") : b])
}
