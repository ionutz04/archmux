// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package host

// Node DNS (GET/PUT /nodes/{node}/dns) through the resolver backend that
// is in charge on the host:
//
//	networkmanager  NetworkManager is active: a global-dns drop-in
//	                /etc/NetworkManager/conf.d/90-archmox-dns.conf, applied
//	                with `nmcli general reload conf dns-full`. No connection
//	                profile is modified (host safety: never touch NM
//	                connections not named archmox-*).
//	resolved        systemd-resolved owns /etc/resolv.conf (no NM):
//	                /etc/systemd/resolved.conf.d/90-archmox-dns.conf, then
//	                `systemctl try-reload-or-restart systemd-resolved`.
//	file            a static /etc/resolv.conf, rewritten in place (other
//	                lines such as options are kept).
//
// A PUT with no servers and no search domain removes the drop-in, which
// returns DNS to the automatic (DHCP/per-connection) configuration. If the
// reload fails the previous file is put back. GET shows the archmox
// drop-in when one exists, else the effective configuration.

import (
	"bufio"
	"context"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/server"
)

const (
	nmDropIn       = "etc/NetworkManager/conf.d/90-archmox-dns.conf"
	resolvedDropIn = "etc/systemd/resolved.conf.d/90-archmox-dns.conf"
	dropInHeader   = "# Written by archmox (PUT /nodes/{node}/dns). Delete this file and reload\n# the resolver to return to the automatic DNS configuration.\n"
)

var domainRe = regexp.MustCompile(`^(?i)[a-z0-9]([a-z0-9-]{0,62}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,62}[a-z0-9])?)*\.?$`)

func (m *Module) path(rel string) string { return filepath.Join(m.FS.Root, rel) }

// dnsBackend picks the backend in charge of the resolver configuration.
func (m *Module) dnsBackend(ctx context.Context) string {
	if out, err := m.Run(ctx, "systemctl", "is-active", "NetworkManager.service"); err == nil && strings.TrimSpace(string(out)) == "active" {
		return "networkmanager"
	}
	if target, err := os.Readlink(m.path("etc/resolv.conf")); err == nil && strings.Contains(target, "systemd/resolve") {
		return "resolved"
	}
	return "file"
}

func (m *Module) dns(req *server.Request) (any, error) {
	ctx := req.Context()
	backend := m.dnsBackend(ctx)
	var c DNSConfig
	switch backend {
	case "networkmanager":
		if b, err := os.ReadFile(m.path(nmDropIn)); err == nil {
			c = parseNMDropIn(b)
		} else {
			c = m.effectiveNM(ctx)
		}
	case "resolved":
		if b, err := os.ReadFile(m.path(resolvedDropIn)); err == nil {
			c = parseResolvedDropIn(b)
		} else {
			c = m.effectiveResolved(ctx)
		}
	}
	if c.DNS1 == "" && c.Search == "" {
		b, err := os.ReadFile(m.path("etc/resolv.conf"))
		if err != nil {
			return nil, err
		}
		c = ParseResolvConf(b)
	}
	c.Backend = backend
	return c, nil
}

func setServers(c *DNSConfig, ns []string) {
	seen := map[string]bool{}
	var u []string
	for _, s := range ns {
		if s != "" && !seen[s] {
			seen[s] = true
			u = append(u, s)
		}
	}
	for i, p := range []*string{&c.DNS1, &c.DNS2, &c.DNS3} {
		if i < len(u) {
			*p = u[i]
		}
	}
}

// effectiveNM reads the DNS servers NetworkManager configured on devices.
func (m *Module) effectiveNM(ctx context.Context) DNSConfig {
	var c DNSConfig
	out, err := m.Run(ctx, "nmcli", "-t", "-f", "IP4.DNS,IP6.DNS,IP4.DOMAIN", "device", "show")
	if err != nil {
		return c
	}
	var ns, dom []string
	for _, l := range strings.Split(string(out), "\n") {
		k, v, ok := strings.Cut(l, ":")
		if !ok || v == "" {
			continue
		}
		switch {
		case strings.HasPrefix(k, "IP4.DNS"), strings.HasPrefix(k, "IP6.DNS"):
			ns = append(ns, v)
		case strings.HasPrefix(k, "IP4.DOMAIN"):
			if !contains(dom, v) {
				dom = append(dom, v)
			}
		}
	}
	setServers(&c, ns)
	c.Search = strings.Join(dom, " ")
	return c
}

// effectiveResolved reads systemd-resolved's current servers and domains.
func (m *Module) effectiveResolved(ctx context.Context) DNSConfig {
	var c DNSConfig
	var ns, dom []string
	if out, err := m.Run(ctx, "resolvectl", "dns"); err == nil {
		for _, l := range strings.Split(string(out), "\n") {
			if _, v, ok := strings.Cut(l, ":"); ok {
				for _, s := range strings.Fields(v) {
					s, _, _ = strings.Cut(s, "#")
					ns = append(ns, s)
				}
			}
		}
	}
	if out, err := m.Run(ctx, "resolvectl", "domain"); err == nil {
		for _, l := range strings.Split(string(out), "\n") {
			if _, v, ok := strings.Cut(l, ":"); ok {
				for _, d := range strings.Fields(v) {
					if !strings.HasPrefix(d, "~") && !contains(dom, d) {
						dom = append(dom, d)
					}
				}
			}
		}
	}
	setServers(&c, ns)
	c.Search = strings.Join(dom, " ")
	return c
}

func contains(xs []string, x string) bool {
	for _, y := range xs {
		if y == x {
			return true
		}
	}
	return false
}

// parseNMDropIn reads servers= / searches= of an archmox NM drop-in.
func parseNMDropIn(b []byte) DNSConfig {
	var c DNSConfig
	sc := bufio.NewScanner(strings.NewReader(string(b)))
	for sc.Scan() {
		k, v, ok := strings.Cut(strings.TrimSpace(sc.Text()), "=")
		if !ok {
			continue
		}
		list := strings.FieldsFunc(v, func(r rune) bool { return r == ',' || r == ';' || r == ' ' })
		switch strings.TrimSpace(k) {
		case "servers":
			setServers(&c, list)
		case "searches":
			c.Search = strings.Join(list, " ")
		}
	}
	return c
}

func parseResolvedDropIn(b []byte) DNSConfig {
	var c DNSConfig
	sc := bufio.NewScanner(strings.NewReader(string(b)))
	for sc.Scan() {
		k, v, ok := strings.Cut(strings.TrimSpace(sc.Text()), "=")
		if !ok {
			continue
		}
		switch strings.TrimSpace(k) {
		case "DNS":
			setServers(&c, strings.Fields(v))
		case "Domains":
			c.Search = strings.Join(strings.Fields(v), " ")
		}
	}
	return c
}

// validateDNS checks and normalises a PUT body.
func validateDNS(in DNSConfig) (servers, search []string, err error) {
	f := map[string]string{}
	for i, s := range []string{in.DNS1, in.DNS2, in.DNS3} {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		a, perr := netip.ParseAddr(s)
		if perr != nil {
			f[fmt.Sprintf("dns%d", i+1)] = "must be an IP address"
			continue
		}
		if !contains(servers, a.String()) {
			servers = append(servers, a.String())
		}
	}
	for _, d := range strings.FieldsFunc(in.Search, func(r rune) bool { return r == ' ' || r == ',' || r == ';' }) {
		if !domainRe.MatchString(d) || len(d) > 253 {
			f["search"] = "invalid domain " + d
			continue
		}
		search = append(search, strings.TrimSuffix(d, "."))
	}
	if len(search) > 6 {
		f["search"] = "at most 6 search domains"
	}
	if len(f) > 0 {
		return nil, nil, api.Validation(f)
	}
	return servers, search, nil
}

// renderNMDropIn renders the NetworkManager global-dns configuration.
func renderNMDropIn(servers, search []string) string {
	var b strings.Builder
	b.WriteString(dropInHeader)
	b.WriteString("[global-dns]\n")
	if len(search) > 0 {
		b.WriteString("searches=" + strings.Join(search, ",") + "\n")
	}
	if len(servers) > 0 {
		b.WriteString("\n[global-dns-domain-*]\nservers=" + strings.Join(servers, ",") + "\n")
	}
	return b.String()
}

func renderResolvedDropIn(servers, search []string) string {
	var b strings.Builder
	b.WriteString(dropInHeader)
	b.WriteString("[Resolve]\n")
	if len(servers) > 0 {
		b.WriteString("DNS=" + strings.Join(servers, " ") + "\n")
	}
	if len(search) > 0 {
		b.WriteString("Domains=" + strings.Join(search, " ") + "\n")
	}
	return b.String()
}

// renderResolvConf rewrites nameserver/search lines and keeps the rest.
func renderResolvConf(old []byte, servers, search []string) string {
	var b strings.Builder
	sc := bufio.NewScanner(strings.NewReader(string(old)))
	for sc.Scan() {
		l := sc.Text()
		f := strings.Fields(l)
		if len(f) > 0 && (f[0] == "nameserver" || f[0] == "search" || f[0] == "domain") {
			continue
		}
		b.WriteString(l + "\n")
	}
	if len(search) > 0 {
		b.WriteString("search " + strings.Join(search, " ") + "\n")
	}
	for _, s := range servers {
		b.WriteString("nameserver " + s + "\n")
	}
	return b.String()
}

func (m *Module) setDNS(req *server.Request) (any, error) {
	var in DNSConfig
	if err := req.Decode(&in); err != nil {
		return nil, err
	}
	servers, search, err := validateDNS(in)
	if err != nil {
		return nil, err
	}
	ctx := req.Context()
	backend := m.dnsBackend(ctx)
	var file, content string
	var reload [][]string
	switch backend {
	case "networkmanager":
		file, content = m.path(nmDropIn), renderNMDropIn(servers, search)
		reload = [][]string{{"nmcli", "general", "reload", "conf", "dns-full"}}
	case "resolved":
		file, content = m.path(resolvedDropIn), renderResolvedDropIn(servers, search)
		reload = [][]string{{"systemctl", "try-reload-or-restart", "systemd-resolved.service"}}
	default:
		file = m.path("etc/resolv.conf")
		if fi, err := os.Lstat(file); err == nil && fi.Mode()&os.ModeSymlink != 0 {
			return nil, api.NotSupported("/etc/resolv.conf is a symlink managed by another program; configure that program")
		}
		if len(servers) == 0 {
			return nil, api.Validation(map[string]string{"dns1": "at least one server is required for a static resolv.conf"})
		}
		old, _ := os.ReadFile(file)
		content = renderResolvConf(old, servers, search)
	}
	old, readErr := os.ReadFile(file)
	remove := backend != "file" && len(servers) == 0 && len(search) == 0
	if remove && os.IsNotExist(readErr) || !remove && readErr == nil && string(old) == content {
		return api.Updated{Changed: false}, nil
	}
	restore := func() {
		if readErr == nil {
			_ = os.WriteFile(file, old, 0o644)
		} else {
			_ = os.Remove(file)
		}
	}
	if remove {
		if err := os.Remove(file); err != nil {
			return nil, err
		}
	} else {
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			return nil, err
		}
		tmp := file + ".archmox-tmp"
		if err := os.WriteFile(tmp, []byte(content), 0o644); err != nil {
			return nil, err
		}
		if err := os.Rename(tmp, file); err != nil {
			os.Remove(tmp)
			return nil, err
		}
	}
	for _, c := range reload {
		if out, err := m.Run(ctx, c[0], c[1:]...); err != nil {
			restore()
			for _, c := range reload {
				_, _ = m.Run(context.WithoutCancel(ctx), c[0], c[1:]...)
			}
			return nil, fmt.Errorf("%s: %v: %s (previous DNS configuration restored)", strings.Join(c, " "), err, strings.TrimSpace(string(out)))
		}
	}
	server.Logger(m.deps).Info("node DNS changed", "backend", backend, "servers", servers, "search", search, "removed", remove)
	return api.Updated{Changed: true}, nil
}
