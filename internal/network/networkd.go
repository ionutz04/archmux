// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package network

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"archmox.dev/archmox/internal/api"
)

// NetworkdFilePrefix names every systemd-networkd file archmox writes.
const NetworkdFilePrefix = "50-archmox-"

const networkdHeader = "# Managed by archmox. Do not edit; changes are overwritten.\n"
const networkdConfigTag = "# archmox-config: "

// NetworkdBackend writes /etc/systemd/network/50-archmox-*.{netdev,network}
// and reloads networkd. Rollback restores the previous archmox files.
type NetworkdBackend struct {
	Dir    string // /etc/systemd/network
	Run    Runner
	host   *HostInfo
	active func(ctx context.Context) bool
}

func NewNetworkdBackend(h *HostInfo, r Runner) *NetworkdBackend {
	b := &NetworkdBackend{Dir: "/etc/systemd/network", Run: r, host: h}
	b.active = func(ctx context.Context) bool {
		out, err := r.Run(ctx, nil, "systemctl", "is-active", "systemd-networkd.service")
		return err == nil && strings.TrimSpace(string(out)) == "active"
	}
	return b
}

func (b *NetworkdBackend) Name() string { return "networkd" }

func (b *NetworkdBackend) Available(ctx context.Context) bool { return b.active(ctx) }

// renderNetworkd returns file name -> content for the desired set.
func renderNetworkd(desired []api.NetworkConfig) map[string]string {
	all := map[string]api.NetworkConfig{}
	for _, c := range desired {
		all[c.ID] = c
	}
	files := map[string]string{}
	// VLANs per raw device, attached in the raw device's .network.
	vlans := map[string][]string{}
	for _, c := range desired {
		if c.Type == api.NetVLAN {
			vlans[c.VLANRawDevice] = append(vlans[c.VLANRawDevice], c.ID)
		}
	}
	for k := range vlans {
		sort.Strings(vlans[k])
	}
	for _, c := range desired {
		cfgJSON, _ := json.Marshal(stripStatus(c))
		var nd strings.Builder
		nd.WriteString(networkdHeader)
		nd.WriteString(networkdConfigTag + string(cfgJSON) + "\n\n")
		nd.WriteString("[NetDev]\nName=" + c.ID + "\n")
		switch c.Type {
		case api.NetBridge:
			nd.WriteString("Kind=bridge\n")
		case api.NetBond:
			nd.WriteString("Kind=bond\n")
		case api.NetVLAN:
			nd.WriteString("Kind=vlan\n")
		}
		if c.MTU > 0 {
			fmt.Fprintf(&nd, "MTUBytes=%d\n", c.MTU)
		}
		switch c.Type {
		case api.NetBridge:
			nd.WriteString("\n[Bridge]\nSTP=" + yesno(c.STP) + "\n")
			if c.VLANAware {
				nd.WriteString("VLANFiltering=yes\n")
			}
		case api.NetBond:
			nd.WriteString("\n[Bond]\nMode=" + c.BondMode + "\nMIIMonitorSec=100ms\n")
			if c.BondHashPolicy != "" {
				nd.WriteString("TransmitHashPolicy=" + c.BondHashPolicy + "\n")
			}
		case api.NetVLAN:
			fmt.Fprintf(&nd, "\n[VLAN]\nId=%d\n", c.VLANID)
		}
		files[NetworkdFilePrefix+c.ID+".netdev"] = nd.String()

		var nw strings.Builder
		nw.WriteString(networkdHeader + "\n[Match]\nName=" + c.ID + "\n\n[Network]\n")
		if master, kind := controllerOf(c.ID, all); master != "" {
			nw.WriteString(networkdPortKey(kind) + "=" + master + "\n")
		} else {
			nw.WriteString("ConfigureWithoutCarrier=yes\n")
			dhcp := c.Method == "dhcp"
			if dhcp {
				nw.WriteString("DHCP=yes\n")
			}
			if c.CIDR != "" && c.Method != "manual" && !dhcp {
				nw.WriteString("Address=" + c.CIDR + "\n")
			}
			if c.CIDR6 != "" && c.Method != "manual" && !dhcp {
				nw.WriteString("Address=" + c.CIDR6 + "\n")
			}
			if c.Gateway != "" {
				nw.WriteString("Gateway=" + c.Gateway + "\n")
			}
			if c.Gateway6 != "" {
				nw.WriteString("Gateway=" + c.Gateway6 + "\n")
			}
			if c.CIDR6 == "" && !dhcp {
				nw.WriteString("LinkLocalAddressing=no\nIPv6AcceptRA=no\n")
			}
		}
		for _, v := range vlans[c.ID] {
			nw.WriteString("VLAN=" + v + "\n")
		}
		if c.Method == "dhcp" && c.Gateway == "" {
			nw.WriteString("\n[DHCPv4]\nUseGateway=no\n")
		}
		files[NetworkdFilePrefix+c.ID+".network"] = nw.String()

		ports, kind := c.BridgePorts, "bridge"
		if c.Type == api.NetBond {
			ports, kind = c.Slaves, "bond"
		}
		for _, p := range ports {
			if _, own := all[p]; own {
				continue
			}
			var pw strings.Builder
			pw.WriteString(networkdHeader + "\n[Match]\nName=" + p + "\n\n[Network]\n" + networkdPortKey(kind) + "=" + c.ID + "\n")
			files[NetworkdFilePrefix+c.ID+"-port-"+p+".network"] = pw.String()
		}
	}
	// VLANs on interfaces archmox does not own need a .network for the raw
	// device; validation requires takeover for that (it shadows other files).
	for raw, vs := range vlans {
		if _, own := all[raw]; own {
			continue
		}
		var w strings.Builder
		w.WriteString(networkdHeader + "\n[Match]\nName=" + raw + "\n\n[Network]\n")
		for _, v := range vs {
			w.WriteString("VLAN=" + v + "\n")
		}
		files[NetworkdFilePrefix+raw+"-vlans.network"] = w.String()
	}
	return files
}

func networkdPortKey(kind string) string {
	if kind == "bond" {
		return "Bond"
	}
	return "Bridge"
}

func yesno(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}

// readOwned returns the archmox files currently in Dir.
func (b *NetworkdBackend) readOwned() (map[string]string, error) {
	ents, err := os.ReadDir(b.Dir)
	if errors.Is(err, os.ErrNotExist) {
		return map[string]string{}, nil
	}
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, e := range ents {
		n := e.Name()
		if !strings.HasPrefix(n, NetworkdFilePrefix) || e.IsDir() {
			continue
		}
		data, err := os.ReadFile(filepath.Join(b.Dir, n))
		if err != nil {
			return nil, err
		}
		out[n] = string(data)
	}
	return out, nil
}

func (b *NetworkdBackend) Current(ctx context.Context) ([]api.NetworkConfig, error) {
	files, err := b.readOwned()
	if err != nil {
		return nil, err
	}
	var out []api.NetworkConfig
	for n, content := range files {
		if !strings.HasSuffix(n, ".netdev") {
			continue
		}
		for _, line := range strings.Split(content, "\n") {
			if raw, ok := strings.CutPrefix(line, networkdConfigTag); ok {
				var c api.NetworkConfig
				if json.Unmarshal([]byte(raw), &c) == nil {
					if l, ok := b.host.Link(c.ID); ok {
						c.Active = l.Up || len(l.Addrs) > 0
					}
					out = append(out, c)
				}
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (b *NetworkdBackend) Diff(ctx context.Context, desired []api.NetworkConfig) (string, error) {
	cur, err := b.readOwned()
	if err != nil {
		return "", err
	}
	return filesDiff(cur, renderNetworkd(desired)), nil
}

func filesDiff(cur, want map[string]string) string {
	names := map[string]bool{}
	for n := range cur {
		names[n] = true
	}
	for n := range want {
		names[n] = true
	}
	sorted := make([]string, 0, len(names))
	for n := range names {
		sorted = append(sorted, n)
	}
	sort.Strings(sorted)
	var sb strings.Builder
	for _, n := range sorted {
		c, inCur := cur[n]
		w, inWant := want[n]
		switch {
		case !inCur:
			fmt.Fprintf(&sb, "+ file %s\n", n)
		case !inWant:
			fmt.Fprintf(&sb, "- file %s\n", n)
		case c != w:
			fmt.Fprintf(&sb, "~ file %s\n", n)
		}
	}
	return sb.String()
}

type networkdCheckpoint struct {
	Files map[string]string `json:"files"` // previous archmox files
	// Netdevs lists archmox netdev names that existed before the apply;
	// netdevs created by the apply are deleted on restore.
	Netdevs []string `json:"netdevs"`
}

func netdevNames(files map[string]string) []string {
	var out []string
	for n := range files {
		if strings.HasSuffix(n, ".netdev") {
			out = append(out, strings.TrimSuffix(strings.TrimPrefix(n, NetworkdFilePrefix), ".netdev"))
		}
	}
	sort.Strings(out)
	return out
}

func (b *NetworkdBackend) Apply(ctx context.Context, desired []api.NetworkConfig, opts ApplyOptions) (Checkpoint, error) {
	cur, err := b.readOwned()
	if err != nil {
		return Checkpoint{}, err
	}
	data, _ := json.Marshal(networkdCheckpoint{Files: cur, Netdevs: netdevNames(cur)})
	cp := Checkpoint{ID: "networkd", Backend: b.Name(), Data: data}
	want := renderNetworkd(desired)
	if err := b.writeSet(ctx, cur, want); err != nil {
		return cp, err
	}
	return cp, nil
}

// writeSet replaces the archmox file set cur with want, reloads networkd and
// deletes netdevs that are no longer configured.
func (b *NetworkdBackend) writeSet(ctx context.Context, cur, want map[string]string) error {
	if err := os.MkdirAll(b.Dir, 0o755); err != nil {
		return err
	}
	for n, content := range want {
		if cur[n] == content {
			continue
		}
		tmp := filepath.Join(b.Dir, "."+n+".tmp")
		if err := os.WriteFile(tmp, []byte(content), 0o644); err != nil {
			return err
		}
		if err := os.Rename(tmp, filepath.Join(b.Dir, n)); err != nil {
			return err
		}
	}
	for n := range cur {
		if _, keep := want[n]; !keep {
			if err := os.Remove(filepath.Join(b.Dir, n)); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	}
	if _, err := b.Run.Run(ctx, nil, "networkctl", "reload"); err != nil {
		return err
	}
	// networkd does not delete netdevs whose files vanished.
	keep := map[string]bool{}
	for _, n := range netdevNames(want) {
		keep[n] = true
	}
	for _, n := range netdevNames(cur) {
		if !keep[n] && validIfName(n) {
			if _, ok := b.host.Link(n); ok {
				if _, err := b.Run.Run(ctx, nil, "ip", "link", "delete", "dev", n); err != nil {
					return err
				}
			}
		}
	}
	// Changed interfaces need a reconfigure to pick up new .network files.
	var reconf []string
	for _, n := range netdevNames(want) {
		if _, ok := b.host.Link(n); ok {
			reconf = append(reconf, n)
		}
	}
	if len(reconf) > 0 {
		if _, err := b.Run.Run(ctx, nil, "networkctl", append([]string{"reconfigure"}, reconf...)...); err != nil {
			return err
		}
	}
	return nil
}

func (b *NetworkdBackend) Restore(ctx context.Context, cp Checkpoint) error {
	var nc networkdCheckpoint
	if err := json.Unmarshal(cp.Data, &nc); err != nil {
		return err
	}
	if nc.Files == nil {
		nc.Files = map[string]string{}
	}
	cur, err := b.readOwned()
	if err != nil {
		return err
	}
	return b.writeSet(ctx, cur, nc.Files)
}

func (b *NetworkdBackend) Commit(context.Context, Checkpoint) error { return nil }
