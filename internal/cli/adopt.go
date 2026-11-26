// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package cli

// `archmox adopt ...`: in-place adoption of libvirt domains and networks
// (ARCHITECTURE §15, docs/ADOPT-RUN.md). Owned by WP-migrate.

import (
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/spf13/cobra"

	"archmox.dev/archmox/internal/api"
)

func init() { Register(adoptCmd) }

type adoptScan struct {
	Candidates []api.AdoptCandidate `json:"candidates"`
	HostChecks []struct {
		ID      string `json:"id"`
		Status  string `json:"status"`
		Message string `json:"message"`
		Fix     string `json:"fix,omitempty"`
	} `json:"host_checks"`
}

func adoptCmd(a *App) *cobra.Command {
	var node string
	cmd := &cobra.Command{
		Use:   "adopt",
		Short: "adopt existing libvirt domains and networks in place (no restart, no disk copy)",
		Long: `Adoption takes over a libvirt domain or network in place. Every libvirt
definition is backed up first; the only libvirt write is the archmox
<metadata> element. Release removes it again. Full rollback of a domain:
virsh define <backup>/domain-<name>.inactive.xml (see "archmox adopt backups").

Order: scan, then a dry run (--dry-run) of each object, then networks, then VMs.`,
	}
	cmd.PersistentFlags().StringVar(&node, "node", "", "node (default: the node answering the API)")
	base := func(ctx context.Context) (string, error) {
		n, err := nodeOf(ctx, a, node)
		if err != nil {
			return "", err
		}
		return "/nodes/" + esc(n) + "/adopt", nil
	}

	scan := &cobra.Command{
		Use: "scan", Short: "read-only preflight: libvirt objects, proposed mapping, blockers, host checks", Args: cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			p, err := base(c.Context())
			if err != nil {
				return err
			}
			var res adoptScan
			if err := a.Do(c.Context(), "GET", p+"/scan", nil, &res); err != nil {
				return err
			}
			if a.Output != OutputTable {
				return a.Print(res)
			}
			type row struct {
				Kind     string `json:"kind"`
				Name     string `json:"name"`
				State    string `json:"state"`
				Adopted  string `json:"adopted"`
				Blockers int    `json:"blockers"`
				Warnings int    `json:"warnings"`
			}
			rows := []row{}
			for _, cd := range res.Candidates {
				r := row{Kind: cd.Kind, Name: cd.Name, State: cd.State, Adopted: "no"}
				if cd.Managed {
					r.Adopted = "yes"
					if cd.VMID != 0 {
						r.Adopted = "vmid " + cd.VMID.String()
					}
				}
				for _, i := range cd.Issues {
					switch i.Severity {
					case "blocker":
						r.Blockers++
					case "warning":
						r.Warnings++
					}
				}
				rows = append(rows, r)
			}
			if err := a.Print(rows, "kind", "name", "state", "adopted", "blockers", "warnings"); err != nil {
				return err
			}
			fmt.Fprintln(a.Out)
			if err := a.Print(res.HostChecks, "id", "status", "message"); err != nil {
				return err
			}
			for _, cd := range res.Candidates {
				for _, i := range cd.Issues {
					if i.Severity != "info" {
						fmt.Fprintf(a.Out, "%s %s: %s: %s\n", cd.Kind, cd.Name, i.Severity, i.Message)
					}
				}
			}
			return nil
		},
	}

	adopt := func(kind string) *cobra.Command {
		var req api.AdoptRequest
		var vmid int
		c := &cobra.Command{
			Use:  kind + " <name>",
			Args: cobra.ExactArgs(1),
			RunE: func(c *cobra.Command, args []string) error {
				p, err := base(c.Context())
				if err != nil {
					return err
				}
				req.Kind, req.Name, req.VMID = kind, args[0], api.VMID(vmid)
				if req.DryRun {
					var plan api.AdoptCandidate
					if err := a.Do(c.Context(), "POST", p, req, &plan); err != nil {
						return err
					}
					if a.Output != OutputTable {
						return a.Print(plan)
					}
					printPlan(a.Out, plan)
					return nil
				}
				return a.RunTask(c.Context(), "POST", p, req)
			},
		}
		f := c.Flags()
		f.BoolVar(&req.DryRun, "dry-run", false, "only print the plan; change nothing")
		if kind == "vm" {
			c.Short = "adopt a libvirt domain as a VM (backup, config import, metadata tag)"
			f.IntVar(&vmid, "vmid", 0, "VMID to assign (default: the next free one)")
			f.BoolVar(&req.CreateStorage, "create-storage", false, "create a dir storage for disk directories outside every storage (libvirt's images dir always maps to libvirt-images)")
			f.BoolVar(&req.HandOverAutostart, "handover-autostart", false, "turn libvirt autostart off and let archmox start the guest on boot")
		} else {
			c.Short = "adopt a libvirt network (registration only; libvirt is not changed)"
		}
		return c
	}

	var relVMID int
	var relNet string
	release := &cobra.Command{
		Use: "release", Short: "forget an adopted VM or network (removes the metadata; the libvirt object stays)", Args: cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			if (relVMID == 0) == (relNet == "") {
				return usageError{fmt.Errorf("give exactly one of --vmid or --network")}
			}
			p, err := base(c.Context())
			if err != nil {
				return err
			}
			body := map[string]any{}
			if relVMID != 0 {
				body["vmid"] = relVMID
			} else {
				body["network"] = relNet
			}
			return a.RunTask(c.Context(), "POST", p+"/release", body)
		},
	}
	release.Flags().IntVar(&relVMID, "vmid", 0, "VMID of an adopted VM")
	release.Flags().StringVar(&relNet, "network", "", "name of an adopted libvirt network")

	backups := &cobra.Command{
		Use: "backups", Short: "list the XML backups written before each adoption", Args: cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			p, err := base(c.Context())
			if err != nil {
				return err
			}
			var out []struct {
				Dir   string   `json:"dir"`
				Time  string   `json:"time"`
				Files []string `json:"files"`
			}
			if err := a.Do(c.Context(), "GET", p+"/backups", nil, &out); err != nil {
				return err
			}
			if a.Output != OutputTable {
				return a.Print(out)
			}
			type row struct {
				Dir   string `json:"dir"`
				Time  string `json:"time"`
				Files int    `json:"files"`
			}
			rows := []row{}
			for _, b := range out {
				rows = append(rows, row{b.Dir, b.Time, len(b.Files)})
			}
			if err := a.Print(rows, "dir", "time", "files"); err != nil {
				return err
			}
			if len(out) > 0 {
				fmt.Fprintf(a.Out, "\nrollback of a domain: virsh define %s/domain-<name>.inactive.xml\n", out[0].Dir)
			}
			return nil
		},
	}
	cmd.AddCommand(scan, adopt("vm"), adopt("network"), release, backups)
	return cmd
}

// printPlan renders a dry-run plan for humans.
func printPlan(w io.Writer, p api.AdoptCandidate) {
	switch p.Kind {
	case "vm":
		fmt.Fprintf(w, "domain %s (%s, uuid %s) becomes VM %d; libvirt autostart %s\n", p.Name, p.State, p.UUID, p.VMID, map[bool]string{true: "on", false: "off"}[p.Autostart])
	default:
		fmt.Fprintf(w, "libvirt network %s (%s) is registered; nothing changes in libvirt\n", p.Name, p.State)
	}
	if p.Managed {
		fmt.Fprintln(w, "already adopted; nothing to do")
	}
	for _, d := range p.Disks {
		fmt.Fprintf(w, "  disk %-8s %-4s %s -> %s\n", d.Slot, d.Target, d.Path, d.VolID)
	}
	for _, n := range p.Nets {
		fmt.Fprintf(w, "  nic  %-8s %s on %s -> network %s\n", n.Slot, n.MAC, n.Source, orDash(n.Network))
	}
	if len(p.CreateStorages) > 0 {
		fmt.Fprintf(w, "  creates storage: %s\n", strings.Join(p.CreateStorages, ", "))
	}
	if len(p.RegisterNetworks) > 0 {
		fmt.Fprintf(w, "  registers network: %s\n", strings.Join(p.RegisterNetworks, ", "))
	}
	for _, i := range p.Issues {
		fmt.Fprintf(w, "  %-7s %s\n", i.Severity, i.Message)
	}
	fmt.Fprintln(w, "steps: back up all libvirt XML; register networks/storage (archmox store only); store config + base XML (lock adopt); tag the domain metadata (the only libvirt write)")
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}
