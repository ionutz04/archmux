// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package network

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net"
	"sort"

	"archmox.dev/archmox/internal/api"
)

// ConnPrefix names every NetworkManager connection archmox creates.
const ConnPrefix = "archmox-"

// NM user-data keys stored on archmox connections.
const (
	nmUserConfig = "dev.archmox.config" // JSON of the api.NetworkConfig (main connections)
	nmUserHash   = "dev.archmox.hash"   // hash of the rendered settings (change detection)
	nmUserOwner  = "dev.archmox.owner"  // interface ID owning a port connection
)

// nmConn is a rendered NM connection: plain Go values, converted to D-Bus
// variants by the client (address-data entries are map[string]any).
type nmConn struct {
	ID       string                    `json:"id"`
	Iface    string                    `json:"iface"`
	Port     bool                      `json:"port,omitempty"`
	Settings map[string]map[string]any `json:"settings"`
}

func (c *nmConn) hash() string { return c.Settings["user"]["data"].(map[string]string)[nmUserHash] }

// nmPortType maps a port interface to its NM connection type.
type nmPortType func(iface string) string

// renderNM renders the connections for one archmox interface: its main
// connection plus one port connection per bridge port / bond slave that is
// not itself an archmox interface. all is the complete desired set.
// UUIDs are left empty (the client keeps existing ones / NM assigns new).
func renderNM(c api.NetworkConfig, all map[string]api.NetworkConfig, portType nmPortType) []nmConn {
	cfgJSON, _ := json.Marshal(stripStatus(c))
	conn := map[string]any{
		"id":             ConnPrefix + c.ID,
		"type":           string(c.Type),
		"interface-name": c.ID,
		"autoconnect":    c.Autostart,
	}
	s := map[string]map[string]any{"connection": conn}
	switch c.Type {
	case api.NetBridge:
		s["bridge"] = map[string]any{"stp": c.STP, "vlan-filtering": c.VLANAware}
		conn["autoconnect-slaves"] = int32(1)
	case api.NetBond:
		opts := map[string]string{"mode": c.BondMode, "miimon": "100"}
		if c.BondHashPolicy != "" {
			opts["xmit_hash_policy"] = c.BondHashPolicy
		}
		s["bond"] = map[string]any{"options": opts}
		conn["autoconnect-slaves"] = int32(1)
	case api.NetVLAN:
		s["vlan"] = map[string]any{"parent": c.VLANRawDevice, "id": uint32(c.VLANID)}
	}
	if c.MTU > 0 {
		s["802-3-ethernet"] = map[string]any{"mtu": uint32(c.MTU)}
	}
	if master, kind := controllerOf(c.ID, all); master != "" {
		// A bond or VLAN that is itself a bridge port: no IP config.
		conn["master"] = master
		conn["slave-type"] = kind
	} else {
		s["ipv4"] = nmIP(c.Method, c.CIDR, c.Gateway)
		s["ipv6"] = nmIP(c.Method, c.CIDR6, c.Gateway6)
	}
	main := nmConn{ID: ConnPrefix + c.ID, Iface: c.ID, Settings: s}
	setUser(&main, map[string]string{nmUserConfig: string(cfgJSON)})
	out := []nmConn{main}

	ports, kind := c.BridgePorts, "bridge"
	if c.Type == api.NetBond {
		ports, kind = c.Slaves, "bond"
	}
	for _, p := range ports {
		if _, own := all[p]; own {
			continue // archmox interface: its main connection carries master/slave-type
		}
		pc := nmConn{ID: ConnPrefix + c.ID + "-port-" + p, Iface: p, Port: true, Settings: map[string]map[string]any{
			"connection": {
				"id":             ConnPrefix + c.ID + "-port-" + p,
				"type":           portType(p),
				"interface-name": p,
				"master":         c.ID,
				"slave-type":     kind,
				"autoconnect":    true,
			},
		}}
		if c.MTU > 0 && portType(p) == "802-3-ethernet" {
			pc.Settings["802-3-ethernet"] = map[string]any{"mtu": uint32(c.MTU)}
		}
		setUser(&pc, map[string]string{nmUserOwner: c.ID})
		out = append(out, pc)
	}
	return out
}

// controllerOf returns the archmox bridge/bond that has id as a port.
func controllerOf(id string, all map[string]api.NetworkConfig) (string, string) {
	ids := make([]string, 0, len(all))
	for k := range all {
		ids = append(ids, k)
	}
	sort.Strings(ids)
	for _, k := range ids {
		o := all[k]
		for _, p := range o.BridgePorts {
			if p == id && o.Type == api.NetBridge {
				return k, "bridge"
			}
		}
		for _, p := range o.Slaves {
			if p == id && o.Type == api.NetBond {
				return k, "bond"
			}
		}
	}
	return "", ""
}

// nmIP renders an ipv4/ipv6 setting. A gateway is only present when the
// config was validated with takeover; without one the interface never gets
// the default route (DHCP included), so archmox cannot steal the uplink.
func nmIP(method, cidr, gw string) map[string]any {
	m := map[string]any{}
	switch {
	case cidr != "" && (method == "static" || method == ""):
		ip, n, err := net.ParseCIDR(cidr)
		if err != nil {
			m["method"] = "disabled"
			break
		}
		ones, _ := n.Mask.Size()
		m["method"] = "manual"
		m["address-data"] = []map[string]any{{"address": ip.String(), "prefix": uint32(ones)}}
		if gw != "" {
			m["gateway"] = gw
		} else {
			m["never-default"] = true
		}
	case method == "dhcp":
		m["method"] = "auto"
		m["never-default"] = true
	default:
		m["method"] = "disabled"
	}
	return m
}

// setUser stores user data plus the settings hash (computed without the hash).
func setUser(c *nmConn, data map[string]string) {
	c.Settings["user"] = map[string]any{"data": data}
	b, _ := json.Marshal(c.Settings)
	sum := sha256.Sum256(b)
	data[nmUserHash] = hex.EncodeToString(sum[:12])
}

// stripStatus drops read-only status fields before persisting a config.
func stripStatus(c api.NetworkConfig) api.NetworkConfig {
	c.Active, c.Pending, c.Digest = false, false, ""
	return c
}
