# User decisions (2026-11-26)

Answers to WORKPLAN §6 open questions. Binding for all work packages.

1. **Tailnet tag**: do NOT tag omarchyhq `tag:archmox` yet; only when a second node exists.
2. **VMID**: `ubuntu2204` is adopted as VMID **100**.
3. **Autostart**: keep libvirt autostart for `ubuntu2204` (archmox does not take over start-on-boot yet).
4. **Admins**: `ionutz.jr@gmail.com` is the only Administrator; no automatic accounts for other tailnet users.
5. **LAN bridge**: no `vmbr0` on `enp86s0`; VMs stay on NAT networks.
6. **Backup format**: archmox native tar.zst first; restic/borg later.
7. **Runtime packages**: WP-pkg may install `swtpm`, `lxc`, `lxcfs` (plus build deps `go`, `npm`).
8. **License**: AGPL-3.0-or-later.
9. **Tailnet policy**: user edits it if needed (8006 for users, 8007 between nodes later); no ACL changes by agents.
10. Temporary `/etc/sudoers.d/archmox-dev` is removed at the end of the build.
