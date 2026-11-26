// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package cli

import (
	"fmt"
	"net/url"
	"os"

	"github.com/spf13/cobra"

	"archmox.dev/archmox/internal/api"
)

// archmox cluster status|nodes|pending|accept|reject|remove|invitations|recover
// (owned by WP-cluster; see docs/ARCHITECTURE.md §7).
func init() { Register(clusterCmd) }

func clusterCmd(a *App) *cobra.Command {
	cmd := &cobra.Command{Use: "cluster", Short: "cluster membership, discovery and join (pvecm-like)"}

	cmd.AddCommand(&cobra.Command{
		Use: "status", Short: "show cluster id, mode, quorum, leader and members", Args: cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			var st api.ClusterStatus
			if err := a.Do(c.Context(), "GET", "/cluster/status", nil, &st); err != nil {
				return err
			}
			if a.Output != "table" {
				return a.Print(st)
			}
			fmt.Fprintf(a.Out, "Cluster:  %s (%s)\nMode:     %s\nQuorate:  %v\nLeader:   %s\n\n", st.Name, st.ClusterID, st.Mode, st.Quorate, st.Leader)
			return a.Print(st.Nodes, "node", "id", "tailscale_ip", "role", "leader", "online", "version")
		},
	})
	cmd.AddCommand(&cobra.Command{
		Use: "nodes", Short: "list cluster members", Args: cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			var nodes []api.ClusterNode
			if err := a.Do(c.Context(), "GET", "/cluster/nodes", nil, &nodes); err != nil {
				return err
			}
			return a.Print(nodes, "node", "id", "tailscale_ip", "role", "leader", "online", "version", "joined_at")
		},
	})

	pending := &cobra.Command{
		Use: "pending", Short: "list discovered nodes that are not members", Args: cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			all, _ := c.Flags().GetBool("all")
			scan, _ := c.Flags().GetBool("scan")
			var list []api.PendingNode
			path, method := "/cluster/pending", "GET"
			if scan {
				path, method = "/cluster/discovery/scan", "POST"
			}
			if all {
				path += "?all=1"
			}
			if err := a.Do(c.Context(), method, path, nil, &list); err != nil {
				return err
			}
			return a.Print(list, "id", "node", "tailscale_ip", "state", "reason", "guests", "version", "last_seen")
		},
	}
	pending.Flags().Bool("all", false, "include rejected nodes")
	pending.Flags().Bool("scan", false, "run a discovery round first")
	cmd.AddCommand(pending)

	accept := &cobra.Command{
		Use: "accept <node-id>", Short: "accept a pending node into the cluster", Args: cobra.ExactArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			role, _ := c.Flags().GetString("role")
			return a.RunTask(c.Context(), "POST", "/cluster/pending/"+url.PathEscape(args[0])+"/accept", map[string]string{"role": role})
		},
	}
	accept.Flags().String("role", "auto", "raft role: auto, voter or nonvoter")
	cmd.AddCommand(accept)

	reject := &cobra.Command{
		Use: "reject <node-id>", Short: "reject a pending node (or --undo to allow it again)", Args: cobra.ExactArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			undo, _ := c.Flags().GetBool("undo")
			method := "POST"
			if undo {
				method = "DELETE"
			}
			return a.Do(c.Context(), method, "/cluster/pending/"+url.PathEscape(args[0])+"/reject", nil, nil)
		},
	}
	reject.Flags().Bool("undo", false, "remove a rejection")
	cmd.AddCommand(reject)

	remove := &cobra.Command{
		Use: "remove <node>", Short: "remove a member from the cluster", Args: cobra.ExactArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			force, _ := c.Flags().GetBool("force")
			path := "/cluster/nodes/" + url.PathEscape(args[0])
			if force {
				path += "?force=1"
			}
			return a.RunTask(c.Context(), "DELETE", path, nil)
		},
	}
	remove.Flags().Bool("force", false, "remove even if the node still has guests (their index entries become orphaned)")
	cmd.AddCommand(remove)

	inv := &cobra.Command{
		Use: "invitations", Short: "list join offers received by this node that need approval", Args: cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			var list []api.Invitation
			if err := a.Do(c.Context(), "GET", "/cluster/invitations", nil, &list); err != nil {
				return err
			}
			return a.Print(list, "id", "cluster_name", "cluster_id", "from_node", "from_ip", "expires_at")
		},
	}
	inv.AddCommand(&cobra.Command{
		Use: "accept <invitation-id>", Short: "accept an invitation and join that cluster", Args: cobra.ExactArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			return a.RunTask(c.Context(), "POST", "/cluster/invitations/"+url.PathEscape(args[0])+"/accept", nil)
		},
	})
	inv.AddCommand(&cobra.Command{
		Use: "decline <invitation-id>", Short: "decline an invitation", Args: cobra.ExactArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			return a.Do(c.Context(), "POST", "/cluster/invitations/"+url.PathEscape(args[0])+"/decline", nil, nil)
		},
	})
	cmd.AddCommand(inv)

	recover := &cobra.Command{
		Use: "recover", Short: "recover this node as a standalone cluster after losing the other members (root)", Args: cobra.NoArgs,
		Long: "Forces the local node into a single-voter cluster with its last applied state. The other members are dropped. " +
			"Use it only when they are gone for good (like `pvecm expected 1`, but permanent). Requires --standalone and --yes.",
		RunE: func(c *cobra.Command, _ []string) error {
			standalone, _ := c.Flags().GetBool("standalone")
			yes, _ := c.Flags().GetBool("yes")
			if !standalone {
				return usageError{fmt.Errorf("only --standalone recovery is supported")}
			}
			node, err := a.LocalNode(c.Context())
			if err != nil {
				return err
			}
			if !yes {
				fmt.Fprintf(os.Stderr, "This drops every other member from %s's view of the cluster. Re-run with --yes to confirm.\n", node)
				return usageError{fmt.Errorf("confirmation required")}
			}
			body := map[string]any{"standalone": true, "confirm": node}
			if err := a.Do(c.Context(), "POST", "/cluster/recover", body, nil); err != nil {
				return err
			}
			fmt.Fprintf(a.Out, "node %s recovered as a standalone cluster\n", node)
			return nil
		},
	}
	recover.Flags().Bool("standalone", false, "become a single-node cluster with the local state")
	recover.Flags().Bool("yes", false, "confirm")
	cmd.AddCommand(recover)

	return cmd
}
