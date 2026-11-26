<!-- SPDX-License-Identifier: AGPL-3.0-or-later -->
# Installing archmox

archmox is built locally into an Arch package and is never published (no AUR, no repo). License: AGPL-3.0-or-later.

## 1. Build

Build dependencies: `go` (>= 1.26), `nodejs`, `npm`, `git`. Runtime dependencies are pulled in by pacman: `libvirt qemu-base edk2-ovmf swtpm dnsmasq nftables iptables-nft tailscale jq lxc lxcfs btrfs-progs pam`.

```sh
cd packaging
makepkg -f            # builds archmox-<ver>-x86_64.pkg.tar.zst (runs go test + packaging tests)
makepkg -f --nodeps   # same, when the build dependencies are not installed (CI, containers)
# or from the repo root:  make pkg
```

What `makepkg` does: copies the checkout (tracked and untracked, non-ignored files) into `packaging/src/archmox-src`, runs `go mod vendor` and `npm ci` in `prepare()` (the only step that needs the network), builds PIE binaries with cgo for PAM, then packages. The repository checkout itself stays clean. Optional: `namcap packaging/archmox-*.pkg.tar.zst` (`pacman -S namcap`).

Without `web/package-lock.json` the web UI is skipped and the proxy serves a placeholder page.

## 2. Install

```sh
sudo pacman -U packaging/archmox-0.1.0-1-x86_64.pkg.tar.zst
```

Nothing is started or enabled by the package. It creates the `archmox` user and group (sysusers), the directories under `/etc/archmox`, `/run/archmox`, `/var/lib/archmox` (tmpfiles), and installs:

| Path | Purpose |
|---|---|
| `/usr/bin/archmoxd`, `/usr/bin/archmox` | daemon + proxy, CLI |
| `/usr/lib/systemd/system/archmox*.service` | `archmoxd`, `archmox-proxy`, `archmox-guests`, `archmox-serve`, `archmox-ct@` |
| `/usr/lib/archmox/archmox-serve` | `tailscale serve` helper (one port only) |
| `/usr/lib/archmox/qemu-check` | pacman-hook helper: warns about VMs on an old QEMU |
| `/usr/share/libalpm/hooks/archmox-*.hook` | restart daemons after an archmox upgrade; QEMU check |
| `/etc/archmox/archmox.yaml` | config (`backup=`; example in `/usr/share/archmox/archmox.yaml.example`) |
| `/etc/pam.d/archmox` | PAM service for password logins (`backup=`) |

## 3. First run

The exact, verified sequence for omarchyhq (install, start, verification, tailnet publish, rollback) is in `docs/FIRST-RUN.md`.

```sh
sudo $EDITOR /etc/archmox/archmox.yaml      # optional; an empty file = defaults
sudo archmoxd check                         # validates the config
sudo systemctl enable --now archmoxd archmox-proxy
# Optional: start/stop archmox-created guests with the host (onboot, startup order)
# sudo systemctl enable --now archmox-guests
sudo archmox version                        # root talks to /run/archmox/archmoxd.sock
sudo archmox adopt scan                     # read-only: lists libvirt VMs/networks that can be adopted
```

For CLI use without root, add yourself to the `archmox` group (daemon socket is `0660 root:archmox`; access is still limited by ACLs). Restarting `archmoxd` never touches running guests (`KillMode=process`; QEMU belongs to libvirt, containers to `archmox-ct@` units). `archmox-guests` is a oneshot with `RemainAfterExit`: it runs `archmox node startall --onboot` at boot (guests with `onboot`, ordered by `startup.order`, waiting `startup.up` seconds after each) and `archmox node stopall` when stopped or at shutdown (reverse order, each guest gets `startup.down`, default 180 s, then is forced off), so never stop it to "restart" something. Adopted guests (such as `ubuntu2204`) are never started or stopped by it: libvirt autostart and `libvirt-guests` keep that job, as decided in `docs/DECISIONS.md`. Enabling `archmox-guests` is therefore safe on a host whose only guests are adopted.

## 4. Publishing the UI on the tailnet (`archmox-serve`)

This changes Tailscale serve state, so it is a separate, explicit step:

```sh
sudo systemctl enable --now archmox-serve
tailscale serve status                      # shows https:8006 -> unix:/run/archmox/proxy/proxy.sock
```

Rules the helper enforces (`/usr/lib/archmox/archmox-serve`, tested by `packaging/test/test.sh`):

- It only ever adds or removes **its own port**, `tailscale.serve.https_port` from `archmox.yaml` (default **8006**). It never runs `tailscale serve reset`, never uses funnel, and never changes tailnet policy or `tailscale up/set`.
- It refuses a port that already serves something else, and refuses the ports taken on the first host: 443, 8443, 8444, 8445, 10000.
- `systemctl stop archmox-serve` (or removing the package) removes only that one port.
- Tailnet policy is yours to edit: allow users on `tcp:8006` to the node; later nodes need `tcp:8007` between them (see ARCHITECTURE section 9.2). A second node also needs `ufw allow in on tailscale0 to any port 8007 proto tcp`; the Ansible role does that with `archmox_cluster_open_port: true`.

## 5. Upgrade

`makepkg -f` and `pacman -U` again. The `archmox-self` hook runs `daemon-reload` and `try-restart archmoxd archmox-proxy`; guests are unaffected. After a QEMU/libvirt upgrade the `archmox-qemu` hook prints which running VMs still use the old QEMU binary (they keep working; restart them when convenient). It never restarts anything.

## 6. Uninstall

```sh
sudo pacman -R archmox
```

The removal scriptlet stops `archmox-serve` (dropping only port 8006), `archmox-proxy` and `archmoxd`, and disables the units. It does not stop `archmox-guests` (its stop action would shut guests down) nor any guest. `/var/lib/archmox`, storages, libvirt domains and `/var/lib/lxc` stay in place; an edited `/etc/archmox/archmox.yaml` is kept as `.pacsave`. Remove `/var/lib/archmox` yourself to forget all archmox state.

## 7. Ansible

`ansible/run.sh` (a Docker container; nothing is installed on the host) deploys the package and config to nodes: see `skills/archmox-ansible/SKILL.md` and `ansible/playbooks/`.

Agents: `skills/archmox-deploy/SKILL.md` (installed under `/usr/share/archmox/skills`) walks through deploy, upgrade, adoption and adding nodes, with read-only `scripts/preflight.sh` and `scripts/verify.sh`.
