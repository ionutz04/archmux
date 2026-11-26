# Troubleshooting by symptom

Start with `scripts/verify.sh` (read-only): its FAIL lines point at the right row. Diagnose with read-only commands; any fix that needs root, ufw, Tailscale or Docker changes goes through the approval flow in `references/safety.md`.

| Symptom | Cause | Check | Fix |
|---|---|---|---|
| `archmox ...` prints `cannot reach archmoxd on /run/archmox/archmoxd.sock (is it running, and are you root or in group archmox?)` | daemon down, or user not root/`archmox` | `systemctl is-active archmoxd`; `id` | start it (`sudo systemctl enable --now archmoxd`), or `sudo usermod -aG archmox <user>` and log in again. The group still needs an ACL (`references/tailscale-and-access.md`). |
| `archmox-proxy` fails at start or the UI gives 502 / empty reply; journal says permission denied reading `/etc/archmox/archmox.yaml` | config is `root:root`, proxy runs as user `archmox` | `sudo stat -c '%U:%G %a' /etc/archmox/archmox.yaml` | must be **root:archmox 0640**: `sudo systemd-tmpfiles --create` (or `chown root:archmox`, `chmod 0640`), then `sudo systemctl restart archmox-proxy`. Ansible writes the right owner. |
| `archmoxd check` fails: unknown key | config schema is strict (`KnownFields`) | the error names the key | fix the key; see `/usr/share/archmox/archmox.yaml.example` |
| UI shows 403 and a "how to map the user" page | tailnet login not in `auth.tailscale.users`, `autocreate: false` | `/api/v1/access/me`; the login in `tailscale status` | add the mapping, `archmoxd check`, `sudo systemctl reload archmoxd` (user's decision which role) |
| `/access/me` 401/403 from a tagged device or CI | tagged devices carry no Tailscale identity | `tailscale status --json` shows `Tags` | use a user-owned device, an API token, or a PAM ticket |
| Reads work but POST/PUT/DELETE or console/shell WebSocket give **403 `cross-origin request refused (Origin ...)`** | the browser's `Origin` is not the serve origin. serve rewrites `Host` to `localhost`; the proxy takes the origin from `X-Forwarded-Host`/`-Proto`. Wrong URL, a bare IP, another alias, or an extra reverse proxy | the browser address bar vs `tailscale serve status`; any `Origin` header sent by a script | use exactly `https://<node>.<tailnet>.ts.net:<serve port>`; do not front it with another proxy; non-browser scripts omit `Origin` and send `X-Requested-With: archmox` on unsafe methods |
| Node shell refused: "the host shell needs a PAM user (log in with the pam realm)" | Tailscale and token principals have no unix account | who you are: `/access/me` | log in with realm `pam` as `<unix user>@pam` (needs an ACL with `Sys.Console`); not a Tailscale problem |
| `https://<node>:8006` unreachable from another device | serve entry missing; tailnet policy lacks `tcp:8006`; proxy down | `tailscale serve status`; `systemctl is-active archmox-proxy archmox-serve`; admin console policy | `sudo systemctl enable --now archmox-serve`; the user adds the grant. Do not edit the policy yourself. |
| `archmox-serve` fails: `port N is already served by ...; refusing to touch it` or `port N is reserved on this host` | the helper protects foreign ports and 443, 8443, 8444, 8445, 10000 | `tailscale serve status --json` | pick a free `tailscale.serve.https_port`; never `serve reset`, never remove the other entry |
| `archmox-serve` warns `proxy.sock does not exist yet` | proxy not running | `systemctl status archmox-proxy` | start the proxy first |
| The serve port disappeared after an upgrade | `archmox-serve` was cycled (old unit used `Requires=`) | `systemctl show archmox-serve -p ActiveEnterTimestamp` | current unit uses `Wants=`; `sudo systemctl start archmox-serve` re-adds it; check `tailscale serve status` |
| Guests on a **new bridge or libvirt network get no DHCP/DNS** | ufw "deny incoming" blocks guest to host dnsmasq on that interface | `sudo ufw status numbered` for an `archmox:<bridge>` rule; `network.ufw_allow_bridges` | default `true` adds `ufw allow in on <bridge>` for bridges archmox creates (adopted networks get nothing). If `false`, the user allows the bridge themselves. Never add broad ufw rules. |
| The `archmox:<bridge>` ufw rule is missing although `ufw_allow_bridges` is on | builds before 081d13e: `ProtectSystem=full` kept `/etc/ufw` read-only for archmoxd | `journalctl -u archmoxd \| grep ufw` shows `'/etc/ufw/user.rules' is not writable` | upgrade; the unit now has `-/etc/ufw` in `ReadWritePaths`. A libvirt network created before the fix gets its rule only when recreated; a host bridge on its next apply |
| A VM from a cloud image boots as `localhost`, no cloud-init user, no DHCP | builds before 061f552 put the q35 seed CD-ROM on SATA; cloud kernels (Debian genericcloud) have no AHCI driver, so cloud-init finds no datasource | `virsh dumpxml <domain> \| grep -B2 cloudinit`: the seed must be on `bus='scsi'`; serial boot log shows no `sr0` | upgrade, then delete and recreate the VM (an existing seed slot is kept on purpose) |
| UI: "Network created (the connection dropped...)" or the apply countdown appears without an answer | the browser runs on the node itself and Chromium aborts in-flight requests when a bridge appears (`ERR_NETWORK_CHANGED`) | browser console | expected; the UI checks that the network exists and confirms the apply by its own `apply_id`. A browser on another machine is not affected |
| Guests on a new bridge reach the host but not the LAN/internet while Docker runs | Docker's FORWARD policy DROP | `sudo iptables -S DOCKER-USER` (comment `archmox:<br>`); `network.docker_compat` | `auto` (default) adds DOCKER-USER accepts for archmox-created bridges. A libvirt network other than `virbr0` may lack a rule (`libvirt-docker-forward.service` covers `virbr0` only): report to the user, do not edit Docker. |
| Container create/start fails with `subuid/subgid` | root has no (or an overlapping) range in `/etc/subuid` and `/etc/subgid` | `grep '^root:' /etc/subuid /etc/subgid` | archmoxd appends a free 65536-aligned block >= 100000 only when root has none; fix overlaps with the user's approval. Also check `lxc`, `lxcfs` (`archmoxd check`). |
| Container fails to start, lxcfs/cgroup errors | `lxcfs` not running; `archmox-ct@<id>` unit | `systemctl status lxcfs archmox-ct@<id>` | `sudo systemctl enable --now lxcfs`; never enable `archmox-ct@` units by hand |
| Disk image fragmentation, warning about `images/` not being nodatacow | btrfs CoW on an existing directory: not converted | `lsattr -d <dir>/images` | new archmox dir storages get `+C` while empty; for an existing directory declare `nocow: false`; do not `chattr +C` a non-empty dir |
| `pacman -S lvm2` (for LVM-thin) takes minutes and rewrites boot files | lvm2 adds initramfs/bootloader hooks (limine rebuild on Omarchy) | `/boot`, default boot entry afterwards | do it deliberately with approval, not mid-task; verify the host still boots the default entry |
| Clustering: pending node never appears | node untagged, not online, policy blocks 8007, ufw blocks 8007 on `tailscale0` | `tailscale status --json` tags; `ss -ltn \| grep :8007`; `ufw status` | `references/add-node.md` steps 1 to 5 |
| Pending node state `incompatible` | protocol mismatch, node name clash, or VMID collision (`reason` says which) | `archmox cluster pending` | align versions; rename the node; guests with colliding VMIDs cannot join yet |
| Writes fail with `no_quorum` (503) | lost the voter of a 2-node cluster | `archmox cluster status` | bring the voter back; else (voter gone for good) `sudo archmox cluster recover --standalone --yes` |
| `ansible/run.sh`: `Bad owner or permissions on /root/.ssh/config` | old run.sh bind-mounted `~/.ssh` (your uid) as root's `.ssh` | the playbook's first task is UNREACHABLE | update the repo: run.sh now copies `~/.ssh` into the container with root ownership |
| `ufw`: SSH to a node suddenly times out during automation | ufw `LIMIT` on SSH (about 6 new connections per 30 s) | `ssh` retry after a minute | one multiplexed connection (`ansible/ansible.cfg`), no connection loops |
| Package installed but nothing runs | by design: the package enables nothing | `systemctl is-enabled archmoxd` | `references/first-run.md` step 3 |
| After `pacman -U` the daemon still reports the old version | hook did not run, or `archmoxd` not restarted | `archmox version` vs `pacman -Q archmox` | `sudo systemctl try-restart archmoxd archmox-proxy` (never `archmox-serve` or `archmox-guests`) |
| Guest list shows a VM as running with an old QEMU after a QEMU upgrade | normal; the `archmox-qemu` hook only warns | the pacman output | restart the VM when convenient, the user decides |
| `archmox adopt ...` blocker | transient domain, external snapshots, block-device disk outside any storage, foreign archmox cluster id | `sudo archmox adopt scan` | resolve (with the user) or do not adopt; `references/adopt.md` |
| An adoption task failed half way | task is idempotent and resumable; the lock `adopt` stays on the guest config | `archmox task log <upid>`; `sudo archmox vm unlock <vmid>` is root-only | re-run `adopt vm` after reading the log; roll back with `adopt release` or `virsh define <backup>` |

## Where to look

- `journalctl -u archmoxd -u archmox-proxy -u archmox-serve -b --no-pager | tail -50` (state-changing requests are audited: principal, method, path, status, upid).
- `archmox task list`, `archmox task log <upid>`, `archmox task status <upid>`.
- `sudo archmoxd check` prints prerequisite checks (missing lxc, lvm2, swtpm, subuid, ...).
- Raw API: `sudo archmox api get /cluster/status`, `/cluster/resources`, `/nodes/<node>/network`, `/nodes/<node>/storage`, `/access/permissions`.
- Contract: `/usr/share/archmox/openapi.yaml`; design: `/usr/share/doc/archmox/ARCHITECTURE.md`.

## Lessons from the omarchyhq deployment (one line each)

1. serve rewrites `Host` to `localhost`; the origin the proxy checks comes from `X-Forwarded-Host`.
2. Config must be `root:archmox 0640` or archmox-proxy cannot start.
3. An upgrade must not restart `archmox-serve` (`Wants=`, not `Requires=`) nor `archmox-guests`.
4. Open the UI by its exact serve URL or writes and consoles fail the Origin check.
5. ufw blocks guest DHCP on new bridges: `network.ufw_allow_bridges` (default true, only for networks archmox creates).
6. LXC needs a root range in `/etc/subuid` and `/etc/subgid`.
7. btrfs: new image dirs get `+C` while empty; existing ones are left alone (`nocow: false`).
8. Installing `lvm2` rebuilds the initramfs and the limine entries: plan it.
9. Docker's FORWARD DROP needs `DOCKER-USER` accepts; archmox adds them for its bridges only.
10. The node shell needs a PAM login; Tailscale identity is not enough.
11. Root steps need the user's explicit sudo permission; a denial is a stop, not a hurdle.
