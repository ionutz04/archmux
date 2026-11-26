// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package network

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"sync"
	"time"

	golibvirt "github.com/digitalocean/go-libvirt"
	"github.com/digitalocean/go-libvirt/socket/dialers"

	"archmox.dev/archmox/internal/api"
)

// LVNet is a libvirt network as read from libvirtd.
type LVNet struct {
	Name       string
	UUID       string
	Active     bool
	Autostart  bool
	Persistent bool
	XML        string // live XML (inactive XML when the network is not running)
	// InactiveXML is the persistent definition (equal to XML when not active).
	InactiveXML string
}

// Lease is a DHCP lease of a libvirt network (GET .../leases).
type Lease struct {
	MAC      string    `json:"mac"`
	IP       string    `json:"ip"`
	Hostname string    `json:"hostname,omitempty"`
	Expires  time.Time `json:"expires"`
}

// Libvirt is the subset of the libvirt network API archmox uses.
type Libvirt interface {
	ListNetworks(ctx context.Context) ([]LVNet, error)
	GetNetwork(ctx context.Context, name string) (LVNet, error) // api.NotFound if missing
	DefineNetwork(ctx context.Context, xml string) error
	StartNetwork(ctx context.Context, name string) error
	StopNetwork(ctx context.Context, name string) error
	UndefineNetwork(ctx context.Context, name string) error
	SetNetworkAutostart(ctx context.Context, name string, on bool) error
	Leases(ctx context.Context, name string) ([]Lease, error)
}

// libvirtConn is the go-libvirt implementation with lazy (re)connection.
type libvirtConn struct {
	socket string
	mu     sync.Mutex
	l      *golibvirt.Libvirt
}

// NewLibvirt connects lazily to the libvirt daemon socket ("" = autodetect).
func NewLibvirt(socket string) Libvirt { return &libvirtConn{socket: socket} }

func (c *libvirtConn) conn() (*golibvirt.Libvirt, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.l != nil && c.l.IsConnected() {
		return c.l, nil
	}
	sock := c.socket
	if sock == "" {
		for _, s := range []string{"/run/libvirt/libvirt-sock", "/run/libvirt/virtnetworkd-sock"} {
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
	c.l = l
	return l, nil
}

func lvErr(err error, name string) error {
	if err == nil {
		return nil
	}
	var le golibvirt.Error
	if errors.As(err, &le) && le.Code == uint32(golibvirt.ErrNoNetwork) {
		return api.NotFound("libvirt network %s not found", name)
	}
	return fmt.Errorf("libvirt: %w", err)
}

func (c *libvirtConn) describe(l *golibvirt.Libvirt, n golibvirt.Network) (LVNet, error) {
	out := LVNet{Name: n.Name, UUID: uuidString(n.UUID)}
	act, err := l.NetworkIsActive(n)
	if err != nil {
		return out, lvErr(err, n.Name)
	}
	out.Active = act == 1
	if p, err := l.NetworkIsPersistent(n); err == nil {
		out.Persistent = p == 1
	}
	if a, err := l.NetworkGetAutostart(n); err == nil {
		out.Autostart = a == 1
	}
	if out.XML, err = l.NetworkGetXMLDesc(n, 0); err != nil {
		return out, lvErr(err, n.Name)
	}
	out.InactiveXML = out.XML
	if out.Active && out.Persistent {
		if x, err := l.NetworkGetXMLDesc(n, uint32(golibvirt.NetworkXMLInactive)); err == nil {
			out.InactiveXML = x
		}
	}
	return out, nil
}

func uuidString(u golibvirt.UUID) string {
	return fmt.Sprintf("%x-%x-%x-%x-%x", u[0:4], u[4:6], u[6:8], u[8:10], u[10:16])
}

func (c *libvirtConn) ListNetworks(ctx context.Context) ([]LVNet, error) {
	l, err := c.conn()
	if err != nil {
		return nil, err
	}
	nets, _, err := l.ConnectListAllNetworks(1, 0)
	if err != nil {
		return nil, lvErr(err, "")
	}
	var out []LVNet
	for _, n := range nets {
		d, err := c.describe(l, n)
		if err != nil {
			continue // vanished meanwhile
		}
		out = append(out, d)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func (c *libvirtConn) lookup(name string) (*golibvirt.Libvirt, golibvirt.Network, error) {
	l, err := c.conn()
	if err != nil {
		return nil, golibvirt.Network{}, err
	}
	n, err := l.NetworkLookupByName(name)
	if err != nil {
		return nil, n, lvErr(err, name)
	}
	return l, n, nil
}

func (c *libvirtConn) GetNetwork(ctx context.Context, name string) (LVNet, error) {
	l, n, err := c.lookup(name)
	if err != nil {
		return LVNet{}, err
	}
	return c.describe(l, n)
}

func (c *libvirtConn) DefineNetwork(ctx context.Context, x string) error {
	l, err := c.conn()
	if err != nil {
		return err
	}
	_, err = l.NetworkDefineXML(x)
	return lvErr(err, "")
}

func (c *libvirtConn) StartNetwork(ctx context.Context, name string) error {
	l, n, err := c.lookup(name)
	if err != nil {
		return err
	}
	return lvErr(l.NetworkCreate(n), name)
}

func (c *libvirtConn) StopNetwork(ctx context.Context, name string) error {
	l, n, err := c.lookup(name)
	if err != nil {
		return err
	}
	return lvErr(l.NetworkDestroy(n), name)
}

func (c *libvirtConn) UndefineNetwork(ctx context.Context, name string) error {
	l, n, err := c.lookup(name)
	if err != nil {
		return err
	}
	return lvErr(l.NetworkUndefine(n), name)
}

func (c *libvirtConn) SetNetworkAutostart(ctx context.Context, name string, on bool) error {
	l, n, err := c.lookup(name)
	if err != nil {
		return err
	}
	v := int32(0)
	if on {
		v = 1
	}
	return lvErr(l.NetworkSetAutostart(n, v), name)
}

func (c *libvirtConn) Leases(ctx context.Context, name string) ([]Lease, error) {
	l, n, err := c.lookup(name)
	if err != nil {
		return nil, err
	}
	ls, _, err := l.NetworkGetDhcpLeases(n, nil, 1, 0)
	if err != nil {
		return nil, lvErr(err, name)
	}
	out := make([]Lease, 0, len(ls))
	for _, x := range ls {
		le := Lease{IP: x.Ipaddr, Expires: time.Unix(x.Expirytime, 0).UTC()}
		if len(x.Mac) > 0 {
			le.MAC = x.Mac[0]
		}
		if len(x.Hostname) > 0 {
			le.Hostname = x.Hostname[0]
		}
		out = append(out, le)
	}
	return out, nil
}
