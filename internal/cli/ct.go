// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package cli

// `archmox ct ...`: containers, pct-like. Owned by WP-ct.

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"archmox.dev/archmox/internal/api"
)

func init() { Register(ctCmd) }

// parseKV parses "a=1,b=2" (a leading value without "=" is returned as first).
func parseKV(s string) (first string, kv map[string]string, err error) {
	kv = map[string]string{}
	for i, part := range strings.Split(s, ",") {
		k, v, ok := strings.Cut(part, "=")
		if !ok {
			if i == 0 {
				first = part
				continue
			}
			return "", nil, fmt.Errorf("bad option %q (want key=value)", part)
		}
		kv[strings.TrimSpace(k)] = strings.TrimSpace(v)
	}
	return first, kv, nil
}

func boolOpt(v string) bool { return v == "1" || v == "true" || v == "yes" || v == "on" }

// parseNet parses "network=amxtest0,ip=dhcp,gw=...,ip6=auto,hwaddr=..,name=eth0,tag=10,mtu=1500,firewall=1".
func parseNet(s string) (api.CTNICConfig, error) {
	first, kv, err := parseKV(s)
	if err != nil {
		return api.CTNICConfig{}, err
	}
	n := api.CTNICConfig{Network: first}
	for k, v := range kv {
		switch k {
		case "network", "bridge":
			n.Network = v
		case "name":
			n.Name = v
		case "hwaddr", "mac":
			n.MAC = v
		case "ip":
			n.IP = v
		case "gw":
			n.GW = v
		case "ip6":
			n.IP6 = v
		case "gw6":
			n.GW6 = v
		case "tag":
			if n.VLAN, err = strconv.Atoi(v); err != nil {
				return n, fmt.Errorf("tag: %v", err)
			}
		case "mtu":
			if n.MTU, err = strconv.Atoi(v); err != nil {
				return n, fmt.Errorf("mtu: %v", err)
			}
		case "rate":
			if n.RateMBps, err = strconv.ParseFloat(v, 64); err != nil {
				return n, fmt.Errorf("rate: %v", err)
			}
		case "firewall":
			n.Firewall = boolOpt(v)
		default:
			return n, fmt.Errorf("unknown NIC option %q", k)
		}
	}
	if n.Network == "" {
		return n, fmt.Errorf("network= is required")
	}
	return n, nil
}

// parseMount parses "local:4,mp=/data,ro=1" or "/host/dir,mp=/data".
func parseMount(s string) (api.MountPoint, error) {
	first, kv, err := parseKV(s)
	if err != nil {
		return api.MountPoint{}, err
	}
	m := api.MountPoint{Volume: first}
	for k, v := range kv {
		switch k {
		case "volume":
			m.Volume = v
		case "mp":
			m.Path = v
		case "ro":
			m.ReadOnly = boolOpt(v)
		case "backup":
			b := boolOpt(v)
			m.Backup = &b
		case "size":
			// informational; the size of a new volume is "<storage>:<GiB>"
		default:
			return m, fmt.Errorf("unknown mount point option %q", k)
		}
	}
	return m, nil
}

// ctFlags are the config flags shared by create and set.
type ctFlags struct {
	hostname, description, nameserver, searchdomain, tags, ostype string
	memory, swap, cores, cpuunits                                 int
	cpulimit                                                      float64
	onboot, protection, nesting, keyctl, fuse                     bool
	nets, mps                                                     []string
}

func (f *ctFlags) register(c *cobra.Command) {
	fl := c.Flags()
	fl.StringVar(&f.hostname, "hostname", "", "container hostname")
	fl.StringVar(&f.description, "description", "", "description")
	fl.StringVar(&f.nameserver, "nameserver", "", "DNS servers (space separated)")
	fl.StringVar(&f.searchdomain, "searchdomain", "", "DNS search domain")
	fl.StringVar(&f.tags, "tags", "", "tags (comma separated)")
	fl.StringVar(&f.ostype, "ostype", "", "OS type (default: autodetect)")
	fl.IntVar(&f.memory, "memory", 0, "memory limit in MiB")
	fl.IntVar(&f.swap, "swap", 0, "swap limit in MiB")
	fl.IntVar(&f.cores, "cores", 0, "CPU cores (CPU time cap)")
	fl.IntVar(&f.cpuunits, "cpuunits", 0, "CPU weight (cgroup2 cpu.weight)")
	fl.Float64Var(&f.cpulimit, "cpulimit", 0, "CPU limit in CPUs (e.g. 1.5)")
	fl.BoolVar(&f.onboot, "onboot", false, "start on boot")
	fl.BoolVar(&f.protection, "protection", false, "protect from deletion")
	fl.BoolVar(&f.nesting, "nesting", false, "allow nested containers")
	fl.BoolVar(&f.keyctl, "keyctl", false, "allow keyctl()")
	fl.BoolVar(&f.fuse, "fuse", false, "allow FUSE mounts")
	fl.StringArrayVar(&f.nets, "net", nil, "NIC as netN=network=ID,ip=dhcp|CIDR,gw=..,ip6=..,hwaddr=..,tag=.. (repeatable)")
	fl.StringArrayVar(&f.mps, "mp", nil, "mount point as mpN=<storage>:<GiB>|/host/path,mp=/path[,ro=1] (repeatable)")
}

// body builds a JSON object with the flags the user changed.
func (f *ctFlags) body(c *cobra.Command) (map[string]any, error) {
	b := map[string]any{}
	ch := c.Flags().Changed
	set := func(flag, key string, v any) {
		if ch(flag) {
			b[key] = v
		}
	}
	set("hostname", "hostname", f.hostname)
	set("description", "description", f.description)
	set("nameserver", "nameserver", f.nameserver)
	set("searchdomain", "searchdomain", f.searchdomain)
	set("ostype", "ostype", f.ostype)
	set("memory", "memory", f.memory)
	set("swap", "swap", f.swap)
	set("cores", "cores", f.cores)
	set("cpuunits", "cpuunits", f.cpuunits)
	set("cpulimit", "cpulimit", f.cpulimit)
	set("onboot", "onboot", f.onboot)
	set("protection", "protection", f.protection)
	if ch("tags") {
		b["tags"] = strings.Split(f.tags, ",")
	}
	if ch("nesting") || ch("keyctl") || ch("fuse") {
		b["features"] = api.CTFeatures{Nesting: f.nesting, Keyctl: f.keyctl, Fuse: f.fuse}
	}
	if len(f.nets) > 0 {
		nets := map[string]any{}
		for _, s := range f.nets {
			slot, spec, ok := strings.Cut(s, "=")
			if !ok || !strings.HasPrefix(slot, "net") {
				return nil, fmt.Errorf("--net %q: want netN=network=...", s)
			}
			n, err := parseNet(spec)
			if err != nil {
				return nil, fmt.Errorf("--net %s: %w", slot, err)
			}
			nets[slot] = n
		}
		b["nets"] = nets
	}
	if len(f.mps) > 0 {
		mps := map[string]any{}
		for _, s := range f.mps {
			slot, spec, ok := strings.Cut(s, "=")
			if !ok || !strings.HasPrefix(slot, "mp") {
				return nil, fmt.Errorf("--mp %q: want mpN=volume,mp=/path", s)
			}
			m, err := parseMount(spec)
			if err != nil {
				return nil, fmt.Errorf("--mp %s: %w", slot, err)
			}
			mps[slot] = m
		}
		b["mountpoints"] = mps
	}
	return b, nil
}

func ctCmd(a *App) *cobra.Command {
	cmd := &cobra.Command{Use: "ct", Short: "manage LXC containers (pct-like)"}
	base := func(ctx context.Context, vmid string) (string, error) {
		if _, err := api.ParseVMID(vmid); err != nil {
			return "", err
		}
		node, err := a.LocalNode(ctx)
		if err != nil {
			return "", err
		}
		return "/nodes/" + node + "/lxc/" + vmid, nil
	}
	nodePath := func(ctx context.Context, suffix string) (string, error) {
		node, err := a.LocalNode(ctx)
		if err != nil {
			return "", err
		}
		return "/nodes/" + node + suffix, nil
	}

	cmd.AddCommand(&cobra.Command{
		Use: "list", Short: "list containers", Args: cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			p, err := nodePath(c.Context(), "/lxc")
			if err != nil {
				return err
			}
			var out []api.CTStatus
			if err := a.Do(c.Context(), "GET", p, nil, &out); err != nil {
				return err
			}
			return a.Print(out, "vmid", "name", "status", "lock", "cpus", "maxmem", "uptime")
		},
	})

	// create
	{
		var f ctFlags
		var rootfs, password, sshKeys string
		var unpriv, start bool
		c := &cobra.Command{
			Use:   "create <vmid> <ostemplate>",
			Short: "create a container from a template volume (e.g. local:vztmpl/debian-13-...tar.xz)",
			Long: "Create a container. --rootfs is \"<storage>:<size in GiB>\". Containers are unprivileged unless\n" +
				"--unprivileged=false (root@pam only). Use vmid 0 for the next free VMID.",
			Args: cobra.ExactArgs(2),
			RunE: func(c *cobra.Command, args []string) error {
				node, err := a.LocalNode(c.Context())
				if err != nil {
					return err
				}
				b, err := f.body(c)
				if err != nil {
					return err
				}
				vmid, err := strconv.Atoi(args[0])
				if err != nil {
					return fmt.Errorf("invalid vmid %q", args[0])
				}
				if vmid != 0 {
					b["vmid"] = vmid
				}
				b["ostemplate"] = args[1]
				b["rootfs"] = map[string]any{"volume": rootfs}
				b["unprivileged"] = unpriv
				if password != "" {
					b["password"] = password
				}
				if sshKeys != "" {
					keys, err := os.ReadFile(sshKeys)
					if err != nil {
						return err
					}
					b["ssh_public_keys"] = string(keys)
				}
				if start {
					b["start"] = true
				}
				return a.RunTask(c.Context(), "POST", "/nodes/"+node+"/lxc", b)
			},
		}
		f.register(c)
		c.Flags().StringVar(&rootfs, "rootfs", "local:8", "root volume as <storage>:<GiB>")
		c.Flags().StringVar(&password, "password", "", "root password (set in the rootfs, never stored)")
		c.Flags().StringVar(&sshKeys, "ssh-public-keys", "", "file with authorized_keys for root")
		c.Flags().BoolVar(&unpriv, "unprivileged", true, "unprivileged container (user namespace)")
		c.Flags().BoolVar(&start, "start", false, "start after creation")
		cmd.AddCommand(c)
	}

	// set
	{
		var f ctFlags
		var del, revert []string
		var digest string
		c := &cobra.Command{
			Use: "set <vmid>", Short: "change container options (running CTs: limits live, the rest at next start)",
			Args: cobra.ExactArgs(1),
			RunE: func(c *cobra.Command, args []string) error {
				p, err := base(c.Context(), args[0])
				if err != nil {
					return err
				}
				b, err := f.body(c)
				if err != nil {
					return err
				}
				if len(del) > 0 {
					b["delete"] = del
				}
				if len(revert) > 0 {
					b["revert"] = revert
				}
				if digest != "" {
					b["digest"] = digest
				}
				var out map[string]any
				if err := a.Do(c.Context(), "PUT", p+"/config", b, &out); err != nil {
					return err
				}
				return a.Print(out)
			},
		}
		f.register(c)
		c.Flags().StringSliceVar(&del, "delete", nil, "keys or slots to remove (e.g. net1,mp0,description)")
		c.Flags().StringSliceVar(&revert, "revert", nil, "pending keys to drop")
		c.Flags().StringVar(&digest, "digest", "", "only apply if the config digest matches")
		cmd.AddCommand(c)
	}

	get := func(use, short, suffix string, cols ...string) *cobra.Command {
		return &cobra.Command{
			Use: use + " <vmid>", Short: short, Args: cobra.ExactArgs(1),
			RunE: func(c *cobra.Command, args []string) error {
				p, err := base(c.Context(), args[0])
				if err != nil {
					return err
				}
				var out any
				if err := a.Do(c.Context(), "GET", p+suffix, nil, &out); err != nil {
					return err
				}
				return a.Print(out, cols...)
			},
		}
	}
	cmd.AddCommand(
		get("config", "show the container config", "/config"),
		get("pending", "show config changes applied at next start", "/pending", "key", "value", "pending", "delete"),
		get("status", "show runtime status", "/status/current"),
		get("listsnapshot", "list snapshots", "/snapshot", "name", "snaptime", "parent", "description"),
	)

	for _, action := range []string{"start", "stop", "shutdown", "reboot", "suspend", "resume"} {
		var timeout int
		var force bool
		c := &cobra.Command{
			Use: action + " <vmid>", Short: action + " the container", Args: cobra.ExactArgs(1),
			RunE: func(c *cobra.Command, args []string) error {
				p, err := base(c.Context(), args[0])
				if err != nil {
					return err
				}
				var b map[string]any
				if c.Flags().Changed("timeout") || force {
					b = map[string]any{"timeout": timeout, "force_stop": force}
				}
				return a.RunTask(c.Context(), "POST", p+"/status/"+action, b)
			},
		}
		if action == "shutdown" || action == "reboot" {
			c.Flags().IntVar(&timeout, "timeout", 60, "seconds to wait for a clean shutdown")
			c.Flags().BoolVar(&force, "force-stop", false, "kill the container after the timeout")
		}
		cmd.AddCommand(c)
	}

	{
		var force, purge bool
		c := &cobra.Command{
			Use: "destroy <vmid>", Short: "delete the container and its volumes", Args: cobra.ExactArgs(1),
			RunE: func(c *cobra.Command, args []string) error {
				p, err := base(c.Context(), args[0])
				if err != nil {
					return err
				}
				q := url.Values{}
				if force {
					q.Set("force", "1")
				}
				if purge {
					q.Set("purge", "1")
				}
				if len(q) > 0 {
					p += "?" + q.Encode()
				}
				return a.RunTask(c.Context(), "DELETE", p, nil)
			},
		}
		c.Flags().BoolVar(&force, "force", false, "stop a running container first")
		c.Flags().BoolVar(&purge, "purge", false, "also remove it from jobs and ACLs")
		cmd.AddCommand(c)
	}

	{
		var desc string
		c := &cobra.Command{
			Use: "snapshot <vmid> <name>", Short: "create a snapshot (needs a snapshot-capable storage)", Args: cobra.ExactArgs(2),
			RunE: func(c *cobra.Command, args []string) error {
				p, err := base(c.Context(), args[0])
				if err != nil {
					return err
				}
				return a.RunTask(c.Context(), "POST", p+"/snapshot", map[string]any{"name": args[1], "description": desc})
			},
		}
		c.Flags().StringVar(&desc, "description", "", "snapshot description")
		cmd.AddCommand(c)
	}
	cmd.AddCommand(&cobra.Command{
		Use: "delsnapshot <vmid> <name>", Short: "delete a snapshot", Args: cobra.ExactArgs(2),
		RunE: func(c *cobra.Command, args []string) error {
			p, err := base(c.Context(), args[0])
			if err != nil {
				return err
			}
			return a.RunTask(c.Context(), "DELETE", p+"/snapshot/"+url.PathEscape(args[1]), nil)
		},
	})
	{
		var start bool
		c := &cobra.Command{
			Use: "rollback <vmid> <name>", Short: "roll back to a snapshot (stops the container)", Args: cobra.ExactArgs(2),
			RunE: func(c *cobra.Command, args []string) error {
				p, err := base(c.Context(), args[0])
				if err != nil {
					return err
				}
				return a.RunTask(c.Context(), "POST", p+"/snapshot/"+url.PathEscape(args[1])+"/rollback", map[string]any{"start": start})
			},
		}
		c.Flags().BoolVar(&start, "start", false, "start after the rollback")
		cmd.AddCommand(c)
	}
	{
		var hostname, storage, desc string
		var full bool
		c := &cobra.Command{
			Use: "clone <vmid> <newid>", Short: "clone a container (linked clones from templates by default)", Args: cobra.ExactArgs(2),
			RunE: func(c *cobra.Command, args []string) error {
				p, err := base(c.Context(), args[0])
				if err != nil {
					return err
				}
				newid, err := strconv.Atoi(args[1])
				if err != nil {
					return fmt.Errorf("invalid newid %q", args[1])
				}
				b := map[string]any{"newid": newid}
				if hostname != "" {
					b["name"] = hostname
				}
				if storage != "" {
					b["storage"] = storage
				}
				if desc != "" {
					b["description"] = desc
				}
				if c.Flags().Changed("full") {
					b["full"] = full
				}
				return a.RunTask(c.Context(), "POST", p+"/clone", b)
			},
		}
		c.Flags().StringVar(&hostname, "hostname", "", "hostname of the clone")
		c.Flags().StringVar(&storage, "storage", "", "target storage (full clones)")
		c.Flags().StringVar(&desc, "description", "", "description")
		c.Flags().BoolVar(&full, "full", false, "full copy (default: linked for templates, full otherwise)")
		cmd.AddCommand(c)
	}
	cmd.AddCommand(&cobra.Command{
		Use: "template <vmid>", Short: "convert a stopped container into a template", Args: cobra.ExactArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			p, err := base(c.Context(), args[0])
			if err != nil {
				return err
			}
			return a.RunTask(c.Context(), "POST", p+"/template", nil)
		},
	})
	cmd.AddCommand(&cobra.Command{
		Use: "resize <vmid> <rootfs|mpN> <size>", Short: "grow a volume (e.g. +4G or 16G)", Args: cobra.ExactArgs(3),
		RunE: func(c *cobra.Command, args []string) error {
			p, err := base(c.Context(), args[0])
			if err != nil {
				return err
			}
			return a.RunTask(c.Context(), "POST", p+"/resize", map[string]any{"disk": args[1], "size": args[2]})
		},
	})
	{
		var del bool
		c := &cobra.Command{
			Use: "move-volume <vmid> <rootfs|mpN> <storage>", Short: "move a volume to another storage (CT stopped)", Args: cobra.ExactArgs(3),
			RunE: func(c *cobra.Command, args []string) error {
				p, err := base(c.Context(), args[0])
				if err != nil {
					return err
				}
				return a.RunTask(c.Context(), "POST", p+"/move_volume", map[string]any{"volume": args[1], "storage": args[2], "delete": del})
			},
		}
		c.Flags().BoolVar(&del, "delete", false, "delete the source volume")
		cmd.AddCommand(c)
	}
	cmd.AddCommand(&cobra.Command{
		Use: "unlock <vmid>", Short: "clear the container lock (root)", Args: cobra.ExactArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			p, err := base(c.Context(), args[0])
			if err != nil {
				return err
			}
			return a.Do(c.Context(), "POST", p+"/unlock", nil, nil)
		},
	})

	// Templates (pveam-like).
	{
		var osFilter string
		c := &cobra.Command{
			Use: "available", Short: "list downloadable templates (images.linuxcontainers.org)", Args: cobra.NoArgs,
			RunE: func(c *cobra.Command, _ []string) error {
				p, err := nodePath(c.Context(), "/aplinfo")
				if err != nil {
					return err
				}
				var out []api.CTTemplate
				if err := a.Do(c.Context(), "GET", p, nil, &out); err != nil {
					return err
				}
				if osFilter != "" {
					kept := out[:0]
					for _, t := range out {
						if t.OS == osFilter {
							kept = append(kept, t)
						}
					}
					out = kept
				}
				sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
				return a.Print(out, "template", "os", "version", "arch")
			},
		}
		c.Flags().StringVar(&osFilter, "os", "", "only this distribution (debian, alpine, ...)")
		cmd.AddCommand(c)
	}
	cmd.AddCommand(&cobra.Command{
		Use: "download <storage> <template>", Short: "download a template to a storage (SHA-256 verified)", Args: cobra.ExactArgs(2),
		RunE: func(c *cobra.Command, args []string) error {
			p, err := nodePath(c.Context(), "/aplinfo")
			if err != nil {
				return err
			}
			return a.RunTask(c.Context(), "POST", p, map[string]any{"storage": args[0], "template": args[1]})
		},
	})
	return cmd
}
