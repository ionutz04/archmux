# Upgrade, uninstall, rollback

Sources: `docs/INSTALL.md` sections 5 and 6, `packaging/archmox.install`, `packaging/hooks/`, `packaging/systemd/`.

## Upgrade

```sh
scripts/verify.sh --save "$HOME/archmox-pre-upgrade"       # no root: guests, networks, serve entries, unit start times
cd packaging && makepkg -f                                  # no root; runs go test + packaging tests
sudo pacman -U packaging/archmox-<ver>-x86_64.pkg.tar.zst   # ROOT, needs the user's yes
scripts/verify.sh --baseline "$HOME/archmox-pre-upgrade"
```

What happens, and why guests are safe:

- The `archmox-self` pacman hook (`Operation=Upgrade`, `Target=archmox`, PostTransaction) runs `systemctl daemon-reload; systemctl try-restart archmoxd.service archmox-proxy.service`. `archmoxd` has `KillMode=process` (QEMU belongs to libvirt, containers run in `archmox-ct@` units), so a restart never touches a guest. The restart briefly interrupts API calls and consoles.
- **Upgrades must not restart `archmox-serve`** (it would drop and re-add the serve port). That is why `archmox-serve.service` uses `Wants=archmox-proxy.service`, not `Requires=`: a proxy restart does not cascade. `archmox-guests` is never restarted either (its stop action would shut guests down). The post-upgrade message says so. If `verify.sh --baseline` reports the "unit start times" line as differing, something restarted `archmox-serve`, `archmox-guests` or `libvirtd`: stop and investigate (`systemctl status`, `journalctl -u archmox-serve`).
- The config is a `backup=` file: a locally edited `/etc/archmox/archmox.yaml` is kept, a new default arrives as `.pacnew`; `/etc/pam.d/archmox` likewise. Merge `.pacnew` files deliberately, then `sudo archmoxd check`. pacman may warn `directory permissions differ on /etc/archmox/` (harmless; tmpfiles sets 0750 root:archmox). Check the config is still `root:archmox 0640`.
- After a QEMU or libvirt upgrade the `archmox-qemu` hook (`/usr/lib/archmox/qemu-check`) prints which running VMs still use the old QEMU binary. They keep working; restart them when convenient. It never restarts anything.

### Verify running guests are untouched

- `scripts/verify.sh --baseline <snapshot>`: per guest, `id`, `state`, `autostart` and QEMU pid must be identical (the same process kept running), libvirt networks, Tailscale serve entries (including ports that are not archmox's) and Docker containers unchanged, `archmox-serve` and `libvirtd` start times unchanged.
- The daemon version equals the package version (`archmox version`, or `/api/v1/version`): proves `archmoxd` was restarted onto the new binary.
- An archmox-created guest keeps its uptime; adopted ones keep the same `virsh domid` (`references/adopt.md` step 5).
- Journals: `journalctl -u archmoxd -u archmox-proxy -p err --since '-10min'` is empty.

If the new build misbehaves: reinstall the previous package file (`sudo pacman -U <old file>`; keep old package files until the new one is verified). The state under `/var/lib/archmox` is not rolled back by a package downgrade: take a copy first only if the user approves it (it is root-only and may be large).

### Multi-node upgrades

Upgrade one node at a time and verify each (`archmox cluster status`: all members online, quorate) before the next. Peers must speak the same protocol; a protocol mismatch shows as `incompatible` in `archmox cluster pending`. With two nodes there is one voter and one non-voter (losing the voter makes the other node read-only until it returns), so never restart both at once.

## Uninstall

```sh
sudo systemctl disable --now archmox-serve     # removes only the archmox serve port
sudo systemctl disable --now archmox-proxy archmoxd
sudo pacman -R archmox
```

The removal scriptlet (`pre_remove`) does this itself: stops `archmox-serve` (only port 8006 goes), disables `archmox-guests archmox-proxy archmoxd`, stops proxy and daemon. It **does not stop `archmox-guests`** and no guest. Left in place: `/var/lib/archmox` (cluster state, tasks, backups, `local` storage), libvirt domains and networks, `/var/lib/lxc`, storages' data. An edited config becomes `/etc/archmox/archmox.yaml.pacsave`. The user removes `/var/lib/archmox` (and the `archmox` user/group if wanted) to forget all state; never do it yourself.

If `archmox-guests` was enabled: `sudo systemctl disable archmox-guests` (disable, **not** stop; the unit is `RemainAfterExit` and stopping runs `archmox node stopall`). Mark guests that must survive with libvirt autostart first if the user wants them started by libvirt afterwards.

Afterwards run `tailscale serve status` (other ports unchanged, 8006 gone), `virsh -c qemu:///system list --all` and `scripts/verify.sh --baseline <pre-install snapshot>` (archmox parts FAIL as expected; guests, serve entries and Docker must PASS).

## Rollback matrix

| Change | Undo |
|---|---|
| package install | `sudo pacman -R archmox` (state kept) |
| archmox-serve | `sudo systemctl disable --now archmox-serve` |
| adopted VM or network | `sudo archmox adopt release --vmid N` / `--network X`; else `virsh define <backup>` (`references/adopt.md`) |
| config edit | restore the file (keep a copy before editing), `sudo archmoxd check`, `sudo systemctl reload archmoxd` |
| ufw cluster rule (8007) | `sudo ufw delete allow in on tailscale0 to any port 8007 proto tcp` (archmox's own rule only, with the user's yes) |
| node joined a cluster | `archmox cluster remove <node>` on a member (guests must be migrated or deleted first); a lone survivor: `archmox cluster recover --standalone --yes` (root, last resort) |
| bridge or network apply | auto-reverts after `network.apply_timeout` (120 s) unless confirmed |
