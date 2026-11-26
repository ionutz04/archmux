// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"archmox.dev/archmox/internal/api"
)

// archmox vm ... (qm-like). Owned by WP-vm.

func init() { Register(vmCmd) }

func vmCmd(a *App) *cobra.Command {
	cmd := &cobra.Command{Use: "vm", Short: "manage virtual machines (qm-like)"}
	var node string
	cmd.PersistentFlags().StringVar(&node, "node", "", "node name (default: the answering node)")
	nodeOf := func(ctx context.Context) (string, error) {
		if node != "" {
			return node, nil
		}
		return a.LocalNode(ctx)
	}
	path := func(ctx context.Context, vmid, suffix string) (string, error) {
		n, err := nodeOf(ctx)
		if err != nil {
			return "", err
		}
		if vmid == "" {
			return "/nodes/" + n + "/qemu" + suffix, nil
		}
		return "/nodes/" + n + "/qemu/" + vmid + suffix, nil
	}

	cmd.AddCommand(&cobra.Command{
		Use: "list", Short: "list VMs of the node", Args: cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			p, err := path(c.Context(), "", "")
			if err != nil {
				return err
			}
			var out []api.VMStatus
			if err := a.Do(c.Context(), "GET", p, nil, &out); err != nil {
				return err
			}
			return a.Print(out, "vmid", "name", "status", "cpus", "maxmem", "lock")
		},
	})

	cmd.AddCommand(&cobra.Command{
		Use: "config <vmid>", Short: "show the config (add --current to hide pending values)", Args: cobra.ExactArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			q := ""
			if cur, _ := c.Flags().GetBool("current"); cur {
				q = "?current=true"
			}
			p, err := path(c.Context(), args[0], "/config"+q)
			if err != nil {
				return err
			}
			var out map[string]any
			if err := a.Do(c.Context(), "GET", p, nil, &out); err != nil {
				return err
			}
			return a.Print(out)
		},
	})
	cmd.Commands()[len(cmd.Commands())-1].Flags().Bool("current", false, "show the running configuration")

	cmd.AddCommand(&cobra.Command{
		Use: "status <vmid>", Short: "runtime status", Args: cobra.ExactArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			p, err := path(c.Context(), args[0], "/status/current")
			if err != nil {
				return err
			}
			var out api.VMStatus
			if err := a.Do(c.Context(), "GET", p, nil, &out); err != nil {
				return err
			}
			return a.Print(out)
		},
	})

	cmd.AddCommand(&cobra.Command{
		Use: "pending <vmid>", Short: "config changes waiting for a restart", Args: cobra.ExactArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			p, err := path(c.Context(), args[0], "/pending")
			if err != nil {
				return err
			}
			var out []api.PendingChange
			if err := a.Do(c.Context(), "GET", p, nil, &out); err != nil {
				return err
			}
			return a.Print(out, "key", "value", "pending", "delete")
		},
	})

	for _, action := range []string{"start", "stop", "shutdown", "reboot", "reset", "suspend", "resume"} {
		action := action
		pc := &cobra.Command{
			Use: action + " <vmid>", Short: action + " a VM", Args: cobra.ExactArgs(1),
			RunE: func(c *cobra.Command, args []string) error {
				p, err := path(c.Context(), args[0], "/status/"+action)
				if err != nil {
					return err
				}
				body := map[string]any{}
				if t, _ := c.Flags().GetInt("timeout"); t > 0 {
					body["timeout"] = t
				}
				if f, _ := c.Flags().GetBool("force-stop"); f {
					body["force_stop"] = true
				}
				return a.RunTask(c.Context(), "POST", p, body)
			},
		}
		if action == "shutdown" || action == "reboot" {
			pc.Flags().Int("timeout", 0, "seconds to wait for the guest")
		}
		if action == "shutdown" {
			pc.Flags().Bool("force-stop", false, "hard stop after the timeout")
		}
		cmd.AddCommand(pc)
	}

	create := &cobra.Command{
		Use:   "create [vmid]",
		Short: "create a VM from flags or a JSON file (vmid 0/omitted = next free)",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			body := map[string]any{}
			if f, _ := c.Flags().GetString("file"); f != "" {
				b, err := readBody(f)
				if err != nil {
					return err
				}
				if err := json.Unmarshal(b, &body); err != nil {
					return fmt.Errorf("%s: %w", f, err)
				}
			}
			if len(args) == 1 {
				v, err := strconv.Atoi(args[0])
				if err != nil {
					return usageError{fmt.Errorf("invalid vmid %q", args[0])}
				}
				body["vmid"] = v
			}
			if err := applyVMFlags(c, body); err != nil {
				return err
			}
			if s, _ := c.Flags().GetBool("start"); s {
				body["start"] = true
			}
			if imp, _ := c.Flags().GetString("import-from"); imp != "" {
				body["import_from"] = imp
			}
			p, err := path(c.Context(), "", "")
			if err != nil {
				return err
			}
			return a.RunTask(c.Context(), "POST", p, body)
		},
	}
	create.Flags().StringP("file", "f", "", "JSON file with the VMConfig (- for stdin)")
	create.Flags().Bool("start", false, "start after creation")
	create.Flags().String("import-from", "", "image (volid or absolute path) to import as the disk given as <storage>:0")
	addVMFlags(create)
	cmd.AddCommand(create)

	set := &cobra.Command{
		Use:   "set <vmid>",
		Short: "change the config (flags, --json or --file; --delete key[,key])",
		Args:  cobra.ExactArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			body := map[string]any{}
			if f, _ := c.Flags().GetString("file"); f != "" {
				b, err := readBody(f)
				if err != nil {
					return err
				}
				if err := json.Unmarshal(b, &body); err != nil {
					return fmt.Errorf("%s: %w", f, err)
				}
			}
			if js, _ := c.Flags().GetString("json"); js != "" {
				if err := json.Unmarshal([]byte(js), &body); err != nil {
					return usageError{fmt.Errorf("--json: %w", err)}
				}
			}
			if err := applyVMFlags(c, body); err != nil {
				return err
			}
			if del, _ := c.Flags().GetString("delete"); del != "" {
				body["delete"] = strings.Split(del, ",")
			}
			if rev, _ := c.Flags().GetString("revert"); rev != "" {
				body["revert"] = strings.Split(rev, ",")
			}
			p, err := path(c.Context(), args[0], "/config")
			if err != nil {
				return err
			}
			var out struct {
				Changed     bool     `json:"changed"`
				Digest      string   `json:"digest,omitempty"`
				AppliedLive []string `json:"applied_live,omitempty"`
				Pending     []string `json:"pending,omitempty"`
				UPID        api.UPID `json:"upid,omitempty"`
			}
			if err := a.Do(c.Context(), "PUT", p, body, &out); err != nil {
				return err
			}
			if out.UPID != "" {
				return a.FinishTask(c.Context(), out.UPID)
			}
			if a.Output == OutputTable {
				if !out.Changed {
					fmt.Fprintln(a.Out, "unchanged")
					return nil
				}
				if len(out.Pending) > 0 {
					fmt.Fprintf(a.Out, "pending (restart needed): %s\n", strings.Join(out.Pending, ", "))
				}
				if len(out.AppliedLive) > 0 {
					fmt.Fprintf(a.Out, "applied: %s\n", strings.Join(out.AppliedLive, ", "))
				}
				return nil
			}
			return a.Print(out)
		},
	}
	set.Flags().StringP("file", "f", "", "JSON file with the partial config (- for stdin)")
	set.Flags().String("json", "", "partial config as a JSON object")
	set.Flags().String("delete", "", "keys to delete, comma separated (disks.sata0, nets.net1, cloudinit)")
	set.Flags().String("revert", "", "pending keys to revert, comma separated")
	addVMFlags(set)
	cmd.AddCommand(set)

	destroy := &cobra.Command{
		Use: "destroy <vmid>", Short: "delete a VM and its disks", Args: cobra.ExactArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			q := "?destroy_unreferenced_disks=true"
			if keep, _ := c.Flags().GetBool("keep-disks"); keep {
				q = "?destroy_unreferenced_disks=false"
			}
			if kd, _ := c.Flags().GetBool("keep-domain"); kd {
				q += "&keep_domain=true"
			}
			p, err := path(c.Context(), args[0], q)
			if err != nil {
				return err
			}
			return a.RunTask(c.Context(), "DELETE", p, nil)
		},
	}
	destroy.Flags().Bool("keep-disks", false, "do not delete the volumes")
	destroy.Flags().Bool("keep-domain", false, "adopted guests: forget the VM but keep the libvirt domain")
	cmd.AddCommand(destroy)

	clone := &cobra.Command{
		Use: "clone <vmid> <newid>", Short: "clone a VM (full by default; --linked needs a template)", Args: cobra.ExactArgs(2),
		RunE: func(c *cobra.Command, args []string) error {
			newid, err := strconv.Atoi(args[1])
			if err != nil {
				return usageError{fmt.Errorf("invalid newid %q", args[1])}
			}
			body := map[string]any{"newid": newid}
			if n, _ := c.Flags().GetString("name"); n != "" {
				body["name"] = n
			}
			if s, _ := c.Flags().GetString("storage"); s != "" {
				body["storage"] = s
			}
			if l, _ := c.Flags().GetBool("linked"); l {
				body["full"] = false
			}
			p, err := path(c.Context(), args[0], "/clone")
			if err != nil {
				return err
			}
			return a.RunTask(c.Context(), "POST", p, body)
		},
	}
	clone.Flags().String("name", "", "name of the clone")
	clone.Flags().String("storage", "", "target storage")
	clone.Flags().Bool("linked", false, "linked clone")
	cmd.AddCommand(clone)

	cmd.AddCommand(&cobra.Command{
		Use: "template <vmid>", Short: "convert to a template", Args: cobra.ExactArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			p, err := path(c.Context(), args[0], "/template")
			if err != nil {
				return err
			}
			return a.RunTask(c.Context(), "POST", p, nil)
		},
	})

	cmd.AddCommand(&cobra.Command{
		Use: "resize <vmid> <disk> <size>", Short: "grow a disk (+10G or 64G)", Args: cobra.ExactArgs(3),
		RunE: func(c *cobra.Command, args []string) error {
			p, err := path(c.Context(), args[0], "/resize")
			if err != nil {
				return err
			}
			return a.RunTask(c.Context(), "POST", p, map[string]any{"disk": args[1], "size": args[2]})
		},
	})

	move := &cobra.Command{
		Use: "move-disk <vmid> <disk> <storage>", Short: "move a disk to another storage", Args: cobra.ExactArgs(3),
		RunE: func(c *cobra.Command, args []string) error {
			body := map[string]any{"disk": args[1], "storage": args[2]}
			if d, _ := c.Flags().GetBool("delete"); d {
				body["delete"] = true
			}
			if f, _ := c.Flags().GetString("format"); f != "" {
				body["format"] = f
			}
			p, err := path(c.Context(), args[0], "/move_disk")
			if err != nil {
				return err
			}
			return a.RunTask(c.Context(), "POST", p, body)
		},
	}
	move.Flags().Bool("delete", false, "delete the source volume afterwards")
	move.Flags().String("format", "", "target format")
	cmd.AddCommand(move)

	cmd.AddCommand(&cobra.Command{
		Use: "unlock <vmid>", Short: "clear a stale lock (root)", Args: cobra.ExactArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			p, err := path(c.Context(), args[0], "/unlock")
			if err != nil {
				return err
			}
			return a.Do(c.Context(), "POST", p, nil, nil)
		},
	})

	cmd.AddCommand(&cobra.Command{
		Use: "agent <vmid> <command>", Short: "run a guest agent command (ping, info, get-osinfo, network-get-interfaces, get-fsinfo, fstrim, ...)", Args: cobra.ExactArgs(2),
		RunE: func(c *cobra.Command, args []string) error {
			p, err := path(c.Context(), args[0], "/agent/"+args[1])
			if err != nil {
				return err
			}
			var out any
			if err := a.Do(c.Context(), "POST", p, nil, &out); err != nil {
				return err
			}
			return a.Print(out)
		},
	})

	monitor := &cobra.Command{
		Use: "monitor <vmid> <command...>", Short: "read-only QMP query or HMP \"info ...\" (root)", Args: cobra.MinimumNArgs(2),
		RunE: func(c *cobra.Command, args []string) error {
			p, err := path(c.Context(), args[0], "/monitor")
			if err != nil {
				return err
			}
			body := map[string]any{"command": strings.Join(args[1:], " ")}
			if strings.HasPrefix(args[1], "info") {
				body["hmp"] = true
			}
			var out any
			if err := a.Do(c.Context(), "POST", p, body, &out); err != nil {
				return err
			}
			if m, ok := out.(map[string]any); ok && len(m) == 1 && m["output"] != nil && a.Output == OutputTable {
				fmt.Fprint(a.Out, m["output"])
				return nil
			}
			return a.Print(out)
		},
	}
	cmd.AddCommand(monitor)

	// snapshots
	snap := &cobra.Command{Use: "snapshot", Short: "manage snapshots"}
	snap.AddCommand(&cobra.Command{
		Use: "list <vmid>", Args: cobra.ExactArgs(1), Short: "list snapshots",
		RunE: func(c *cobra.Command, args []string) error {
			p, err := path(c.Context(), args[0], "/snapshot")
			if err != nil {
				return err
			}
			var out []api.Snapshot
			if err := a.Do(c.Context(), "GET", p, nil, &out); err != nil {
				return err
			}
			return a.Print(out, "name", "parent", "snaptime", "vmstate", "description")
		},
	})
	sc := &cobra.Command{
		Use: "create <vmid> <name>", Args: cobra.ExactArgs(2), Short: "create a snapshot",
		RunE: func(c *cobra.Command, args []string) error {
			body := map[string]any{"name": args[1]}
			if d, _ := c.Flags().GetString("description"); d != "" {
				body["description"] = d
			}
			if v, _ := c.Flags().GetBool("vmstate"); v {
				body["vmstate"] = true
			}
			p, err := path(c.Context(), args[0], "/snapshot")
			if err != nil {
				return err
			}
			return a.RunTask(c.Context(), "POST", p, body)
		},
	}
	sc.Flags().String("description", "", "description")
	sc.Flags().Bool("vmstate", false, "include the RAM state")
	snap.AddCommand(sc)
	snap.AddCommand(&cobra.Command{
		Use: "delete <vmid> <name>", Args: cobra.ExactArgs(2), Short: "delete a snapshot",
		RunE: func(c *cobra.Command, args []string) error {
			p, err := path(c.Context(), args[0], "/snapshot/"+args[1])
			if err != nil {
				return err
			}
			return a.RunTask(c.Context(), "DELETE", p, nil)
		},
	})
	rb := &cobra.Command{
		Use: "rollback <vmid> <name>", Args: cobra.ExactArgs(2), Short: "roll back to a snapshot",
		RunE: func(c *cobra.Command, args []string) error {
			body := map[string]any{}
			if s, _ := c.Flags().GetBool("start"); s {
				body["start"] = true
			}
			p, err := path(c.Context(), args[0], "/snapshot/"+args[1]+"/rollback")
			if err != nil {
				return err
			}
			return a.RunTask(c.Context(), "POST", p, body)
		},
	}
	rb.Flags().Bool("start", false, "start the VM after the rollback")
	snap.AddCommand(rb)
	cmd.AddCommand(snap)

	ci := &cobra.Command{Use: "cloudinit", Short: "cloud-init helpers"}
	ci.AddCommand(&cobra.Command{
		Use: "update <vmid>", Args: cobra.ExactArgs(1), Short: "regenerate the NoCloud ISO",
		RunE: func(c *cobra.Command, args []string) error {
			p, err := path(c.Context(), args[0], "/cloudinit")
			if err != nil {
				return err
			}
			return a.RunTask(c.Context(), "PUT", p, nil)
		},
	})
	ci.AddCommand(&cobra.Command{
		Use: "dump <vmid> <user|network|meta>", Args: cobra.ExactArgs(2), Short: "print the generated cloud-init data",
		RunE: func(c *cobra.Command, args []string) error {
			p, err := path(c.Context(), args[0], "/cloudinit/dump?type="+args[1])
			if err != nil {
				return err
			}
			txt, err := getText(c.Context(), a, p)
			if err != nil {
				return err
			}
			fmt.Fprint(a.Out, txt)
			return nil
		},
	})
	cmd.AddCommand(ci)

	cmd.AddCommand(&cobra.Command{
		Use: "vncproxy <vmid>", Short: "request a one-time VNC ticket", Args: cobra.ExactArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			p, err := path(c.Context(), args[0], "/vncproxy")
			if err != nil {
				return err
			}
			var out map[string]any
			if err := a.Do(c.Context(), "POST", p, nil, &out); err != nil {
				return err
			}
			return a.Print(out)
		},
	})
	return cmd
}

// addVMFlags registers the common config flags of create/set.
func addVMFlags(c *cobra.Command) {
	f := c.Flags()
	f.String("name", "", "VM name")
	f.String("description", "", "description")
	f.Int("memory", 0, "memory in MiB")
	f.Int("balloon", -1, "minimum memory in MiB (balloon)")
	f.Int("cores", 0, "cores per socket")
	f.Int("sockets", 0, "sockets")
	f.String("cpu", "", "CPU type (host, x86-64-v3, ...)")
	f.String("machine", "", "machine type (q35, i440fx, pc-q35-11.1)")
	f.String("bios", "", "seabios or ovmf")
	f.String("ostype", "", "l26, win10, win11, other")
	f.StringArray("disk", nil, "disk as slot=volume[,key=value...] e.g. virtio0=local:32,discard=1 or ide2=local:iso/x.iso,media=cdrom")
	f.StringArray("net", nil, "NIC as slot=network[,key=value...] e.g. net0=default,model=virtio,mac=...")
	f.String("boot", "", "boot order, comma separated slots (virtio0,net0)")
	f.String("onboot", "", "start at boot: true|false")
	f.String("agent", "", "guest agent: true|false")
	f.String("display", "", "std, virtio, qxl, serial0, none")
	f.String("ciuser", "", "cloud-init user")
	f.String("cipassword", "", "cloud-init password")
	f.String("sshkeys", "", "file with cloud-init SSH public keys")
	f.StringArray("ipconfig", nil, "cloud-init IP as slot=ip=10.0.0.5/24,gw=10.0.0.1 or slot=ip=dhcp")
	f.String("nameserver", "", "cloud-init nameserver(s)")
	f.String("searchdomain", "", "cloud-init search domain")
	f.String("tags", "", "tags, semicolon separated")
	f.String("protection", "", "protection: true|false")
}

func applyVMFlags(c *cobra.Command, body map[string]any) error {
	f := c.Flags()
	sub := func(name string) map[string]any {
		if m, ok := body[name].(map[string]any); ok {
			return m
		}
		m := map[string]any{}
		body[name] = m
		return m
	}
	strFlag := func(flag, key string) {
		if f.Changed(flag) {
			v, _ := f.GetString(flag)
			body[key] = v
		}
	}
	strFlag("name", "name")
	strFlag("description", "description")
	strFlag("machine", "machine")
	strFlag("bios", "bios")
	strFlag("ostype", "ostype")
	if f.Changed("memory") {
		v, _ := f.GetInt("memory")
		sub("memory")["size"] = v
	}
	if f.Changed("balloon") {
		v, _ := f.GetInt("balloon")
		sub("memory")["balloon"] = v
	}
	if f.Changed("cores") {
		v, _ := f.GetInt("cores")
		sub("cpu")["cores"] = v
	}
	if f.Changed("sockets") {
		v, _ := f.GetInt("sockets")
		sub("cpu")["sockets"] = v
	}
	if f.Changed("cpu") {
		v, _ := f.GetString("cpu")
		sub("cpu")["type"] = v
	}
	if f.Changed("display") {
		v, _ := f.GetString("display")
		sub("display")["type"] = v
	}
	boolFlag := func(flag string, set func(bool)) error {
		if !f.Changed(flag) {
			return nil
		}
		v, _ := f.GetString(flag)
		b, err := strconv.ParseBool(v)
		if err != nil {
			return usageError{fmt.Errorf("--%s: %w", flag, err)}
		}
		set(b)
		return nil
	}
	if err := boolFlag("onboot", func(b bool) { sub("boot")["onboot"] = b }); err != nil {
		return err
	}
	if err := boolFlag("agent", func(b bool) { sub("agent")["enabled"] = b }); err != nil {
		return err
	}
	if err := boolFlag("protection", func(b bool) { body["protection"] = b }); err != nil {
		return err
	}
	if f.Changed("boot") {
		v, _ := f.GetString("boot")
		sub("boot")["order"] = splitListSep(v, ",")
	}
	if f.Changed("tags") {
		v, _ := f.GetString("tags")
		body["tags"] = splitListSep(v, ";")
	}
	disks, _ := f.GetStringArray("disk")
	for _, d := range disks {
		slot, spec, err := parseSlotSpec(d, "volume", map[string]string{"discard": "bool", "ssd": "bool", "iothread": "bool", "readonly": "bool", "backup": "bool", "media": "", "cache": "", "format": "", "aio": "", "serial": ""})
		if err != nil {
			return err
		}
		sub("disks")[slot] = spec
	}
	nets, _ := f.GetStringArray("net")
	for _, n := range nets {
		slot, spec, err := parseSlotSpec(n, "network", map[string]string{"model": "", "mac": "", "tag": "int", "mtu": "int", "queues": "int", "rate": "float", "link_down": "bool", "firewall": "bool"})
		if err != nil {
			return err
		}
		if _, ok := spec["model"]; !ok {
			spec["model"] = "virtio"
		}
		sub("nets")[slot] = spec
	}
	ciTouched := false
	ci := func() map[string]any { ciTouched = true; return sub("cloudinit") }
	if f.Changed("ciuser") {
		v, _ := f.GetString("ciuser")
		ci()["user"] = v
	}
	if f.Changed("cipassword") {
		v, _ := f.GetString("cipassword")
		ci()["password"] = v
	}
	if f.Changed("nameserver") {
		v, _ := f.GetString("nameserver")
		ci()["nameserver"] = v
	}
	if f.Changed("searchdomain") {
		v, _ := f.GetString("searchdomain")
		ci()["searchdomain"] = v
	}
	if f.Changed("sshkeys") {
		p, _ := f.GetString("sshkeys")
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		var keys []string
		for _, l := range strings.Split(string(b), "\n") {
			if l = strings.TrimSpace(l); l != "" && !strings.HasPrefix(l, "#") {
				keys = append(keys, l)
			}
		}
		ci()["sshkeys"] = keys
	}
	ips, _ := f.GetStringArray("ipconfig")
	for _, s := range ips {
		slot, spec, err := parseSlotSpec(s, "ip", map[string]string{"ip": "", "gw": "", "ip6": "", "gw6": ""})
		if err != nil {
			return err
		}
		m := ci()
		ipc, _ := m["ipconfig"].(map[string]any)
		if ipc == nil {
			ipc = map[string]any{}
			m["ipconfig"] = ipc
		}
		ipc[slot] = spec
	}
	_ = ciTouched
	return nil
}

// getText fetches a text/plain endpoint with the App's credentials.
func getText(ctx context.Context, a *App, path string) (string, error) {
	base := "http://archmoxd"
	tr := &http.Transport{}
	if a.URL != "" {
		base = strings.TrimRight(a.URL, "/")
	} else {
		tr.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", a.Socket)
		}
	}
	req, err := http.NewRequestWithContext(ctx, "GET", base+"/api/v1"+path, nil)
	if err != nil {
		return "", err
	}
	if a.Token != "" {
		req.Header.Set("Authorization", "ArchmoxAPIToken="+a.Token)
	}
	resp, err := (&http.Client{Transport: tr}).Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}
	if resp.StatusCode >= 400 {
		var e api.Error
		if json.Unmarshal(b, &e) == nil && e.Code != "" {
			return "", &e
		}
		return "", fmt.Errorf("GET %s: %s: %s", path, resp.Status, strings.TrimSpace(string(b)))
	}
	return string(b), nil
}

func splitListSep(s, sep string) []string {
	var out []string
	for _, p := range strings.Split(s, sep) {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// parseSlotSpec parses "slot=value,key=value,..." into a JSON object.
// The first (bare) value goes to firstKey; types declares conversions.
func parseSlotSpec(s, firstKey string, types map[string]string) (string, map[string]any, error) {
	slot, rest, ok := strings.Cut(s, "=")
	if !ok || slot == "" {
		return "", nil, usageError{fmt.Errorf("expected slot=value[,key=value], got %q", s)}
	}
	spec := map[string]any{}
	for i, part := range strings.Split(rest, ",") {
		k, v, hasKey := strings.Cut(part, "=")
		if i == 0 && !hasKey {
			spec[firstKey] = part
			continue
		}
		if i == 0 && hasKey && k == firstKey {
			spec[firstKey] = v
			continue
		}
		if !hasKey {
			return "", nil, usageError{fmt.Errorf("%s: expected key=value, got %q", slot, part)}
		}
		t, known := types[k]
		if !known {
			return "", nil, usageError{fmt.Errorf("%s: unknown option %q", slot, k)}
		}
		switch t {
		case "bool":
			b, err := strconv.ParseBool(v)
			if err != nil {
				return "", nil, usageError{fmt.Errorf("%s.%s: %w", slot, k, err)}
			}
			spec[k] = b
		case "int":
			n, err := strconv.Atoi(v)
			if err != nil {
				return "", nil, usageError{fmt.Errorf("%s.%s: %w", slot, k, err)}
			}
			spec[k] = n
		case "float":
			n, err := strconv.ParseFloat(v, 64)
			if err != nil {
				return "", nil, usageError{fmt.Errorf("%s.%s: %w", slot, k, err)}
			}
			spec[k] = n
		default:
			spec[k] = v
		}
	}
	if _, ok := spec[firstKey]; !ok {
		return "", nil, usageError{fmt.Errorf("%s: %s is required", slot, firstKey)}
	}
	return slot, spec, nil
}
