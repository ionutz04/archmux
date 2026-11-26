# Safety rules and the approval flow

archmox is installed on live machines (the first host, `omarchyhq`, is a workstation that runs a real VM, Docker, ufw and other Tailscale services). Every rule here comes from `docs/WORKPLAN.md` 1.4, `docs/DECISIONS.md` or an incident during a real deployment.

## Never, without the user's explicit approval for that exact action

| Area | Do not |
|---|---|
| Uplink and network | Enslave the uplink NIC (`enp86s0`, `wlo1`, whatever `ip route show default` names) to a bridge, edit its connection, change routes or `ip rule`, touch NetworkManager connections not named `archmox-*`. User decision: VMs stay on NAT networks, no `vmbr0` on the uplink. |
| ufw / nftables | Add, delete or reorder rules that are not archmox's own (`archmox cluster` rule on `tailscale0:8007`, `archmox:<bridge>` comments); `ufw reset`, `ufw disable`, `ufw default ...`. Do not enable `firewall.enabled` (default false). |
| Docker | Stop, restart, prune, reconfigure Docker; edit its iptables chains. archmox only adds `DOCKER-USER` accepts for bridges it creates and removes only its own (comment `archmox:<br>`). |
| Tailscale | `tailscale serve reset`, funnel, removing or replacing a serve port that is not archmox's, `tailscale up/set/logout` on a logged-in node, editing the tailnet policy (the user edits it in the admin console; agents only propose the snippet). |
| Guests | Start, stop, undefine, redefine or change autostart/devices of a libvirt guest that archmox did not create. Adopted VMs (`ubuntu2204` is VMID 100) keep their disks, XML and libvirt autostart. Do not pass `--handover-autostart`. |
| archmox-guests | `systemctl stop|restart archmox-guests`: its stop action runs `archmox node stopall` and shuts guests down. Enabling it is a deliberate user decision. |
| State | Delete `/var/lib/archmox` (the only copy of cluster state, backups, tasks) or `/var/lib/libvirt/images/*`. |

Test objects only: names `amx-test-*`, VMIDs 9000 to 9199, storages under `/var/lib/archmox-test/`, libvirt networks `amxtest*`, bridges `amxtbr*` without ports.

## Ask first (root and outward-facing steps)

- **Root steps need the user's explicit sudo permission.** The harness classifier (or the user's permission settings) can refuse `sudo` commands. A refusal is final for that command: do not retry it with another wrapper (`sh -c`, `tee`, a script), do not edit sudoers or permission settings yourself, do not look for another privilege path. Print the exact commands, say what each changes, and ask the user to run them or to grant permission for them.
- Keep each root command simple and separate (one `sudo systemctl ...`, one `sudo pacman -U ...`), so the user can read and approve it. Avoid pipelines inside `sudo sh -c` unless a runbook needs them (the adoption backup does: see `references/adopt.md`).
- A temporary `/etc/sudoers.d/archmox-dev` may exist from development; remind the user to remove it at the end (DECISIONS #10). Never create it yourself.
- Outward-facing changes always need a yes: publishing on Tailscale serve, tagging a node, opening ufw ports, accepting a node into a cluster, anything that is visible to other tailnet devices.
- Read-only commands never need approval: `scripts/preflight.sh`, `scripts/verify.sh`, `virsh list/dumpxml/net-dumpxml`, `tailscale status`, `tailscale serve status`, `archmox adopt scan`, `--dry-run`, `--check`.

## Snapshots, stops and rollbacks

- Take a pre-state snapshot before the first root step (`references/first-run.md` step 0).
- Stop at the first surprise: unexpected output, a changed guest, a `TASK ERROR`, a unit that fails. Report, do not improvise.
- A step is only done when its verification passed. Say which verification you ran.
- Rollbacks are in the runbooks: `references/first-run.md` (roll back), `references/adopt.md` (release, `virsh define`), `references/upgrade-and-uninstall.md`.

## SSH to nodes (ufw LIMIT)

ufw on workstations often rate limits SSH (`LIMIT`: blocked after about 6 new connections in 30 s). Use one multiplexed connection per host (`ControlMaster`/`ControlPersist`, as `ansible/ansible.cfg` does), never loops of `ssh host cmd`, never high Ansible `forks` against one host.

## What archmox itself promises (so you can say it to the user)

- Install and upgrade start and restart no guest; `archmoxd` has `KillMode=process` and QEMU belongs to libvirt, containers to `archmox-ct@` units.
- `archmox-serve` only adds and removes its own port and refuses a foreign one.
- Adoption's only libvirt write is the `<metadata>` element; everything else is backed up first.
- The package starts and enables nothing.
