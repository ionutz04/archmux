// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package network

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"archmox.dev/archmox/internal/api"
)

// Runner executes host commands (iptables, nft, networkctl, ip). Tests use
// a fake.
type Runner interface {
	Run(ctx context.Context, stdin []byte, name string, args ...string) ([]byte, error)
}

// ExecRunner runs commands with os/exec.
type ExecRunner struct{}

func (ExecRunner) Run(ctx context.Context, stdin []byte, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var out, errb bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errb
	if err := cmd.Run(); err != nil {
		return out.Bytes(), fmt.Errorf("%s %s: %v: %s", name, strings.Join(args, " "), err, strings.TrimSpace(errb.String()))
	}
	return out.Bytes(), nil
}

// Link is a host network interface as seen in sysfs.
type Link struct {
	Name     string
	Kind     string // physical | wireless | bridge | bond | vlan | tun | veth | loopback | virtual
	MAC      string
	MTU      int
	Up       bool
	Master   string
	Addrs    []string // CIDRs
	Physical bool
}

// HostInfo reads interfaces and routes. Paths are overridable for tests.
type HostInfo struct {
	SysClassNet string // /sys/class/net
	ProcNet     string // /proc/net
	// Addrs returns the CIDRs configured on an interface (default: net package).
	Addrs func(name string) []string
}

func DefaultHostInfo() *HostInfo {
	return &HostInfo{SysClassNet: "/sys/class/net", ProcNet: "/proc/net", Addrs: netAddrs}
}

func netAddrs(name string) []string {
	ifc, err := net.InterfaceByName(name)
	if err != nil {
		return nil
	}
	as, err := ifc.Addrs()
	if err != nil {
		return nil
	}
	var out []string
	for _, a := range as {
		out = append(out, a.String())
	}
	return out
}

func (h *HostInfo) read(name, file string) string {
	b, err := os.ReadFile(filepath.Join(h.SysClassNet, name, file))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func (h *HostInfo) exists(name, file string) bool {
	_, err := os.Lstat(filepath.Join(h.SysClassNet, name, file))
	return err == nil
}

// Links lists all interfaces sorted by name.
func (h *HostInfo) Links() ([]Link, error) {
	ents, err := os.ReadDir(h.SysClassNet)
	if err != nil {
		return nil, err
	}
	var out []Link
	for _, e := range ents {
		out = append(out, h.link(e.Name()))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// Link returns one interface; ok is false if it does not exist.
func (h *HostInfo) Link(name string) (Link, bool) {
	if !validIfName(name) {
		return Link{}, false
	}
	if _, err := os.Stat(filepath.Join(h.SysClassNet, name)); err != nil {
		return Link{}, false
	}
	return h.link(name), true
}

func (h *HostInfo) link(name string) Link {
	l := Link{Name: name, MAC: h.read(name, "address")}
	l.MTU, _ = strconv.Atoi(h.read(name, "mtu"))
	st := h.read(name, "operstate")
	flags, _ := strconv.ParseInt(strings.TrimPrefix(h.read(name, "flags"), "0x"), 16, 64)
	l.Up = st == "up" || (st == "unknown" && flags&1 == 1)
	if t, err := os.Readlink(filepath.Join(h.SysClassNet, name, "master")); err == nil {
		l.Master = filepath.Base(t)
	}
	uevent := h.read(name, "uevent")
	devtype := ""
	for _, line := range strings.Split(uevent, "\n") {
		if v, ok := strings.CutPrefix(line, "DEVTYPE="); ok {
			devtype = v
		}
	}
	switch {
	case name == "lo":
		l.Kind = "loopback"
	case h.exists(name, "wireless") || h.exists(name, "phy80211") || devtype == "wlan":
		l.Kind, l.Physical = "wireless", true
	case h.exists(name, "bridge"):
		l.Kind = "bridge"
	case h.exists(name, "bonding"):
		l.Kind = "bond"
	case devtype == "vlan":
		l.Kind = "vlan"
	case h.exists(name, "device") && !strings.Contains(h.realpath(name), "/virtual/"):
		l.Kind, l.Physical = "physical", true
	case h.exists(name, "tun_flags"):
		l.Kind = "tun"
	default:
		l.Kind = h.virtualKind(name)
	}
	if h.Addrs != nil {
		l.Addrs = h.Addrs(name)
	}
	return l
}

func (h *HostInfo) realpath(name string) string {
	p, err := filepath.EvalSymlinks(filepath.Join(h.SysClassNet, name))
	if err != nil {
		return ""
	}
	return p
}

// virtualKind recognises veth (peer ifindex in iflink differs); other
// virtual devices (dummy, ...) are "virtual". The exact netlink kind is not
// in sysfs; backends ask their own source (NM device type) when it matters.
func (h *HostInfo) virtualKind(name string) string {
	idx, link := h.read(name, "ifindex"), h.read(name, "iflink")
	if idx != "" && link != "" && idx != link {
		return "veth"
	}
	return "virtual"
}

// DefaultRouteIfaces returns interfaces that carry a default route (IPv4 or IPv6).
func (h *HostInfo) DefaultRouteIfaces() map[string]bool {
	out := map[string]bool{}
	if f, err := os.Open(filepath.Join(h.ProcNet, "route")); err == nil {
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			fs := strings.Fields(sc.Text())
			if len(fs) >= 8 && fs[1] == "00000000" && fs[7] == "00000000" {
				out[fs[0]] = true
			}
		}
		f.Close()
	}
	if f, err := os.Open(filepath.Join(h.ProcNet, "ipv6_route")); err == nil {
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			fs := strings.Fields(sc.Text())
			if len(fs) >= 10 && fs[0] == strings.Repeat("0", 32) && fs[1] == "00" && fs[9] != "lo" {
				out[fs[9]] = true
			}
		}
		f.Close()
	}
	return out
}

var ifNameRe = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_.-]{0,14}$`)

func validIfName(s string) bool { return ifNameRe.MatchString(s) }

// foreignPrefixes are interface names owned by other software on the host.
// archmox never uses them as IDs or ports.
var foreignPrefixes = []string{"lo", "tailscale", "docker", "br-", "veth", "virbr", "vnet", "tap", "wl", "ww"}

// PhysicalConfigs reports physical NICs as read-only NetworkConfigs.
func (h *HostInfo) PhysicalConfigs(node string) []api.NetworkConfig {
	links, err := h.Links()
	if err != nil {
		return nil
	}
	var out []api.NetworkConfig
	for _, l := range links {
		if !l.Physical {
			continue
		}
		c := api.NetworkConfig{ID: l.Name, Node: node, Type: api.NetPhysical, Active: l.Up, MTU: l.MTU, Autostart: true}
		if l.Kind == "wireless" {
			c.Comments = "wireless (cannot be bridged)"
		}
		for _, a := range l.Addrs {
			ip, _, err := net.ParseCIDR(a)
			if err != nil {
				continue
			}
			if ip.To4() != nil && c.CIDR == "" {
				c.CIDR = a
			} else if ip.To4() == nil && !ip.IsLinkLocalUnicast() && c.CIDR6 == "" {
				c.CIDR6 = a
			}
		}
		out = append(out, c)
	}
	return out
}
