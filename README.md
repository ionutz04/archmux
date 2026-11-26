# archmox

A Proxmox-VE-like virtualization platform for **Arch Linux**:

- **VMs** with QEMU/KVM through libvirt.
- **Containers** with LXC.
- A **web UI reachable only on your tailnet** (`tailscale serve`), with Tailscale identity login and a PAM fallback.
- **Plug-and-play multi-node**: tag a node `tag:archmox`, it shows up as pending, and you click accept.
- Declarative, **Ansible-first** management.
- **In-place adoption** of existing libvirt VMs and networks.

Status: **design + skeleton**. Contracts are fixed. Implementation proceeds in parallel work packages.

| Document | What |
|---|---|
| [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md) | Components, processes, sockets, data model, config schema, cluster/discovery, auth, Tailscale serve, adoption, systemd, filesystem, security |
| [api/openapi.yaml](api/openapi.yaml) | REST API contract (`/api/v1`) |
| [docs/WORKPLAN.md](docs/WORKPLAN.md) | Work packages, ownership rules, acceptance tests, open questions |
| [skills/archmox-ansible/SKILL.md](skills/archmox-ansible/SKILL.md) | Agent skill: writing Ansible playbooks for archmox |
| [skills/archmox-deploy/SKILL.md](skills/archmox-deploy/SKILL.md) | Agent skill: deploying, operating and upgrading archmox, adding nodes |

## Layout

```
cmd/archmoxd        server binary: `daemon` (root) | `proxy` (unprivileged) | routes | check | version
cmd/archmox         CLI (API client; qm/pct/pvesm/pvesh-like)
internal/...        modules (see docs/ARCHITECTURE.md §4)
web/                React + Vite SPA, embedded via go:embed (web/dist)
api/openapi.yaml    REST contract
packaging/          PKGBUILD (local makepkg, not on the AUR), systemd units, sysusers, tmpfiles, pacman hooks
ansible/            collection archmox.platform + Docker runner (ansible/run.sh)
skills/             agent skills
```

## Build

Prerequisites: Go ≥ 1.26 (`pacman -S go`; **not installed yet on omarchyhq**), Node + npm for the UI.

```sh
make build          # bin/archmoxd, bin/archmox
make web            # web/dist (optional; the proxy serves a placeholder without it)
make test
make pkg            # cd packaging && makepkg -f
sudo pacman -U packaging/archmox-*.pkg.tar.zst
sudo systemctl enable --now archmoxd archmox-proxy archmox-guests
sudo systemctl enable --now archmox-serve     # publishes https://<node>.<tailnet>.ts.net:8006
```

## Ansible

```sh
cp ansible/inventory.example.yml ansible/inventory.yml
ansible/run.sh --check playbooks/site.yml     # runs ansible-playbook in a container
```
