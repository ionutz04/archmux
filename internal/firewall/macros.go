// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package firewall

import "sort"

// macroEntry is one protocol/port pair of a macro.
type macroEntry struct {
	Proto string
	DPort string
}

type macro struct {
	Descr   string
	Entries []macroEntry
}

// macros is the built-in macro table (a Proxmox-like subset).
var macros = map[string]macro{
	"SSH":        {"Secure shell traffic", []macroEntry{{"tcp", "22"}}},
	"HTTP":       {"Hypertext Transfer Protocol (WWW)", []macroEntry{{"tcp", "80"}}},
	"HTTPS":      {"Hypertext Transfer Protocol (WWW) over SSL", []macroEntry{{"tcp", "443"}}},
	"Web":        {"WWW traffic (HTTP and HTTPS)", []macroEntry{{"tcp", "80"}, {"tcp", "443"}}},
	"DNS":        {"Domain Name System traffic (udp and tcp)", []macroEntry{{"udp", "53"}, {"tcp", "53"}}},
	"DHCPfwd":    {"Forwarded DHCP traffic", []macroEntry{{"udp", "67:68"}}},
	"NTP":        {"Network Time Protocol (ntpd)", []macroEntry{{"udp", "123"}}},
	"Ping":       {"ICMP and ICMPv6", []macroEntry{{"icmp", ""}, {"icmpv6", ""}}},
	"SMTP":       {"Simple Mail Transfer Protocol", []macroEntry{{"tcp", "25"}}},
	"SMTPS":      {"Encrypted Simple Mail Transfer Protocol", []macroEntry{{"tcp", "465"}}},
	"Submission": {"Mail message submission traffic", []macroEntry{{"tcp", "587"}}},
	"IMAP":       {"Internet Message Access Protocol", []macroEntry{{"tcp", "143"}}},
	"IMAPS":      {"Internet Message Access Protocol over SSL", []macroEntry{{"tcp", "993"}}},
	"MySQL":      {"MySQL server", []macroEntry{{"tcp", "3306"}}},
	"PostgreSQL": {"PostgreSQL server", []macroEntry{{"tcp", "5432"}}},
	"RDP":        {"Microsoft Remote Desktop Protocol traffic", []macroEntry{{"tcp", "3389"}}},
	"VNC":        {"VNC traffic for VNC display's 0 - 99", []macroEntry{{"tcp", "5900:5999"}}},
	"Samba":      {"Microsoft SMB traffic", []macroEntry{{"udp", "137:138"}, {"tcp", "139"}, {"tcp", "445"}}},
	"NFS":        {"NFS server", []macroEntry{{"tcp", "2049"}, {"udp", "2049"}, {"tcp", "111"}, {"udp", "111"}}},
	"Tailscale":  {"Tailscale WireGuard", []macroEntry{{"udp", "41641"}}},
	"archmox":    {"archmox UI (tailscale serve) and cluster port", []macroEntry{{"tcp", "8006"}, {"tcp", "8007"}}},
}

// MacroList returns the macros sorted by name (GET /cluster/firewall/macros).
func MacroList() []map[string]string {
	names := make([]string, 0, len(macros))
	for n := range macros {
		names = append(names, n)
	}
	sort.Strings(names)
	out := make([]map[string]string, 0, len(names))
	for _, n := range names {
		out = append(out, map[string]string{"macro": n, "descr": macros[n].Descr})
	}
	return out
}
