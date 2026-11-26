---
name: archmox-deploy
description: Deploy, operate and upgrade archmox, the Proxmox-like virtualization platform for Arch Linux (libvirt/QEMU VMs, LXC containers, Tailscale-only web UI). Use when asked to install archmox, deploy it, build the package (makepkg), do the first run, start archmoxd or archmox-proxy, publish the UI with tailscale serve (archmox-serve, port 8006), set up access (Tailscale user to role mapping, archmox group, PAM login), adopt existing libvirt VMs and networks, upgrade archmox, add a second node or cluster member (tag:archmox, tailnet policy grants 8006/8007, ufw 8007, auto-accept, add-node playbook), set up backups and backup jobs, health-check or verify an install, troubleshoot archmox (403 cross-origin, config permission denied, UI unreachable, DHCP on a new bridge, LXC subuid, Docker FORWARD DROP), or uninstall and roll back. Companion of archmox-ansible (writing playbooks).
license: AGPL-3.0-or-later
compatibility: Arch Linux host with KVM, libvirt and a logged-in Tailscale; the archmox repo checkout for building the package. Root steps need explicit user approval (sudo). Optional Docker for the Ansible runner.
metadata:
  project: archmox
  package: archmox 0.1.0 (local build, not in any repo or the AUR)
  scripts: scripts/preflight.sh, scripts/verify.sh (both read-only)
---

# Deploying archmox

archmox is built locally into an Arch package (`makepkg`, never published) and runs as `archmoxd` (root daemon), `archmox-proxy` (unprivileged web/API proxy), optional `archmox-serve` (publishes the UI with `tailscale serve`) and optional `archmox-guests` (start/stop order of archmox-created guests). It never starts or restarts guests on install or upgrade. Details are in `references/`; **read `references/safety.md` before doing anything that is not read-only.**

| Need | File |
|---|---|
| Hard rules, permission and approval flow | `references/safety.md` |
| Prerequisites, build, install | `references/prerequisites-and-build.md` |
| First run, step by step, with snapshots | `references/first-run.md` |
| serve port, access setup, roles, Origin check | `references/tailscale-and-access.md` |
| Adopt existing libvirt VMs and networks | `references/adopt.md` |
| Upgrade, uninstall, rollback | `references/upgrade-and-uninstall.md` |
| Second node, tag, policy, Ansible playbook | `references/add-node.md` |
| Backups and jobs, health checks | `references/backups-and-health.md` |
| Symptom to cause to fix, lessons learned | `references/troubleshooting.md` |

Writing playbooks and using the `archmox.platform` modules is the job of the `archmox-ansible` skill (`skills/archmox-ansible/SKILL.md`, installed at `/usr/share/archmox/skills/archmox-ansible`). This skill only says when to call the role and playbooks (`ansible/run.sh`, `playbooks/site.yml`, `playbooks/add-node.yml`).

## The golden workflow

1. **Read-only first.** Run `scripts/preflight.sh` (host readiness) and, if archmox is already installed, `scripts/verify.sh --save <dir>` (pre-state snapshot). Both need no root and change nothing.
2. **Plan out loud.** List every command that needs root or changes outside state (Tailscale serve, ufw, packages) and get the user's approval for each group. Do not batch root steps the user has not seen.
3. **One step, one check.** After each step run its verification; stop at the first surprise and report it. Never "fix forward" on a live workstation.
4. **Finish with** `scripts/verify.sh --baseline <dir>`: version, units, serve entry, API, auth and "guests unchanged".

Scripts (run from the skill directory or by path; `--help` prints usage):

```sh
scripts/preflight.sh [--repo DIR] [--port 8006]     # PASS/WARN/FAIL/INFO report, exit 1 on FAIL
scripts/verify.sh --save /tmp/amx-pre               # snapshot guests, networks, serve entries, unit start times
scripts/verify.sh --baseline /tmp/amx-pre           # verify the install and compare with the snapshot
```

## 1. Prerequisites (details: `references/prerequisites-and-build.md`)

Arch (or Arch-based, e.g. Omarchy), x86_64, `/dev/kvm`, libvirt (`libvirtd` or `virtqemud`) running, Tailscale **logged in** (`BackendState Running`), pacman. Runtime dependencies come in with `pacman -U`: `libvirt qemu-base edk2-ovmf swtpm dnsmasq nftables iptables-nft tailscale jq lxc lxcfs btrfs-progs pam`. Build needs `go` (>= 1.26), `nodejs`, `npm`, `git`. Check the ports already served by Tailscale (`tailscale serve status`): archmox takes one HTTPS port (default **8006**) and refuses 443, 8443, 8444, 8445 and 10000 and any port serving something else.

## 2. Build or install the package

```sh
cd packaging && makepkg -f           # builds archmox-<ver>-x86_64.pkg.tar.zst; runs go test + packaging tests; needs network in prepare()
sudo pacman -U packaging/archmox-0.1.0-1-x86_64.pkg.tar.zst     # root; starts nothing
```

Use an already built package file as is (`pacman -U <file>`), or `ansible/run.sh` for remote nodes. Verify: `pacman -Q archmox`, `archmoxd version`.

## 3. First run (details: `references/first-run.md`)

Order: snapshot, install, `sudo archmoxd check`, `sudo systemctl enable --now archmoxd archmox-proxy`, verify (`sudo archmox version`, `sudo archmox api get /cluster/status`), only then publish. Do not enable `archmox-guests` unless asked.

## 4. Expose the UI on the tailnet (details: `references/tailscale-and-access.md`)

`tailscale serve status` first; then `sudo systemctl enable --now archmox-serve` (adds only `https:<port>` -> `unix:/run/archmox/proxy/proxy.sock`). **Never `tailscale serve reset`**, never funnel, never touch another port. This changes Tailscale state: ask first. Verify with `scripts/verify.sh` (serve entry, `/api/v1/version`, `/api/v1/access/me`).

## 5. Access setup

- Web UI: a tailnet user is mapped in `auth.tailscale.users` of `/etc/archmox/archmox.yaml` (`login`, `roles`, `path`). `autocreate: false` means unknown users get 403. Tagged devices carry no identity, so use a user device, a token or a PAM login.
- CLI without sudo: `sudo usermod -aG archmox <user>`, log in again. Access is still limited by ACLs (user `<name>@pam`).
- The node shell needs a **PAM** login (realm `pam`), not Tailscale.
- The config file must be `root:archmox 0640`.

## 6. Adopt existing libvirt VMs and networks (details: `references/adopt.md`)

Only with the user's explicit approval per object. Order: independent backup, `adopt scan`, `--dry-run` of each plan, networks, VMs, verify (same QEMU PID, XML differs only by the archmox metadata element), rollback ready (`adopt release`, `virsh define <backup>`). Never pass `--handover-autostart` unless asked.

## 7. Upgrade (details: `references/upgrade-and-uninstall.md`)

Rebuild, `pacman -U`. The `archmox-self` hook runs `daemon-reload` and `try-restart archmoxd archmox-proxy`; **`archmox-serve` and `archmox-guests` are never restarted** and guests are untouched. Verify with `verify.sh --baseline`: same QEMU PIDs, `archmox-serve` start time unchanged, daemon version equals package version.

## 8. Add a second node (details: `references/add-node.md`)

Tailnet policy (user edits it in the admin console): `tag:archmox` in `tagOwners`, grants for `tcp:8006` (users to nodes) and `tcp:8007` (nodes to nodes). The new node logs in **with** `tag:archmox`, ufw allows `8007/tcp` in on `tailscale0`, the leader accepts the pending node (or `cluster.auto_accept`). The easy path is `ansible/run.sh -K --check -e new_node=node2 playbooks/add-node.yml`, then without `--check`. Tag the first node only when a second node exists.

## 9. Backups, health, troubleshooting (details: `references/backups-and-health.md`, `references/troubleshooting.md`)

Backups need a storage with content `backup` (`local` has it); jobs: `archmox backup job create`. Health: `scripts/verify.sh`, `archmox cluster status`, `journalctl -u archmoxd -u archmox-proxy`. Look symptoms up in `references/troubleshooting.md`.

## 10. Uninstall and rollback

`sudo systemctl disable --now archmox-serve` (removes only the archmox port), then `archmox-proxy archmoxd`, then `sudo pacman -R archmox`. Guests, libvirt objects, Docker, ufw and other serve ports are not affected; `/var/lib/archmox` stays until the user deletes it. Adoption is undone with `archmox adopt release`. See `references/upgrade-and-uninstall.md`.

## Hard safety rules (summary, full list in `references/safety.md`)

- Never touch: the uplink NIC or NetworkManager connections not named `archmox-*`, ufw or nftables rules that are not archmox's own, Docker (containers, networks, iptables), other `tailscale serve` ports, the tailnet policy, libvirt guests/networks you were not asked to adopt, adopted VMs' disks or autostart.
- Never run `tailscale serve reset`, `tailscale up/set` on a logged-in node, `ufw reset/disable`, `docker` changes, `virsh destroy/undefine` on foreign guests, `systemctl stop archmox-guests` (it shuts guests down).
- Ask the user before every root step, every outward-facing step (Tailscale serve, tailnet tag, ufw) and every adoption. A denied sudo is a stop, not something to route around.
