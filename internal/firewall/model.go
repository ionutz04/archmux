// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package firewall

import (
	"fmt"
	"net"
	"regexp"
	"strconv"
	"strings"

	"archmox.dev/archmox/internal/api"
)

// ClusterDoc is the store document /firewall/cluster.
type ClusterDoc struct {
	Options api.FirewallOptions `json:"options"`
	Rules   []api.FirewallRule  `json:"rules,omitempty"`
	Groups  map[string]GroupDoc `json:"groups,omitempty"`
	IPSets  map[string]IPSetDoc `json:"ipsets,omitempty"`
}

type GroupDoc struct {
	Comment string             `json:"comment,omitempty"`
	Rules   []api.FirewallRule `json:"rules,omitempty"`
}

type IPSetDoc struct {
	Comment string           `json:"comment,omitempty"`
	Entries []api.IPSetEntry `json:"entries,omitempty"`
}

// LevelDoc is the store document of a node (/firewall/nodes/<node>) or a
// guest (/firewall/guests/<vmid>).
type LevelDoc struct {
	Options api.FirewallOptions `json:"options"`
	Rules   []api.FirewallRule  `json:"rules,omitempty"`
	// Set records whether options were ever written (node default: enabled).
	Set bool `json:"set,omitempty"`
}

var (
	nameRe  = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_-]{0,31}$`)
	ifaceRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.*-]{0,14}$`)
	portRe  = regexp.MustCompile(`^[0-9]{1,5}([:-][0-9]{1,5})?$`)
)

var logLevels = map[string]bool{"": true, "nolog": true, "emerg": true, "alert": true, "crit": true, "err": true, "warning": true, "notice": true, "info": true, "debug": true}

var protoNames = map[string]bool{"tcp": true, "udp": true, "icmp": true, "icmpv6": true, "ipv6-icmp": true, "sctp": true, "udplite": true, "dccp": true, "esp": true, "ah": true, "gre": true}

// validateRule checks one rule. groups/ipsets are the defined names.
func validateRule(r api.FirewallRule, groups, ipsets map[string]bool, guest bool) map[string]string {
	f := map[string]string{}
	switch r.Type {
	case "in", "out":
		switch r.Action {
		case "ACCEPT", "DROP", "REJECT":
		default:
			f["action"] = "must be ACCEPT, DROP or REJECT"
		}
	case "group":
		if !groups[r.Action] {
			f["action"] = fmt.Sprintf("security group %q does not exist", r.Action)
		}
	default:
		f["type"] = "must be in, out or group"
	}
	if r.Macro != "" {
		if _, ok := macros[r.Macro]; !ok {
			f["macro"] = "unknown macro"
		}
		if r.Proto != "" || r.DPort != "" || r.SPort != "" {
			f["macro"] = "macro cannot be combined with proto/dport/sport"
		}
	}
	if r.Proto != "" {
		if _, err := strconv.Atoi(r.Proto); err != nil && !protoNames[r.Proto] {
			f["proto"] = "unknown protocol"
		}
	}
	for k, v := range map[string]string{"dport": r.DPort, "sport": r.SPort} {
		if v == "" {
			continue
		}
		if r.Proto != "tcp" && r.Proto != "udp" && r.Proto != "sctp" && r.Proto != "udplite" && r.Proto != "dccp" {
			f[k] = "ports need proto tcp, udp, sctp, udplite or dccp"
			continue
		}
		if _, err := portSet(v); err != nil {
			f[k] = err.Error()
		}
	}
	for k, v := range map[string]string{"source": r.Source, "dest": r.Dest} {
		if v == "" {
			continue
		}
		if _, err := parseAddrs(v, ipsets); err != nil {
			f[k] = err.Error()
		}
	}
	if r.Iface != "" {
		if guest {
			if !strings.HasPrefix(r.Iface, "net") {
				f["iface"] = "guest rules name the NIC slot (net0, net1, ...)"
			} else if _, err := strconv.Atoi(r.Iface[3:]); err != nil {
				f["iface"] = "guest rules name the NIC slot (net0, net1, ...)"
			}
		} else if !ifaceRe.MatchString(r.Iface) {
			f["iface"] = "invalid interface name"
		}
	}
	if !logLevels[r.Log] {
		f["log"] = "unknown log level"
	}
	if len(r.Comment) > 200 {
		f["comment"] = "too long"
	}
	if len(f) == 0 {
		return nil
	}
	return f
}

// portSet converts "22", "80,443" or "1000:2000" to nft syntax.
func portSet(s string) (string, error) {
	var out []string
	for _, p := range strings.Split(s, ",") {
		p = strings.TrimSpace(p)
		if !portRe.MatchString(p) {
			return "", fmt.Errorf("invalid port %q (use 22, 80,443 or 1000:2000)", p)
		}
		p = strings.Replace(p, ":", "-", 1)
		for _, n := range strings.Split(p, "-") {
			if v, _ := strconv.Atoi(n); v < 1 || v > 65535 {
				return "", fmt.Errorf("port %s out of range", n)
			}
		}
		out = append(out, p)
	}
	if len(out) == 1 {
		return out[0], nil
	}
	return "{ " + strings.Join(out, ", ") + " }", nil
}

// addrSpec is a parsed source/dest.
type addrSpec struct {
	v4, v6 []string // literal addresses/CIDRs
	ipset  string   // "+name" reference
}

func parseAddrs(s string, ipsets map[string]bool) (addrSpec, error) {
	var a addrSpec
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, "+") {
		name := s[1:]
		if !ipsets[name] {
			return a, fmt.Errorf("IP set %q does not exist", name)
		}
		a.ipset = name
		return a, nil
	}
	for _, p := range strings.Split(s, ",") {
		p = strings.TrimSpace(p)
		ip := net.ParseIP(p)
		var isV4 bool
		if ip != nil {
			isV4 = ip.To4() != nil
		} else if cip, n, err := net.ParseCIDR(p); err == nil {
			isV4 = cip.To4() != nil
			p = n.String()
		} else {
			return a, fmt.Errorf("invalid address %q (IP, CIDR, list, or +ipset)", p)
		}
		if isV4 {
			a.v4 = append(a.v4, p)
		} else {
			a.v6 = append(a.v6, p)
		}
	}
	return a, nil
}

func validateIPSetEntry(e api.IPSetEntry) error {
	if ip := net.ParseIP(e.CIDR); ip != nil {
		return nil
	}
	if _, _, err := net.ParseCIDR(e.CIDR); err != nil {
		return fmt.Errorf("invalid address or CIDR %q", e.CIDR)
	}
	return nil
}

func validPolicy(p string) bool { return p == "" || p == "ACCEPT" || p == "DROP" || p == "REJECT" }
