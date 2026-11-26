# Backups, jobs and health checks

Sources: `docs/ARCHITECTURE.md` section 14.1, `internal/cli/backup.go`, `internal/cli/cluster.go`.

## Backups

- Archives are `vzdump-<qemu|lxc>-<vmid>-<YYYY_MM_DD-HH_MM_SS>.tar[.zst|.gz|.lzo]` in `dump/` of a storage whose content includes `backup` (`local` has it by default). Volid `<storage>:backup/<file>`. Restorable by hand with `zstd -dc | tar x`, `qemu-img convert`.
- A backup storage must exist before anything is scheduled: `archmox storage list`; add one with `archmox storage add dir <name> --path ... --content backup` (check `archmox storage add --help`) or an `archmox_storage` task. A backup on the same disk as the guest is not a backup: say so to the user and suggest NFS or another disk.
- Modes: `snapshot` (VM: libvirt push-mode backup on the running domain, no downtime; guest-agent fs-freeze/thaw when the agent is enabled; CT: freezes the container while archiving), `suspend`, `stop` (clean shutdown, copy, start again). Stopped VMs are copied offline.

```sh
sudo archmox backup now 100 --storage local --mode snapshot --notes 'before upgrade' --protected
sudo archmox backup list [vmid]
sudo archmox backup protect <volid> on|off
sudo archmox backup prune local --keep-daily 7 --keep-weekly 4 --dry-run      # dry-run first; at least one --keep-* is required
sudo archmox restore <archive volid> <new vmid> --storage local --unique      # to a free VMID; --force replaces a stopped guest of the same type
```

Never back up, restore over or prune an adopted VM without the user's approval; a restore with `--force` overwrites a guest.

## Backup jobs (cluster-wide, scheduled by archmoxd)

```sh
sudo archmox backup job create nightly --schedule "*-*-* 02:00" --storage local --all --keep-daily 7 --keep-weekly 4 [--exclude 100] [--mode snapshot] [--compress zstd] [--repeat-missed] [--node-filter <node>]
sudo archmox backup job list
sudo archmox backup job get nightly
sudo archmox backup job set nightly --keep-daily 14
sudo archmox backup job run nightly           # runs now on the answering node (a real backup: ask first)
sudo archmox backup job delete nightly        # archives are kept
```

`--schedule` is systemd calendar syntax (`daily`, `Mon..Fri 02:00`, `*-*-* 03:30`). Without `--node-filter` each node backs up its own guests. Retention uses Proxmox Backup Server semantics (`--keep-last/hourly/daily/weekly/monthly/yearly`; protected archives never count) and runs after each guest. `--repeat-missed` runs once after the daemon was down over a scheduled time. Exclude adopted guests unless the user wants them backed up. Notifications (`sendmail`, `webhook`, `gotify`) are configured under `/cluster/notifications` (UI or `archmox api`). Verify a job: `job list` shows it enabled, `archmox task list` after the schedule shows the `vzdump` task, `backup list` shows the archive.

Declarative alternative: `backup_jobs` in an ApplyRequest (`archmox-ansible` skill, `archmox_apply`).

## Health checks

| Check | Command | Healthy |
|---|---|---|
| Everything, read-only | `scripts/verify.sh [--baseline DIR]` | exit 0, no FAIL |
| Version | `archmox version` | CLI, daemon and package agree |
| Units | `systemctl is-active archmoxd archmox-proxy archmox-serve` | `active` (serve only if published) |
| Cluster | `archmox cluster status` | `quorate: true`, all nodes online, one leader |
| Config | `sudo archmoxd check` | `config OK`, exit 0; prerequisite lines show what is missing (lxc, lvm2, ...) |
| Config perms | `stat -c '%U:%G %a' /etc/archmox/archmox.yaml` (root) | `root:archmox 640` |
| Serve | `tailscale serve status` | `https:<port> -> unix:/run/archmox/proxy/proxy.sock` |
| API through the tailnet | `curl -s https://<node>.<tailnet>.ts.net:8006/api/v1/version` | JSON with version and node |
| Identity | `.../api/v1/access/me` | your login, method `tailscale` |
| Journal | `journalctl -u archmoxd -u archmox-proxy -p err --since -1h` | empty; every state-changing request is logged with principal, method, path, status and upid |
| Tasks | `archmox task list`, `archmox task log <upid>` | recent tasks `OK` |
| Sandbox | `sudo systemd-analyze security archmox-proxy \| tail -1` | exposure <= 2.0 |
| Guests | `virsh -c qemu:///system list --all`; `archmox vm list` | states as expected |
| Node services | `archmox node service <unit> start\|stop\|restart\|reload` is allow-listed | do not use it to bounce libvirt or archmox-guests |

Events are streamed on `GET /api/v1/events` (SSE); the UI uses it. Statistics (`rrddata`) survive daemon restarts.
