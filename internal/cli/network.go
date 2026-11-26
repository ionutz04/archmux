// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package cli

// `archmox network ...` and `archmox firewall ...` (owned by WP-net).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"archmox.dev/archmox/internal/api"
)

func init() {
	Register(networkCmd)
	Register(firewallCmd)
}

var networkColumns = []string{"id", "type", "active", "pending", "autostart", "cidr", "bridge_ports", "managed_by", "comments"}

// nodeFlag resolves --node or the answering node.
func nodeOf(ctx context.Context, a *App, node string) (string, error) {
	if node != "" {
		return node, nil
	}
	return a.LocalNode(ctx)
}

// kvBody builds a JSON object from key=value arguments. Values are parsed
// as JSON when possible (numbers, booleans, arrays), else taken as strings;
// "a,b" for list keys becomes ["a","b"].
func kvBody(args []string, listKeys map[string]bool) (map[string]any, error) {
	body := map[string]any{}
	for _, kv := range args {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || k == "" {
			return nil, usageError{fmt.Errorf("expected key=value, got %q", kv)}
		}
		if listKeys[k] && !strings.HasPrefix(v, "[") {
			var xs []string
			if v != "" {
				xs = strings.Split(v, ",")
			}
			body[k] = xs
			continue
		}
		var j any
		if err := json.Unmarshal([]byte(v), &j); err == nil {
			body[k] = j
		} else {
			body[k] = v
		}
	}
	return body, nil
}

var netListKeys = map[string]bool{"bridge_ports": true, "slaves": true, "delete": true}

func networkCmd(a *App) *cobra.Command {
	var node string
	cmd := &cobra.Command{
		Use:   "network",
		Short: "host networks (bridges, bonds, VLANs) and libvirt networks",
		Long: `Host interface changes (bridge, bond, vlan) are pending until applied.
"apply" makes them live and confirms automatically once the API is still
reachable; without confirmation they are reverted after the timeout.
libvirt networks are created and changed immediately.`,
	}
	cmd.PersistentFlags().StringVar(&node, "node", "", "node (default: the node answering the API)")
	base := func(c *cobra.Command) (string, error) {
		n, err := nodeOf(c.Context(), a, node)
		if err != nil {
			return "", err
		}
		return "/nodes/" + url.PathEscape(n) + "/network", nil
	}

	var typ string
	list := &cobra.Command{
		Use: "list", Short: "list networks (physical NICs, archmox interfaces, libvirt networks)", Args: cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			p, err := base(c)
			if err != nil {
				return err
			}
			if typ != "" {
				p += "?type=" + url.QueryEscape(typ)
			}
			var out []api.NetworkConfig
			if err := a.Do(c.Context(), "GET", p, nil, &out); err != nil {
				return err
			}
			return a.Print(out, networkColumns...)
		},
	}
	list.Flags().StringVar(&typ, "type", "", "filter: bridge|bond|vlan|libvirt|physical")

	get := &cobra.Command{
		Use: "get <id>", Short: "show one network", Args: cobra.ExactArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			p, err := base(c)
			if err != nil {
				return err
			}
			var out api.NetworkConfig
			if err := a.Do(c.Context(), "GET", p+"/"+url.PathEscape(args[0]), nil, &out); err != nil {
				return err
			}
			return a.Print(out)
		},
	}

	create := &cobra.Command{
		Use:   "create <id> <type> [key=value ...]",
		Short: "add a bridge/bond/vlan (pending) or a libvirt network",
		Example: `  archmox network create amxtbr0 bridge method=static cidr=10.250.0.1/24
  archmox network create bond0 bond slaves=eno1,eno2 bond_mode=802.3ad
  archmox network create lab libvirt 'libvirt={"forward":"nat","cidr":"10.10.0.1/24","dhcp_range":["10.10.0.100","10.10.0.200"]}'`,
		Args: cobra.MinimumNArgs(2),
		RunE: func(c *cobra.Command, args []string) error {
			p, err := base(c)
			if err != nil {
				return err
			}
			body, err := kvBody(args[2:], netListKeys)
			if err != nil {
				return err
			}
			body["id"], body["type"] = args[0], args[1]
			var out api.NetworkConfig
			if err := a.Do(c.Context(), "POST", p, body, &out); err != nil {
				return err
			}
			return a.Print(out)
		},
	}

	set := &cobra.Command{
		Use:     "set <id> key=value ...",
		Short:   "change a network (host interfaces: pending until apply)",
		Example: "  archmox network set amxtbr0 comments='lab bridge' delete=mtu",
		Args:    cobra.MinimumNArgs(2),
		RunE: func(c *cobra.Command, args []string) error {
			p, err := base(c)
			if err != nil {
				return err
			}
			body, err := kvBody(args[1:], netListKeys)
			if err != nil {
				return err
			}
			var out map[string]any
			if err := a.Do(c.Context(), "PUT", p+"/"+url.PathEscape(args[0]), body, &out); err != nil {
				return err
			}
			return a.Print(out)
		},
	}

	del := &cobra.Command{
		Use: "delete <id>", Short: "delete a network (host interfaces: pending until apply)", Args: cobra.ExactArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			p, err := base(c)
			if err != nil {
				return err
			}
			return a.Do(c.Context(), "DELETE", p+"/"+url.PathEscape(args[0]), nil, nil)
		},
	}

	diff := &cobra.Command{
		Use: "diff", Short: "show pending host interface changes", Args: cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			p, err := base(c)
			if err != nil {
				return err
			}
			var s string
			if err := a.Do(c.Context(), "GET", p+"/diff", nil, &s); err != nil {
				return err
			}
			if s == "" {
				s = "no pending changes\n"
			}
			fmt.Fprint(a.Out, s)
			return nil
		},
	}

	revert := &cobra.Command{
		Use: "revert", Short: "discard all pending host interface changes", Args: cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			p, err := base(c)
			if err != nil {
				return err
			}
			return a.Do(c.Context(), "DELETE", p, nil, nil)
		},
	}

	var timeout int
	var noConfirm bool
	apply := &cobra.Command{
		Use:   "apply",
		Short: "apply pending changes; confirm automatically if the API stays reachable",
		Long: `Applies all pending host interface changes. Unless confirmed within the
timeout (archmox.yaml network.apply_timeout, default 120 s) the previous
configuration is restored. By default the CLI confirms on its own after
checking that the API still answers; --no-confirm leaves that to you
("archmox network confirm <apply-id>"). --timeout 0 disables the revert
(root only).`,
		Args: cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			p, err := base(c)
			if err != nil {
				return err
			}
			body := map[string]any{}
			if c.Flags().Changed("timeout") {
				body["timeout"] = timeout
			}
			var res api.NetworkApply
			if err := a.Do(c.Context(), "POST", p+"/apply", body, &res); err != nil {
				return err
			}
			if res.Diff != "" {
				fmt.Fprint(a.Err, res.Diff)
			}
			if res.RevertAt.IsZero() {
				fmt.Fprintln(a.Err, "applied (no auto-revert)")
				return nil
			}
			if noConfirm {
				fmt.Fprintf(a.Out, "applied; confirm with: archmox network confirm %s (reverts at %s)\n", res.ApplyID, res.RevertAt.Local().Format(time.RFC3339))
				return nil
			}
			// Re-check connectivity with a fresh connection before confirming.
			a.client = nil
			if _, err := a.LocalNode(c.Context()); err != nil {
				return fmt.Errorf("API unreachable after apply, not confirming (reverts at %s): %w", res.RevertAt.Local().Format(time.RFC3339), err)
			}
			if err := a.Do(c.Context(), "POST", p+"/confirm", map[string]string{"apply_id": res.ApplyID}, nil); err != nil {
				return err
			}
			fmt.Fprintln(a.Err, "applied and confirmed")
			return nil
		},
	}
	apply.Flags().IntVar(&timeout, "timeout", 0, "auto-revert timeout in seconds (0 = none, root only)")
	apply.Flags().BoolVar(&noConfirm, "no-confirm", false, "do not confirm; print the apply id")

	confirm := &cobra.Command{
		Use: "confirm <apply-id>", Short: "confirm an applied change (stops the auto-revert)", Args: cobra.ExactArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			p, err := base(c)
			if err != nil {
				return err
			}
			return a.Do(c.Context(), "POST", p+"/confirm", map[string]string{"apply_id": args[0]}, nil)
		},
	}

	leases := &cobra.Command{
		Use: "leases <libvirt-network>", Short: "DHCP leases of a libvirt network", Args: cobra.ExactArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			p, err := base(c)
			if err != nil {
				return err
			}
			var out []map[string]any
			if err := a.Do(c.Context(), "GET", p+"/"+url.PathEscape(args[0])+"/leases", nil, &out); err != nil {
				return err
			}
			return a.Print(out, "mac", "ip", "hostname", "expires")
		},
	}
	cmd.AddCommand(list, get, create, set, del, diff, revert, apply, confirm, leases)
	return cmd
}

// ---------------------------------------------------------------- firewall

var fwRuleColumns = []string{"pos", "type", "action", "macro", "iface", "source", "dest", "proto", "dport", "sport", "log", "enable", "comment"}

var fwListKeys = map[string]bool{}

// fwScope maps --node/--vmid/--group flags to an API path prefix.
type fwScope struct {
	node, guest, group string
	vmid               int
}

func (s fwScope) path(ctx context.Context, a *App) (string, error) {
	switch {
	case s.group != "":
		return "/cluster/firewall/groups/" + url.PathEscape(s.group), nil
	case s.vmid != 0:
		n, err := nodeOf(ctx, a, s.node)
		if err != nil {
			return "", err
		}
		gt := s.guest
		if gt == "" {
			gt = "qemu"
		}
		if gt != "qemu" && gt != "lxc" {
			return "", usageError{errors.New("--guest-type must be qemu or lxc")}
		}
		return fmt.Sprintf("/nodes/%s/%s/%d/firewall", url.PathEscape(n), gt, s.vmid), nil
	case s.node != "":
		return "/nodes/" + url.PathEscape(s.node) + "/firewall", nil
	default:
		return "/cluster/firewall", nil
	}
}

// rulesPath is where rules of a scope live (groups keep rules directly under the group path).
func (s fwScope) rulesPath(ctx context.Context, a *App) (string, error) {
	p, err := s.path(ctx, a)
	if err != nil || s.group != "" {
		return p, err
	}
	return p + "/rules", nil
}

func ruleBody(args []string) (map[string]any, error) {
	body, err := kvBody(args, fwListKeys)
	if err != nil {
		return nil, err
	}
	for _, k := range []string{"dport", "sport", "source", "dest", "comment", "macro", "iface", "proto", "action", "type", "log"} {
		if v, ok := body[k]; ok {
			body[k] = fmt.Sprint(v) // keep "22" and "80,443" as strings
		}
	}
	if _, ok := body["enable"]; !ok {
		body["enable"] = true
	}
	return body, nil
}

func firewallCmd(a *App) *cobra.Command {
	var sc fwScope
	cmd := &cobra.Command{
		Use:   "firewall",
		Short: "archmox nftables firewall (cluster, node and guest rules, groups, IP sets)",
		Long: `Without --node/--vmid/--group commands act on the cluster (datacenter)
level. The firewall is only loaded when archmox.yaml firewall.enabled is
true AND the cluster option enable is set.`,
	}
	cmd.PersistentFlags().StringVar(&sc.node, "node", "", "node level (or the node of --vmid)")
	cmd.PersistentFlags().IntVar(&sc.vmid, "vmid", 0, "guest level")
	cmd.PersistentFlags().StringVar(&sc.guest, "guest-type", "qemu", "qemu|lxc for --vmid")
	cmd.PersistentFlags().StringVar(&sc.group, "group", "", "security group (rules commands)")

	options := &cobra.Command{
		Use: "options [key=value ...]", Short: "show or set options (enable, policy_in, policy_out)",
		Example: "  archmox firewall options enable=true policy_in=DROP\n  archmox firewall options --vmid 100 enable=true",
		RunE: func(c *cobra.Command, args []string) error {
			p, err := sc.path(c.Context(), a)
			if err != nil {
				return err
			}
			if sc.group != "" {
				return usageError{errors.New("groups have no options")}
			}
			var cur api.FirewallOptions
			if err := a.Do(c.Context(), "GET", p+"/options", nil, &cur); err != nil {
				return err
			}
			if len(args) == 0 {
				return a.Print(cur)
			}
			body, err := kvBody(args, nil)
			if err != nil {
				return err
			}
			merged := map[string]any{"enable": cur.Enable, "policy_in": cur.PolicyIn, "policy_out": cur.PolicyOut, "digest": cur.Digest}
			for k, v := range body {
				merged[k] = v
			}
			var out map[string]any
			if err := a.Do(c.Context(), "PUT", p+"/options", merged, &out); err != nil {
				return err
			}
			return a.Print(out)
		},
	}

	rules := &cobra.Command{Use: "rules", Short: "list and edit rules"}
	rules.AddCommand(&cobra.Command{
		Use: "list", Args: cobra.NoArgs, Short: "list rules in order",
		RunE: func(c *cobra.Command, _ []string) error {
			p, err := sc.rulesPath(c.Context(), a)
			if err != nil {
				return err
			}
			var out []api.FirewallRule
			if err := a.Do(c.Context(), "GET", p, nil, &out); err != nil {
				return err
			}
			return a.Print(out, fwRuleColumns...)
		},
	}, &cobra.Command{
		Use: "add key=value ...", Short: "add a rule at the top",
		Example: "  archmox firewall rules add type=in action=ACCEPT macro=SSH source=+trusted\n  archmox firewall rules add --node omarchyhq type=in action=DROP proto=tcp dport=8080 log=info",
		Args:    cobra.MinimumNArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			p, err := sc.rulesPath(c.Context(), a)
			if err != nil {
				return err
			}
			body, err := ruleBody(args)
			if err != nil {
				return err
			}
			return a.Do(c.Context(), "POST", p, body, nil)
		},
	}, &cobra.Command{
		Use: "set <pos> key=value ...", Short: "replace the rule at pos (moveto=N to move it)", Args: cobra.MinimumNArgs(2),
		RunE: func(c *cobra.Command, args []string) error {
			p, err := sc.rulesPath(c.Context(), a)
			if err != nil {
				return err
			}
			pos, err := strconv.Atoi(args[0])
			if err != nil {
				return usageError{fmt.Errorf("pos: %w", err)}
			}
			var cur []api.FirewallRule
			if err := a.Do(c.Context(), "GET", p, nil, &cur); err != nil {
				return err
			}
			if pos < 0 || pos >= len(cur) {
				return fmt.Errorf("no rule at position %d", pos)
			}
			body, err := kvBody(args[1:], nil)
			if err != nil {
				return err
			}
			mt, hasMove := body["moveto"]
			delete(body, "moveto")
			b, _ := json.Marshal(cur[pos])
			var merged map[string]any
			_ = json.Unmarshal(b, &merged)
			delete(merged, "pos")
			for k, v := range body {
				switch k {
				case "enable":
					merged[k] = v
				default:
					merged[k] = fmt.Sprint(v)
				}
			}
			if hasMove {
				n, err := strconv.Atoi(fmt.Sprint(mt))
				if err != nil || n < 0 {
					return usageError{fmt.Errorf("moveto must be a position >= 0")}
				}
				merged["moveto"] = n
			}
			return a.Do(c.Context(), "PUT", fmt.Sprintf("%s/%d", p, pos), merged, nil)
		},
	}, &cobra.Command{
		Use: "delete <pos>", Short: "delete the rule at pos", Args: cobra.ExactArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			p, err := sc.rulesPath(c.Context(), a)
			if err != nil {
				return err
			}
			return a.Do(c.Context(), "DELETE", p+"/"+url.PathEscape(args[0]), nil, nil)
		},
	})

	groups := &cobra.Command{Use: "group", Short: "security groups (cluster level)"}
	groups.AddCommand(&cobra.Command{
		Use: "list", Args: cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			var out []api.FirewallGroup
			if err := a.Do(c.Context(), "GET", "/cluster/firewall/groups", nil, &out); err != nil {
				return err
			}
			return a.Print(out, "group", "comment")
		},
	}, &cobra.Command{
		Use: "create <name> [comment]", Args: cobra.RangeArgs(1, 2),
		RunE: func(c *cobra.Command, args []string) error {
			body := map[string]any{"group": args[0]}
			if len(args) > 1 {
				body["comment"] = args[1]
			}
			return a.Do(c.Context(), "POST", "/cluster/firewall/groups", body, nil)
		},
	}, &cobra.Command{
		Use: "delete <name>", Args: cobra.ExactArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			return a.Do(c.Context(), "DELETE", "/cluster/firewall/groups/"+url.PathEscape(args[0]), nil, nil)
		},
	})

	ipset := &cobra.Command{Use: "ipset", Short: "IP sets (cluster level; reference as +name)"}
	ipset.AddCommand(&cobra.Command{
		Use: "list [name]", Args: cobra.MaximumNArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			if len(args) == 1 {
				var out []api.IPSetEntry
				if err := a.Do(c.Context(), "GET", "/cluster/firewall/ipset/"+url.PathEscape(args[0]), nil, &out); err != nil {
					return err
				}
				return a.Print(out, "cidr", "nomatch", "comment")
			}
			var out []api.FirewallIPSet
			if err := a.Do(c.Context(), "GET", "/cluster/firewall/ipset", nil, &out); err != nil {
				return err
			}
			return a.Print(out, "name", "comment")
		},
	}, &cobra.Command{
		Use: "create <name> [comment]", Args: cobra.RangeArgs(1, 2),
		RunE: func(c *cobra.Command, args []string) error {
			body := map[string]any{"name": args[0]}
			if len(args) > 1 {
				body["comment"] = args[1]
			}
			return a.Do(c.Context(), "POST", "/cluster/firewall/ipset", body, nil)
		},
	}, &cobra.Command{
		Use: "delete <name>", Args: cobra.ExactArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			return a.Do(c.Context(), "DELETE", "/cluster/firewall/ipset/"+url.PathEscape(args[0]), nil, nil)
		},
	}, &cobra.Command{
		Use: "add <name> <cidr> [nomatch]", Args: cobra.RangeArgs(2, 3),
		RunE: func(c *cobra.Command, args []string) error {
			body := map[string]any{"cidr": args[1], "nomatch": len(args) == 3 && args[2] == "nomatch"}
			return a.Do(c.Context(), "POST", "/cluster/firewall/ipset/"+url.PathEscape(args[0]), body, nil)
		},
	}, &cobra.Command{
		Use: "remove <name> <cidr>", Args: cobra.ExactArgs(2),
		RunE: func(c *cobra.Command, args []string) error {
			return a.Do(c.Context(), "DELETE", "/cluster/firewall/ipset/"+url.PathEscape(args[0])+"/"+url.PathEscape(args[1]), nil, nil)
		},
	})

	ruleset := &cobra.Command{
		Use: "ruleset", Short: "print the compiled nftables script of a node", Args: cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			n, err := nodeOf(c.Context(), a, sc.node)
			if err != nil {
				return err
			}
			var rs api.FirewallRuleset
			if err := a.Do(c.Context(), "GET", "/nodes/"+url.PathEscape(n)+"/firewall/ruleset", nil, &rs); err != nil {
				return err
			}
			if a.Output != OutputTable {
				return a.Print(rs)
			}
			fmt.Fprintf(a.Err, "enabled: %v, loaded: %v\n", rs.Enabled, rs.Loaded)
			fmt.Fprint(a.Out, rs.Script)
			return nil
		},
	}

	var limit int
	logCmd := &cobra.Command{
		Use: "log", Short: "recent firewall log lines (prefix archmox-fw:)", Args: cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			n, err := nodeOf(c.Context(), a, sc.node)
			if err != nil {
				return err
			}
			var lines []string
			if err := a.Do(c.Context(), "GET", fmt.Sprintf("/nodes/%s/firewall/log?limit=%d", url.PathEscape(n), limit), nil, &lines); err != nil {
				return err
			}
			for _, l := range lines {
				fmt.Fprintln(a.Out, l)
			}
			return nil
		},
	}
	logCmd.Flags().IntVar(&limit, "limit", 100, "number of lines")

	macrosCmd := &cobra.Command{
		Use: "macros", Short: "list rule macros", Args: cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			var out []map[string]string
			if err := a.Do(c.Context(), "GET", "/cluster/firewall/macros", nil, &out); err != nil {
				return err
			}
			return a.Print(out, "macro", "descr")
		},
	}
	cmd.AddCommand(options, rules, groups, ipset, ruleset, logCmd, macrosCmd)
	return cmd
}
