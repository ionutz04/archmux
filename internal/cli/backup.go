// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package cli

// `archmox backup ...` (vzdump-like) and `archmox restore ...`. Owned by WP-backup.

import (
	"context"
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"archmox.dev/archmox/internal/api"
)

func init() {
	Register(backupCmd)
	Register(restoreCmd)
}

func parseVMIDList(args []string) ([]api.VMID, error) {
	var out []api.VMID
	for _, a := range args {
		for _, s := range splitList(a) {
			v, err := api.ParseVMID(s)
			if err != nil {
				return nil, err
			}
			out = append(out, v)
		}
	}
	return out, nil
}

// retentionFlags are --keep-last ... --keep-yearly.
type retentionFlags struct{ last, hourly, daily, weekly, monthly, yearly int }

func (r *retentionFlags) add(cmd *cobra.Command) {
	fl := cmd.Flags()
	fl.IntVar(&r.last, "keep-last", 0, "keep the newest N backups")
	fl.IntVar(&r.hourly, "keep-hourly", 0, "keep the newest backup of the last N hours")
	fl.IntVar(&r.daily, "keep-daily", 0, "keep the newest backup of the last N days")
	fl.IntVar(&r.weekly, "keep-weekly", 0, "keep the newest backup of the last N weeks")
	fl.IntVar(&r.monthly, "keep-monthly", 0, "keep the newest backup of the last N months")
	fl.IntVar(&r.yearly, "keep-yearly", 0, "keep the newest backup of the last N years")
}

func (r *retentionFlags) settings() api.PruneSettings {
	return api.PruneSettings{KeepLast: r.last, KeepHourly: r.hourly, KeepDaily: r.daily, KeepWeekly: r.weekly, KeepMonthly: r.monthly, KeepYearly: r.yearly}
}

func (r *retentionFlags) changed(cmd *cobra.Command) bool {
	for _, f := range []string{"keep-last", "keep-hourly", "keep-daily", "keep-weekly", "keep-monthly", "keep-yearly"} {
		if cmd.Flags().Changed(f) {
			return true
		}
	}
	return false
}

func backupCmd(a *App) *cobra.Command {
	cmd := &cobra.Command{Use: "backup", Aliases: []string{"vzdump"}, Short: "back up guests, list and prune backups, manage backup jobs"}
	var node string
	cmd.PersistentFlags().StringVar(&node, "node", "", "node name (default: the answering node)")
	nodeOf := func(ctx context.Context) (string, error) {
		if node != "" {
			return node, nil
		}
		return a.LocalNode(ctx)
	}

	// archmox backup now 9001 9002 --storage local
	var req api.BackupRequest
	now := &cobra.Command{
		Use: "now <vmid>...", Short: "back up guests now (one task)", Args: cobra.MinimumNArgs(1),
		Example: "  archmox backup now 100 --storage local --mode snapshot\n  archmox backup now 100,101 --storage nfs --notes 'before upgrade' --protected",
		RunE: func(c *cobra.Command, args []string) error {
			ids, err := parseVMIDList(args)
			if err != nil {
				return err
			}
			n, err := nodeOf(c.Context())
			if err != nil {
				return err
			}
			r := req
			r.VMIDs = ids
			return a.RunTask(c.Context(), "POST", "/nodes/"+n+"/vzdump", r)
		},
	}
	now.Flags().StringVar(&req.Storage, "storage", "", "backup storage (content backup)")
	now.Flags().StringVar(&req.Mode, "mode", "snapshot", "snapshot (live, no downtime), suspend or stop")
	now.Flags().StringVar(&req.Compress, "compress", "zstd", "zstd, gzip, lzo or none")
	now.Flags().StringVar(&req.Notes, "notes", "", "notes of the archive ({{guestname}} {{vmid}} {{node}} are expanded)")
	now.Flags().BoolVar(&req.Protect, "protected", false, "protect the archive from prune and delete")
	_ = now.MarkFlagRequired("storage")
	cmd.AddCommand(now)

	// archmox backup list [--storage s] [vmid]
	var listStorage string
	list := &cobra.Command{
		Use: "list [vmid]", Aliases: []string{"ls"}, Short: "list backup archives on the node's backup storages", Args: cobra.MaximumNArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			n, err := nodeOf(c.Context())
			if err != nil {
				return err
			}
			q := url.Values{"content": {"backup"}}
			if len(args) == 1 {
				q.Set("vmid", args[0])
			}
			storages := splitList(listStorage)
			if len(storages) == 0 {
				var sts []api.StorageStatus
				if err := a.Do(c.Context(), "GET", "/nodes/"+n+"/storage?content=backup", nil, &sts); err != nil {
					return err
				}
				for _, s := range sts {
					storages = append(storages, s.Storage)
				}
			}
			out := []api.Volume{}
			for _, s := range storages {
				var vols []api.Volume
				if err := a.Do(c.Context(), "GET", "/nodes/"+n+"/storage/"+s+"/content?"+q.Encode(), nil, &vols); err != nil {
					return err
				}
				out = append(out, vols...)
			}
			return a.Print(out, "volid", "vmid", "size", "ctime", "protected", "notes")
		},
	}
	list.Flags().StringVar(&listStorage, "storage", "", "comma-separated storages (default: all with content backup)")
	cmd.AddCommand(list)

	// archmox backup info <volid>: protected/notes changes go through storage.
	cmd.AddCommand(&cobra.Command{
		Use: "protect <volid> on|off", Short: "set or clear the protection of an archive", Args: cobra.ExactArgs(2),
		RunE: func(c *cobra.Command, args []string) error {
			n, err := nodeOf(c.Context())
			if err != nil {
				return err
			}
			st, err := splitVolID(args[0])
			if err != nil {
				return err
			}
			on := args[1] == "on" || args[1] == "1" || args[1] == "true"
			var out api.Updated
			if err := a.Do(c.Context(), "PUT", "/nodes/"+n+"/storage/"+st+"/content/"+url.PathEscape(args[0]), map[string]any{"protected": on}, &out); err != nil {
				return err
			}
			return a.Print(out)
		},
	})

	// archmox backup prune <storage> --keep-daily 7 [--vmid 100] [--dry-run]
	var rf retentionFlags
	var pruneVMID int
	var dry bool
	prune := &cobra.Command{
		Use: "prune <storage>", Short: "remove backups outside the retention (dry run lists keep/remove)", Args: cobra.ExactArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			n, err := nodeOf(c.Context())
			if err != nil {
				return err
			}
			body := map[string]any{"dry_run": dry}
			s := rf.settings()
			for k, v := range map[string]int{"keep_last": s.KeepLast, "keep_hourly": s.KeepHourly, "keep_daily": s.KeepDaily, "keep_weekly": s.KeepWeekly, "keep_monthly": s.KeepMonthly, "keep_yearly": s.KeepYearly} {
				if v > 0 {
					body[k] = v
				}
			}
			if pruneVMID > 0 {
				body["vmid"] = pruneVMID
			}
			if !rf.changed(c) {
				return fmt.Errorf("set at least one --keep-* option (without one every backup is kept)")
			}
			path := "/nodes/" + n + "/storage/" + args[0] + "/prunebackups"
			if dry {
				var out []map[string]any
				if err := a.Do(c.Context(), "POST", path, body, &out); err != nil {
					return err
				}
				return a.Print(out, "volid", "mark")
			}
			return a.RunTask(c.Context(), "POST", path, body)
		},
	}
	rf.add(prune)
	prune.Flags().IntVar(&pruneVMID, "vmid", 0, "only this guest's backups")
	prune.Flags().BoolVar(&dry, "dry-run", false, "only show what would be kept and removed")
	cmd.AddCommand(prune)

	cmd.AddCommand(backupJobCmd(a))
	return cmd
}

func backupJobCmd(a *App) *cobra.Command {
	cmd := &cobra.Command{Use: "job", Short: "scheduled backup jobs (cluster-wide)"}
	cmd.AddCommand(&cobra.Command{
		Use: "list", Aliases: []string{"ls"}, Short: "list backup jobs", Args: cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			var out []api.BackupJob
			if err := a.Do(c.Context(), "GET", "/cluster/backup", nil, &out); err != nil {
				return err
			}
			return a.Print(out, "id", "enabled", "schedule", "storage", "mode", "next_run", "last_run", "last_status")
		},
	})
	cmd.AddCommand(&cobra.Command{
		Use: "get <id>", Short: "show a backup job", Args: cobra.ExactArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			var out api.BackupJob
			if err := a.Do(c.Context(), "GET", "/cluster/backup/"+url.PathEscape(args[0]), nil, &out); err != nil {
				return err
			}
			return a.Print(out)
		},
	})

	type jobFlags struct {
		schedule, storage, node, vmids, exclude, mode, compress, notes string
		all, disabled, protected, repeatMissed                         bool
		rf                                                             retentionFlags
	}
	addFlags := func(cmd *cobra.Command, f *jobFlags) {
		fl := cmd.Flags()
		fl.StringVar(&f.schedule, "schedule", "", `systemd calendar spec, e.g. "daily", "Mon..Fri 02:00", "*-*-* 03:30"`)
		fl.StringVar(&f.storage, "storage", "", "backup storage")
		fl.StringVar(&f.node, "node-filter", "", "run only on this node (default: every node, for its own guests)")
		fl.StringVar(&f.vmids, "vmids", "", "comma-separated guests")
		fl.BoolVar(&f.all, "all", false, "all guests (of each node)")
		fl.StringVar(&f.exclude, "exclude", "", "comma-separated guests to skip with --all")
		fl.StringVar(&f.mode, "mode", "", "snapshot, suspend or stop (default snapshot)")
		fl.StringVar(&f.compress, "compress", "", "zstd, gzip, lzo or none (default zstd)")
		fl.StringVar(&f.notes, "notes", "", "notes template ({{guestname}} {{vmid}} {{node}})")
		fl.BoolVar(&f.disabled, "disabled", false, "create the job disabled")
		fl.BoolVar(&f.protected, "protected", false, "protect the archives the job writes")
		fl.BoolVar(&f.repeatMissed, "repeat-missed", false, "run once after the daemon was down over a scheduled time")
		f.rf.add(cmd)
	}
	body := func(cmd *cobra.Command, f *jobFlags) (map[string]any, error) {
		b := map[string]any{}
		set := func(flag, key string, v any) {
			if cmd.Flags().Changed(flag) {
				b[key] = v
			}
		}
		set("schedule", "schedule", f.schedule)
		set("storage", "storage", f.storage)
		set("node-filter", "node", f.node)
		set("all", "all", f.all)
		set("mode", "mode", f.mode)
		set("compress", "compress", f.compress)
		set("notes", "notes_template", f.notes)
		set("protected", "protected", f.protected)
		set("repeat-missed", "repeat_missed", f.repeatMissed)
		if cmd.Flags().Changed("disabled") {
			b["enabled"] = !f.disabled
		}
		for flag, key := range map[string]string{"vmids": "vmids", "exclude": "exclude"} {
			if cmd.Flags().Changed(flag) {
				v := []int{}
				for _, s := range splitList(map[string]string{"vmids": f.vmids, "exclude": f.exclude}[flag]) {
					n, err := strconv.Atoi(s)
					if err != nil {
						return nil, fmt.Errorf("--%s: %q is not a VMID", flag, s)
					}
					v = append(v, n)
				}
				b[key] = v
			}
		}
		if f.rf.changed(cmd) {
			s := f.rf.settings()
			b["retention"] = s
		}
		return b, nil
	}

	var cf jobFlags
	create := &cobra.Command{
		Use: "create <id>", Short: "create a backup job", Args: cobra.ExactArgs(1),
		Example: `  archmox backup job create nightly --schedule "*-*-* 02:00" --storage local --all --keep-daily 7 --keep-weekly 4`,
		RunE: func(c *cobra.Command, args []string) error {
			b, err := body(c, &cf)
			if err != nil {
				return err
			}
			b["id"] = args[0]
			if _, ok := b["enabled"]; !ok {
				b["enabled"] = true
			}
			var out api.BackupJob
			if err := a.Do(c.Context(), "POST", "/cluster/backup", b, &out); err != nil {
				return err
			}
			return a.Print(out)
		},
	}
	addFlags(create, &cf)
	cmd.AddCommand(create)

	var uf jobFlags
	update := &cobra.Command{
		Use: "set <id>", Aliases: []string{"update"}, Short: "change a backup job (only the given flags)", Args: cobra.ExactArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			b, err := body(c, &uf)
			if err != nil {
				return err
			}
			if len(b) == 0 {
				return fmt.Errorf("nothing to change")
			}
			var out api.Updated
			if err := a.Do(c.Context(), "PUT", "/cluster/backup/"+url.PathEscape(args[0]), b, &out); err != nil {
				return err
			}
			return a.Print(out)
		},
	}
	addFlags(update, &uf)
	cmd.AddCommand(update)

	cmd.AddCommand(&cobra.Command{
		Use: "delete <id>", Aliases: []string{"rm"}, Short: "delete a backup job (archives are kept)", Args: cobra.ExactArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			return a.Do(c.Context(), "DELETE", "/cluster/backup/"+url.PathEscape(args[0]), nil, nil)
		},
	})
	cmd.AddCommand(&cobra.Command{
		Use: "run <id>", Short: "run a backup job now on the answering node", Args: cobra.ExactArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			return a.RunTask(c.Context(), "POST", "/cluster/backup/"+url.PathEscape(args[0])+"/run", nil)
		},
	})
	return cmd
}

func restoreCmd(a *App) *cobra.Command {
	var req api.RestoreRequest
	var node, storageMap string
	cmd := &cobra.Command{
		Use: "restore <archive volid> <vmid>", Aliases: []string{"qmrestore", "pct-restore"}, Short: "restore a backup archive to a new or (with --force) the same VMID",
		Example: "  archmox restore local:backup/vzdump-qemu-100-2026_11_26-02_00_00.tar.zst 120 --storage local --unique\n" +
			"  archmox restore nfs:backup/vzdump-lxc-101-2026_11_26-02_00_00.tar.zst 101 --force --storage-map local=fast",
		Args: cobra.ExactArgs(2),
		RunE: func(c *cobra.Command, args []string) error {
			vmid, err := api.ParseVMID(args[1])
			if err != nil {
				return err
			}
			r := req
			r.Archive, r.VMID = args[0], vmid
			if storageMap != "" {
				r.StorageMap = map[string]string{}
				for _, kv := range splitList(storageMap) {
					k, v, ok := strings.Cut(kv, "=")
					if !ok || k == "" || v == "" {
						return fmt.Errorf("--storage-map: %q is not source=target", kv)
					}
					r.StorageMap[k] = v
				}
			}
			n := node
			if n == "" {
				if n, err = a.LocalNode(c.Context()); err != nil {
					return err
				}
			}
			return a.RunTask(c.Context(), "POST", "/nodes/"+n+"/restore", r)
		},
	}
	fl := cmd.Flags()
	fl.StringVar(&node, "node", "", "node name (default: the answering node)")
	fl.StringVar(&req.Storage, "storage", "", "target storage for all disks/volumes (default: the original storages)")
	fl.StringVar(&storageMap, "storage-map", "", "per-storage targets: src=dst[,src2=dst2]")
	fl.StringVar(&req.Name, "name", "", "new VM name / CT hostname")
	fl.BoolVar(&req.Unique, "unique", false, "regenerate MAC addresses")
	fl.BoolVar(&req.Force, "force", false, "overwrite an existing (stopped) guest with this VMID")
	fl.BoolVar(&req.Start, "start", false, "start the guest after the restore")
	return cmd
}
