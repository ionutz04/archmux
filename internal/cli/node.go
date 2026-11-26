// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package cli

import (
	"errors"
	"fmt"
	"net/url"
	"strconv"

	"github.com/spf13/cobra"

	"archmox.dev/archmox/internal/api"
)

// `archmox node ...`: host endpoints (WP-core).
func init() { Register(nodeCmd) }

func nodeCmd(a *App) *cobra.Command {
	var node string
	cmd := &cobra.Command{Use: "node", Short: "node status, services, journal and statistics"}
	cmd.PersistentFlags().StringVar(&node, "node", "", "target node (default: the node answering the API)")
	target := func(c *cobra.Command) (string, error) {
		if node != "" {
			return url.PathEscape(node), nil
		}
		n, err := a.LocalNode(c.Context())
		return url.PathEscape(n), err
	}
	get := func(use, short, suffix string, cols ...string) *cobra.Command {
		return &cobra.Command{Use: use, Short: short, Args: cobra.NoArgs, RunE: func(c *cobra.Command, _ []string) error {
			n, err := target(c)
			if err != nil {
				return err
			}
			var out any
			if err := a.Do(c.Context(), "GET", "/nodes/"+n+suffix, nil, &out); err != nil {
				return err
			}
			return a.Print(out, cols...)
		}}
	}
	cmd.AddCommand(&cobra.Command{Use: "list", Short: "list cluster nodes", Args: cobra.NoArgs, RunE: func(c *cobra.Command, _ []string) error {
		var out []api.Node
		if err := a.Do(c.Context(), "GET", "/nodes", nil, &out); err != nil {
			return err
		}
		return a.Print(out, "node", "status", "local", "version", "cpu", "mem", "maxmem", "uptime")
	}})
	cmd.AddCommand(get("status", "node status", "/status"))
	cmd.AddCommand(get("prereqs", "host prerequisite checks", "/prereqs", "id", "status", "message", "fix"))
	cmd.AddCommand(get("services", "state of relevant systemd units", "/services", "name", "active", "sub", "enabled", "desc"))
	cmd.AddCommand(get("dns", "resolver configuration", "/dns"))
	cmd.AddCommand(get("time", "time zone and NTP state", "/time"))

	cmd.AddCommand(&cobra.Command{Use: "service <unit> start|stop|restart|reload", Short: "control an allow-listed unit (task)", Args: cobra.ExactArgs(2),
		RunE: func(c *cobra.Command, args []string) error {
			n, err := target(c)
			if err != nil {
				return err
			}
			return a.RunTask(c.Context(), "POST", "/nodes/"+n+"/services/"+url.PathEscape(args[0])+"/"+url.PathEscape(args[1]), nil)
		}})

	var lines int
	var unit, since, until string
	journal := &cobra.Command{Use: "journal", Short: "show journal lines", Args: cobra.NoArgs, RunE: func(c *cobra.Command, _ []string) error {
		n, err := target(c)
		if err != nil {
			return err
		}
		q := url.Values{"lastentries": {strconv.Itoa(lines)}}
		for k, v := range map[string]string{"unit": unit, "since": since, "until": until} {
			if v != "" {
				q.Set(k, v)
			}
		}
		var out []string
		if err := a.Do(c.Context(), "GET", "/nodes/"+n+"/journal?"+q.Encode(), nil, &out); err != nil {
			return err
		}
		if a.Output != OutputTable {
			return a.Print(out)
		}
		for _, l := range out {
			fmt.Fprintln(a.Out, l)
		}
		return nil
	}}
	journal.Flags().IntVarP(&lines, "lines", "n", 100, "number of lines")
	journal.Flags().StringVarP(&unit, "unit", "u", "", "only this unit")
	journal.Flags().StringVar(&since, "since", "", "journalctl --since value")
	journal.Flags().StringVar(&until, "until", "", "journalctl --until value")
	cmd.AddCommand(journal)

	var timeframe string
	rrd := &cobra.Command{Use: "rrd", Short: "node statistics (rrddata)", Args: cobra.NoArgs, RunE: func(c *cobra.Command, _ []string) error {
		n, err := target(c)
		if err != nil {
			return err
		}
		var out any
		if err := a.Do(c.Context(), "GET", "/nodes/"+n+"/rrddata?timeframe="+url.QueryEscape(timeframe), nil, &out); err != nil {
			return err
		}
		return a.Print(out, "time", "cpu", "memused", "loadavg", "netin", "netout", "diskread", "diskwrite")
	}}
	rrd.Flags().StringVar(&timeframe, "timeframe", "hour", "hour, day, week, month or year")
	cmd.AddCommand(rrd)

	var onboot bool
	var vms []int
	startall := &cobra.Command{Use: "startall", Short: "start guests in startup order (task); --onboot honours the onboot flag", Args: cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			n, err := target(c)
			if err != nil {
				return err
			}
			body := map[string]any{"onboot": onboot}
			if len(vms) > 0 {
				body["vms"] = vms
			}
			return a.RunTask(c.Context(), "POST", "/nodes/"+n+"/startall", body)
		}}
	startall.Flags().BoolVar(&onboot, "onboot", true, "only guests with onboot set (--onboot=false: every guest)")
	startall.Flags().IntSliceVar(&vms, "vms", nil, "start exactly these VMIDs")
	cmd.AddCommand(startall)
	cmd.AddCommand(&cobra.Command{Use: "stopall", Short: "shut down all running guests in reverse startup order (task)", Args: cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			n, err := target(c)
			if err != nil {
				return err
			}
			return a.RunTask(c.Context(), "POST", "/nodes/"+n+"/stopall", nil)
		}})

	cmd.AddCommand(&cobra.Command{Use: "set-timezone <zone>", Short: "set the time zone", Args: cobra.ExactArgs(1), RunE: func(c *cobra.Command, args []string) error {
		n, err := target(c)
		if err != nil {
			return err
		}
		var out api.Updated
		if err := a.Do(c.Context(), "PUT", "/nodes/"+n+"/time", map[string]string{"timezone": args[0]}, &out); err != nil {
			return err
		}
		return a.Print(out)
	}})

	for _, p := range []struct{ use, cmd string }{{"reboot", "reboot"}, {"shutdown", "shutdown"}} {
		var yes bool
		pc := &cobra.Command{Use: p.use, Short: p.use + " the node (guests are not stopped first)", Args: cobra.NoArgs, RunE: func(c *cobra.Command, _ []string) error {
			if !yes {
				return usageError{errors.New("refusing without --yes")}
			}
			n, err := target(c)
			if err != nil {
				return err
			}
			return a.RunTask(c.Context(), "POST", "/nodes/"+n+"/status", map[string]string{"command": p.cmd})
		}}
		pc.Flags().BoolVar(&yes, "yes", false, "confirm")
		cmd.AddCommand(pc)
	}
	return cmd
}
