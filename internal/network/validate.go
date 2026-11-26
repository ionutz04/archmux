// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package network

import (
	"context"
	"fmt"
	"net"
	"regexp"
	"strings"

	"archmox.dev/archmox/internal/api"
)

var bondModes = map[string]bool{
	"active-backup": true, "802.3ad": true, "balance-rr": true, "balance-xor": true,
	"broadcast": true, "balance-tlb": true, "balance-alb": true,
}

var libvirtNameRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,63}$`)

func isForeignName(name string) (bool, string) {
	for _, p := range foreignPrefixes {
		if strings.HasPrefix(name, p) {
			if p == "wl" || p == "ww" {
				return true, "wireless interfaces cannot be bridged or bonded"
			}
			return true, fmt.Sprintf("interface names starting with %q belong to other software", p)
		}
	}
	return false, ""
}

// hostValidator checks host interface configs (bridge, bond, vlan) against
// the live host before they are stored or applied.
type hostValidator struct {
	host *HostInfo
	// owned is the set of archmox-owned interface IDs already on the host
	// (applied configs); they may exist live.
	owned map[string]bool
	// all is the desired set after the change (id -> config).
	all map[string]api.NetworkConfig
	// defaultRoute marks interfaces carrying a default route (the uplink).
	defaultRoute map[string]bool
	// foreignVLANParentNeedsTakeover is set for networkd: a VLAN on a NIC
	// archmox does not own needs a .network file matching that NIC.
	foreignVLANParentNeedsTakeover bool
	// foreignConn returns the name of a user connection (not archmox, not
	// NM-generated) active on an interface; enslaving it needs takeover.
	foreignConn func(iface string) string
}

// foreignConnChecker is implemented by backends that know about
// connections owned by others (NetworkManager).
type foreignConnChecker interface {
	ForeignConnection(ctx context.Context, iface string) string
}

func newHostValidator(h *HostInfo, owned map[string]bool, all map[string]api.NetworkConfig) *hostValidator {
	return &hostValidator{host: h, owned: owned, all: all, defaultRoute: h.DefaultRouteIfaces()}
}

// validate returns per-field errors (nil when valid). takeover allows
// enslaving the uplink and setting gateways.
func (v *hostValidator) validate(c api.NetworkConfig, takeover bool) map[string]string {
	f := map[string]string{}
	if !validIfName(c.ID) {
		f["id"] = "must be a valid interface name (1-15 chars, letter first)"
	} else if bad, why := isForeignName(c.ID); bad {
		f["id"] = why
	} else if l, ok := v.host.Link(c.ID); ok && !v.owned[c.ID] {
		f["id"] = fmt.Sprintf("interface %s already exists (%s) and is not managed by archmox", c.ID, l.Kind)
	}
	switch c.Type {
	case api.NetBridge:
		for _, p := range c.BridgePorts {
			if msg := v.checkPort(c.ID, p, takeover); msg != "" {
				f["bridge_ports"] = msg
				break
			}
		}
		if len(c.Slaves) > 0 || c.VLANRawDevice != "" || c.BondMode != "" {
			f["type"] = "bond/vlan fields set on a bridge"
		}
	case api.NetBond:
		if len(c.Slaves) == 0 {
			f["slaves"] = "a bond needs at least one slave"
		}
		for _, p := range c.Slaves {
			if msg := v.checkPort(c.ID, p, takeover); msg != "" {
				f["slaves"] = msg
				break
			}
		}
		if c.BondMode == "" {
			f["bond_mode"] = "required"
		} else if !bondModes[c.BondMode] {
			f["bond_mode"] = "unknown bond mode"
		}
		switch c.BondHashPolicy {
		case "", "layer2", "layer2+3", "layer3+4", "encap2+3", "encap3+4", "vlan+srcmac":
		default:
			f["bond_xmit_hash_policy"] = "unknown hash policy"
		}
	case api.NetVLAN:
		if c.VLANID < 1 || c.VLANID > 4094 {
			f["vlan_id"] = "must be 1..4094"
		}
		if c.VLANRawDevice == "" || !validIfName(c.VLANRawDevice) {
			f["vlan_raw_device"] = "required (an interface name)"
		} else if _, inSet := v.all[c.VLANRawDevice]; !inSet {
			if _, live := v.host.Link(c.VLANRawDevice); !live {
				f["vlan_raw_device"] = fmt.Sprintf("interface %s does not exist", c.VLANRawDevice)
			} else if v.foreignVLANParentNeedsTakeover && !takeover {
				f["vlan_raw_device"] = fmt.Sprintf("with systemd-networkd a VLAN on %s rewrites its .network file; set takeover: true", c.VLANRawDevice)
			}
		}
	case api.NetLibvirt, api.NetPhysical:
		f["type"] = "not a host interface type"
	default:
		f["type"] = "must be bridge, bond or vlan"
	}
	switch c.Method {
	case "", "manual", "dhcp":
	case "static":
		if c.CIDR == "" && c.CIDR6 == "" {
			f["cidr"] = "static method needs cidr or cidr6"
		}
	default:
		f["method"] = "must be static, dhcp or manual"
	}
	if c.CIDR != "" {
		if ip, _, err := net.ParseCIDR(c.CIDR); err != nil || ip.To4() == nil {
			f["cidr"] = "must be an IPv4 CIDR like 10.0.0.1/24"
		}
	}
	if c.CIDR6 != "" {
		if ip, _, err := net.ParseCIDR(c.CIDR6); err != nil || ip.To4() != nil {
			f["cidr6"] = "must be an IPv6 CIDR"
		}
	}
	if c.Gateway != "" {
		if ip := net.ParseIP(c.Gateway); ip == nil || ip.To4() == nil {
			f["gateway"] = "must be an IPv4 address"
		} else if !takeover {
			f["gateway"] = "a gateway adds a default route; set takeover: true to allow it"
		}
	}
	if c.Gateway6 != "" {
		if ip := net.ParseIP(c.Gateway6); ip == nil || ip.To4() != nil {
			f["gateway6"] = "must be an IPv6 address"
		} else if !takeover {
			f["gateway6"] = "a gateway adds a default route; set takeover: true to allow it"
		}
	}
	if c.MTU != 0 && (c.MTU < 576 || c.MTU > 65535) {
		f["mtu"] = "must be 576..65535"
	}
	if c.Libvirt != nil {
		f["libvirt"] = "only for type libvirt"
	}
	if len(f) == 0 {
		return nil
	}
	return f
}

// checkPort validates one bridge port / bond slave of owner.
func (v *hostValidator) checkPort(owner, p string, takeover bool) string {
	if !validIfName(p) {
		return fmt.Sprintf("%q is not a valid interface name", p)
	}
	if p == owner {
		return "an interface cannot be its own port"
	}
	if bad, why := isForeignName(p); bad {
		return fmt.Sprintf("%s: %s", p, why)
	}
	for id, o := range v.all {
		if id == owner {
			continue
		}
		for _, q := range append(append([]string{}, o.BridgePorts...), o.Slaves...) {
			if q == p {
				return fmt.Sprintf("%s is already a port of %s", p, id)
			}
		}
	}
	if o, inSet := v.all[p]; inSet {
		if o.Type == api.NetBridge {
			return fmt.Sprintf("%s is a bridge and cannot be a port", p)
		}
		return ""
	}
	l, ok := v.host.Link(p)
	if !ok {
		return fmt.Sprintf("interface %s does not exist", p)
	}
	if l.Kind == "wireless" {
		return fmt.Sprintf("%s is wireless and cannot be bridged", p)
	}
	if l.Kind == "bridge" || l.Kind == "loopback" || l.Kind == "tun" {
		return fmt.Sprintf("%s (%s) cannot be a port", p, l.Kind)
	}
	if l.Master != "" && l.Master != owner {
		return fmt.Sprintf("%s is already enslaved to %s", p, l.Master)
	}
	if v.foreignConn != nil && !takeover {
		if id := v.foreignConn(p); id != "" {
			return fmt.Sprintf("%s is configured by connection %q; enslaving it needs takeover: true", p, id)
		}
	}
	if v.defaultRoute[p] && !takeover {
		return fmt.Sprintf("%s carries the default route (host uplink); enslaving it needs takeover: true", p)
	}
	return ""
}

// validateLibvirt checks a libvirt network config for create/update.
func validateLibvirt(c api.NetworkConfig) map[string]string {
	f := map[string]string{}
	if !libvirtNameRe.MatchString(c.ID) {
		f["id"] = "invalid libvirt network name"
	}
	lv := c.Libvirt
	if lv == nil {
		f["libvirt"] = "required for type libvirt"
		return f
	}
	if lv.Name != "" && lv.Name != c.ID {
		f["libvirt.name"] = "must equal id"
	}
	if lv.Bridge != "" {
		if !validIfName(lv.Bridge) {
			f["libvirt.bridge"] = "must be a valid interface name"
		} else if bad, why := isForeignName(lv.Bridge); bad && !strings.HasPrefix(lv.Bridge, "virbr") {
			f["libvirt.bridge"] = why
		}
	}
	switch lv.Forward {
	case "nat", "route", "isolated", "open":
	default:
		f["libvirt.forward"] = "must be nat, route, isolated or open"
	}
	var ipnet *net.IPNet
	if lv.CIDR != "" {
		ip, n, err := net.ParseCIDR(lv.CIDR)
		if err != nil || ip.To4() == nil {
			f["libvirt.cidr"] = "must be an IPv4 CIDR (host address/prefix), e.g. 10.250.1.1/24"
		} else if ip.Equal(n.IP) {
			f["libvirt.cidr"] = "use the host address inside the subnet, not the network address"
		} else {
			ipnet = n
		}
	} else if lv.Forward == "nat" || lv.Forward == "route" {
		f["libvirt.cidr"] = "required for nat/route networks"
	}
	if len(lv.DHCPRange) != 0 {
		if len(lv.DHCPRange) != 2 {
			f["libvirt.dhcp_range"] = "must be [start, end]"
		} else if ipnet == nil {
			f["libvirt.dhcp_range"] = "needs cidr"
		} else {
			for _, s := range lv.DHCPRange {
				ip := net.ParseIP(s)
				if ip == nil || !ipnet.Contains(ip) {
					f["libvirt.dhcp_range"] = "addresses must be inside cidr"
				}
			}
		}
	}
	if len(c.BridgePorts)+len(c.Slaves) > 0 || c.VLANRawDevice != "" {
		f["type"] = "bridge/bond/vlan fields set on a libvirt network"
	}
	if len(f) == 0 {
		return nil
	}
	return f
}
