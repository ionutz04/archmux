// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package adopt

import (
	"bufio"
	"bytes"
	"context"
	"os"
	"strings"
)

// Check is a host coexistence check (OpenAPI schema Check).
type Check struct {
	ID      string `json:"id"`
	Status  string `json:"status"` // ok | warning | missing | error
	Message string `json:"message"`
	Fix     string `json:"fix,omitempty"`
}

// unitState returns `systemctl is-active` of a unit ("" if systemctl failed
// to answer at all).
func (m *Module) unitState(ctx context.Context, unit string) string {
	out, _ := m.Run(ctx, "systemctl", "is-active", unit)
	s := strings.TrimSpace(string(out))
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	return s
}

// hostChecks runs the read-only coexistence checks of ARCHITECTURE §15.1.
// Nothing here changes the host.
func (m *Module) hostChecks(ctx context.Context) []Check {
	var out []Check
	add := func(id, status, msg, fix string) {
		out = append(out, Check{ID: id, Status: status, Message: msg, Fix: fix})
	}

	// Docker and its FORWARD policy.
	switch st := m.unitState(ctx, "docker.service"); st {
	case "active":
		msg := "Docker active; archmox never touches Docker's chains"
		if pol := m.forwardPolicy(ctx); pol != "" {
			msg = "Docker active, FORWARD policy " + pol + "; archmox never touches Docker's chains"
		}
		add("docker-forward", "ok", msg, "")
		switch fw := m.unitState(ctx, "libvirt-docker-forward.service"); fw {
		case "active":
			add("libvirt-docker-forward", "ok", "libvirt-docker-forward.service active (DOCKER-USER accepts for virbr0)", "")
		case "", "inactive", "unknown":
			add("libvirt-docker-forward", "warning", "libvirt-docker-forward.service is "+orUnknown(fw)+"; NAT guests may lose forwarding while Docker's FORWARD policy is DROP", "")
		default:
			add("libvirt-docker-forward", "warning", "libvirt-docker-forward.service is "+fw, "")
		}
	case "":
		add("docker-forward", "ok", "systemctl not available; Docker state unknown", "")
	default:
		add("docker-forward", "ok", "Docker is "+st, "")
	}

	// ufw
	switch st := m.unitState(ctx, "ufw.service"); st {
	case "active":
		add("ufw", "ok", "ufw active; adoption adds no rule (adopted networks get none)", "")
	default:
		add("ufw", "ok", "ufw is "+orUnknown(st), "")
	}

	// Network backend
	nm, nd := m.unitState(ctx, "NetworkManager.service"), m.unitState(ctx, "systemd-networkd.service")
	switch {
	case nm == "active" && nd == "active":
		add("network-backend", "warning", "both NetworkManager and systemd-networkd are active", "")
	case nm == "active":
		add("network-backend", "ok", "NetworkManager active (systemd-networkd "+orUnknown(nd)+")", "")
	case nd == "active":
		add("network-backend", "ok", "systemd-networkd active", "")
	default:
		add("network-backend", "warning", "neither NetworkManager nor systemd-networkd is active", "")
	}

	// libvirt-guests
	settings := m.libvirtGuests()
	lg := m.unitState(ctx, "libvirt-guests.service")
	msg := "libvirt-guests.service " + orUnknown(lg)
	if len(settings) > 0 {
		msg += "; ON_BOOT=" + orDefault(settings["ON_BOOT"], "start") + " ON_SHUTDOWN=" + orDefault(settings["ON_SHUTDOWN"], "suspend")
	}
	status := "ok"
	if lg == "active" && orDefault(settings["ON_SHUTDOWN"], "suspend") == "shutdown" {
		status = "warning"
		msg += " (archmox-guests also stops archmox guests on shutdown; both shut down cleanly)"
	}
	add("libvirt-guests", status, msg, "")

	// nodatacow of the libvirt image dir (informational; never changed).
	if out, err := m.Run(ctx, "lsattr", "-d", LibvirtImagesDir); err != nil {
		add("btrfs-nocow", "ok", LibvirtImagesDir+": attributes not readable ("+firstLine(out, err)+")", "")
	} else if f := strings.Fields(string(out)); len(f) > 0 && strings.Contains(f[0], "C") {
		add("btrfs-nocow", "ok", LibvirtImagesDir+" has nodatacow (+C)", "")
	} else {
		add("btrfs-nocow", "warning", LibvirtImagesDir+" has no +C attribute (left unchanged; existing images keep copy-on-write)", "")
	}
	return out
}

// forwardPolicy reads the iptables FORWARD policy (root only; "" otherwise).
func (m *Module) forwardPolicy(ctx context.Context) string {
	if !m.Root() {
		return ""
	}
	out, err := m.Run(ctx, "iptables", "-S", "FORWARD")
	if err != nil {
		return ""
	}
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		if f := strings.Fields(sc.Text()); len(f) == 3 && f[0] == "-P" && f[1] == "FORWARD" {
			return f[2]
		}
	}
	return ""
}

// libvirtGuests parses the libvirt-guests settings file (KEY=value).
func (m *Module) libvirtGuests() map[string]string {
	for _, f := range libvirtGuestsFiles {
		b, err := os.ReadFile(m.hostFile(f))
		if err != nil {
			continue
		}
		out := map[string]string{}
		for _, l := range strings.Split(string(b), "\n") {
			l = strings.TrimSpace(l)
			if l == "" || strings.HasPrefix(l, "#") {
				continue
			}
			if k, v, ok := strings.Cut(l, "="); ok {
				out[strings.TrimSpace(k)] = strings.Trim(strings.TrimSpace(v), `"'`)
			}
		}
		return out
	}
	return nil
}

func orUnknown(s string) string { return orDefault(s, "unknown") }

func orDefault(s, d string) string {
	if s == "" {
		return d
	}
	return s
}

func firstLine(out []byte, err error) string {
	s := strings.TrimSpace(string(out))
	if s == "" && err != nil {
		s = err.Error()
	}
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	return s
}
