# Prerequisites, build and install

Source: `docs/INSTALL.md`, `packaging/PKGBUILD`, `docs/ARCHITECTURE.md` sections 2 and 20. Run `scripts/preflight.sh` first; it checks all of this read-only.

## Prerequisites

| Need | Check | If missing |
|---|---|---|
| Arch Linux (or derivative, `ID_LIKE=arch`), x86_64 | `grep -E '^(ID|ID_LIKE)=' /etc/os-release`, `uname -m` | archmox does not run elsewhere |
| KVM | `ls -l /dev/kvm`, `grep -cE 'vmx|svm' /proc/cpuinfo` | enable VT-x/AMD-V in firmware, `modprobe kvm_intel` or `kvm_amd` |
| libvirt running | `systemctl is-active libvirtd` (or `virtqemud`), `virsh -c qemu:///system list --all` | `pacman -S libvirt` comes with the package; enabling it is a user step |
| Tailscale logged in | `tailscale status --json --peers=false \| jq -r .BackendState` is `Running` | the user logs in; archmox never runs `tailscale up` on a node |
| Free serve port | `tailscale serve status` (default port 8006) | pick another `tailscale.serve.https_port`; 443, 8443, 8444, 8445, 10000 are reserved by `archmox-serve` |
| Cluster port | `ss -ltn \| grep :8007` | archmoxd listens on the Tailscale IP only; no other program may use it |
| Disk | `df -h /var/lib/archmox /var/lib/libvirt/images` | storage `local` lives in `/var/lib/archmox/storage/local` |
| Root range for LXC | `grep '^root:' /etc/subuid /etc/subgid` | see below |

Runtime dependencies (installed by `pacman -U`, from the PKGBUILD `depends`): `libvirt qemu-base edk2-ovmf swtpm dnsmasq nftables iptables-nft tailscale jq lxc lxcfs btrfs-progs pam glibc`. Optional: `lvm2` (LVM-thin storage), `nfs-utils` (NFS), `smartmontools` (SMART), `qemu-guest-agent` (inside guests), `zfs-utils` (AUR). Build dependencies: `go` (>= 1.26), `nodejs`, `npm`, `git`.

### Lessons that bite at this stage

- **lvm2 triggers a boot rebuild.** Installing `lvm2` adds initramfs hooks and, on Omarchy and similar systems, a bootloader (limine) entry rebuild. It takes a while and touches `/boot`. Install it only when LVM-thin is wanted, with approval, not while other work is running, and check `/boot` and the default boot entry afterwards.
- **Root subuid/subgid range for unprivileged LXC.** Containers map ids `0..65535` to a host range owned by root in `/etc/subuid` and `/etc/subgid`. If root has none, archmoxd appends a free 65536-aligned block at or above 100000 on first use (its unit has `ReadWritePaths=-/etc/subuid -/etc/subgid`) and never changes existing entries. If container creation fails with a "subuid/subgid" error, check both files for a `root:` line and for overlaps with other users; do not edit them without approval.
- **btrfs nodatacow.** On btrfs, a new `dir` storage gets `nocow` automatically: `images/` is created and `chattr +C` is set while it is empty. An existing image directory (such as `/var/lib/libvirt/images`) is not converted; declare it `nocow: false`. Never `chattr +C` a non-empty directory by hand: it does not apply to existing extents. Nodatacow files lose btrfs checksums and compression.
- **Docker's FORWARD policy is DROP.** Guests on archmox-created bridges would lose forwarding. archmox inserts `DOCKER-USER` accepts for bridges it creates (`network.docker_compat: auto`) and removes only its own. libvirt networks are covered by `libvirt-docker-forward.service` only for `virbr0`; another libvirt network may have no rule, which matters once it has guests. Report it, do not "fix" Docker.
- **ufw drops guest DHCP/DNS on a new bridge.** "deny incoming" blocks requests from guests to the host's dnsmasq. With `network.ufw_allow_bridges: true` (default) archmox adds `ufw allow in on <bridge>` (comment `archmox:<bridge>`) for each bridge and libvirt network **it creates** and deletes it with them; adopted networks get nothing. Set `network: {ufw_allow_bridges: false}` to keep archmox away from ufw entirely, then the user must allow the bridge themselves.

## Build

```sh
cd packaging
makepkg -f            # archmox-<ver>-x86_64.pkg.tar.zst in packaging/ (runs go test and packaging/test/test.sh)
makepkg -f --nodeps   # when the build dependencies are not installed (CI, containers)
# or, from the repo root:  make pkg
```

- `prepare()` copies the checkout (tracked and untracked, non-ignored files; `.claude/` excluded) into `packaging/src/archmox-src`, runs `go mod vendor` and `npm ci`: the only step that needs the network. The checkout stays clean.
- Without `web/package-lock.json` the UI is skipped and the proxy serves a placeholder page.
- PIE binaries with cgo for PAM (`-tags pam`) are built; the version comes from `pkgver` and the git commit.
- Check the artifact: `ls packaging/archmox-*.pkg.tar.zst`, `pacman -Qip <file>`, optionally `namcap`.
- `make install-dev` builds and installs in one go and needs root: never run it yourself.

Building as the normal user needs no approval. If `go` or `npm` are missing, report that `pacman -S go npm` is a root step for the user (npm may come from mise; build the web UI with it before `makepkg`).

## Install

```sh
sudo pacman -U packaging/archmox-0.1.0-1-x86_64.pkg.tar.zst
pacman -Qi archmox | head -3
```

The package starts and enables nothing. sysusers creates user and group `archmox`; tmpfiles creates:

| Path | Mode |
|---|---|
| `/etc/archmox` | 0750 root:archmox |
| `/etc/archmox/archmox.yaml` (the `z` entry) | **0640 root:archmox** (pacman installs it root:root; archmox-proxy runs as `archmox` and must read it) |
| `/run/archmox` | 0750 root:archmox |
| `/run/archmox/proxy` | 0700 archmox:archmox |
| `/var/lib/archmox` (+ `storage` 0755, `backup` 0700) | 0700 root:root |

pacman may print a harmless `directory permissions differ on /etc/archmox/` warning on reinstall. If the config ends up `root:root`, run `sudo systemd-tmpfiles --create` (or `sudo chown root:archmox /etc/archmox/archmox.yaml && sudo chmod 0640 ...`). The Ansible role writes it `root:archmox 0640`.

Installed: `/usr/bin/archmoxd`, `/usr/bin/archmox`, units `archmoxd`, `archmox-proxy`, `archmox-guests`, `archmox-serve`, `archmox-ct@`, helpers `/usr/lib/archmox/{archmox-serve,qemu-check}`, hooks `archmox-self.hook` and `archmox-qemu.hook`, `/etc/pam.d/archmox`, the example config `/usr/share/archmox/archmox.yaml.example`, the OpenAPI file, docs under `/usr/share/doc/archmox`, and the agent skills under `/usr/share/archmox/skills`.

## The default config

`packaging/archmox.yaml.default` is `version: 1` plus `auth.tailscale.users` mapping `ionutz.jr@gmail.com` to Administrator on `/` with `autocreate: false`. Everything else uses the built-in defaults. For another host, write the config with `archmox setup --admin-login <tailscale-login> [--pam-admin <unix-user>] [--node <name>] [--output -]` (prints to stdout with `-`; without it writes `/etc/archmox/archmox.yaml` and refuses to overwrite without `--force`) or edit it, then `sudo archmoxd check` (validates; unknown keys are errors).
