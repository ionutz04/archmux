---
name: archmox-ansible
description: Write and run Ansible playbooks that deploy and manage archmox, a Proxmox-like virtualization platform for Arch Linux (libvirt VMs, LXC containers, Tailscale-only web UI). Use this when asked to install an archmox node, declare storages/networks/users/ACLs, create or change VMs and containers, accept new cluster nodes, or adopt existing libvirt VMs/networks with Ansible.
license: GPL-3.0-or-later
compatibility: Requires the archmox.platform collection from the archmox repo (ansible/collections) and ansible-core >= 2.16. On the developer workstation Ansible runs from a Docker container (ansible/run.sh), never installed on the host.
metadata:
  project: archmox
  api: /api/v1 (api/openapi.yaml)
---

# Writing Ansible for archmox

archmox is managed **declaratively**: you describe resources and the platform reconciles them. Every archmox module is idempotent (a second run reports `changed: false`) and supports check mode (`--check` performs a server-side dry run and shows the planned changes).

## 1. Ground rules

1. **Run Ansible from the container**, not from the host: `ansible/run.sh [--check] [-K] playbooks/<file>.yml`. It builds the `archmox-ansible` image on first use, mounts the repo at `/work`, and uses `ansible/inventory.yml` (copy it from `inventory.example.yml`).
2. Target archmox nodes with `become: true`. Modules then run on the node and talk to the local daemon socket `/run/archmox/archmoxd.sock` as `root@pam`, so no token is needed. For remote API access instead, set `api_url: https://<node>.<tailnet>.ts.net:8006` and `api_token: "user@realm!tokenid=secret"` (keep the secret in Ansible Vault).
3. **Always run with `--check` first** for anything touching networks, adoption or deletion. Read the planned changes, then run for real.
4. Never manage these with archmox modules unless the user explicitly asks: Docker, ufw rules other than the cluster port, Tailscale login/tags, NetworkManager connections not named `archmox-*`.
5. Prefer **`archmox_apply`** with a complete desired state. Use the per-resource modules (`archmox_vm`, ...) when you need actions (start, stop) or task waiting per object.

## 2. Collection layout

```
ansible/
  run.sh                       docker runner
  inventory.example.yml
  playbooks/site.yml           node install + base resources
  playbooks/adopt.yml          in-place adoption of libvirt objects
  collections/ansible_collections/archmox/platform/
    roles/archmox_node/        install + /etc/archmox/archmox.yaml + services
    plugins/modules/archmox_*.py
    plugins/module_utils/archmox.py
```

Reference modules with the FQCN `archmox.platform.<module>`.

## 3. Role `archmox.platform.archmox_node`

Installs the **locally built** package (archmox is not in any repo; build it with `cd packaging && makepkg -f`), writes `/etc/archmox/archmox.yaml`, and enables `archmoxd`, `archmox-proxy` and `archmox-guests`.

| Variable | Default | Meaning |
|---|---|---|
| `archmox_pkg_file` | `""` | Control-side path to `archmox-*.pkg.tar.zst`; empty = assume installed |
| `archmox_node_name` | short hostname | Node name (unique in the cluster) |
| `archmox_serve_enabled` | `false` | Publish the UI with `tailscale serve` on `archmox_serve_port` (8006). It only touches that port. |
| `archmox_cluster_open_port` | `false` | ufw allow tcp/8007 on `tailscale0` (needed once there are ≥ 2 nodes) |
| `archmox_discovery_tags` | `[tag:archmox]` | Tailnet tags that make peers discoverable |
| `archmox_auto_accept` | `none` | `none`, `all`, or comma-separated tags to accept new nodes without a click |
| `archmox_accept_invitations` | `fresh` | What this node does with join offers: `fresh`, `always`, `never`, `cluster:<id>` |
| `archmox_tailscale_users` | ionutz.jr@gmail.com → Administrator | Tailnet logins mapped to roles |
| `archmox_resources` | `{}` | ApplyRequest applied after start (see §4) |

```yaml
- hosts: archmox
  become: true
  roles:
    - role: archmox.platform.archmox_node
      vars:
        archmox_pkg_file: /work/packaging/archmox-0.1.0-1-x86_64.pkg.tar.zst
        archmox_serve_enabled: true
```

## 4. `archmox_apply`: the declarative workhorse

Its body is an **ApplyRequest**: the same schema as the `resources:` section of `/etc/archmox/archmox.yaml` and `POST /api/v1/apply`. Lists: `storages`, `networks`, `users`, `groups`, `roles`, `acl`, `vms`, `cts`, `backup_jobs`.

Semantics:
- Objects are matched by ID (`storage`, `id` + `node`, `userid`, `groupid`, `roleid`, ACL `path+type+ugid+roleid`, `vmid`).
- Only the fields you give are compared and changed. Omitted fields stay as they are.
- `prune: true` deletes objects with `managed_by == owner` (default owner `ansible`) that you did not list. It never deletes objects created by hand or by the config file.
- Check mode returns `changes: [{kind, id, action: create|update|delete|noop, fields, pending}]`. `pending: true` means the change applies after a guest restart or a network apply.

```yaml
- name: Base platform state
  archmox.platform.archmox_apply:
    owner: ansible
    resources:
      storages:
        - storage: local
          type: dir
          path: /var/lib/archmox/storage/local
          content: [images, rootdir, iso, vztmpl, backup, snippets]
        - storage: nfs-iso
          type: nfs
          server: 192.168.88.10
          export: /srv/iso
          content: [iso, vztmpl]
      groups:
        - {groupid: operators, comment: "VM operators"}
      users:
        - {userid: "alice@pam", enable: true, groups: [operators]}
      acl:
        - {path: /vms, type: group, ugid: operators, roleid: VMUser, propagate: true}
        - {path: /storage/local, type: group, ugid: operators, roleid: DatastoreUser}
```

## 5. Per-resource modules

All modules accept the connection options `api_url`, `api_token`, `api_socket` (default `/run/archmox/archmoxd.sock`), `validate_certs` and `timeout` (task wait, default 600 s). All return `changed`, the resulting object, and `diff` in diff mode.

| Module | Key options | Notes |
|---|---|---|
| `archmox_vm` | `node`, `vmid` (or `name` lookup), `state: present\|absent\|started\|stopped\|restarted`, `config` (VMConfig subset), `start_after_create`, `purge` | `state: restarted` only when pending changes exist (`force_restart: true` to always) |
| `archmox_ct` | `node`, `vmid`, `state`, `ostemplate`, `config` (CTConfig subset), `password`, `ssh_public_keys` | unprivileged by default |
| `archmox_storage` | `storage`, `state`, plus StorageConfig fields | removing a definition never deletes data |
| `archmox_volume` | `node`, `storage`, `content` (iso/vztmpl/import/snippets), `filename`, `url` or `src` (upload), `checksum`/`checksum_url`, `state: present\|absent` | present + existing filename = no change (no re-download) |
| `archmox_network` | `node`, `id`, `state`, NetworkConfig fields, `apply: true`, `confirm_timeout` | apply has auto-revert; the module confirms if it can still reach the API |
| `archmox_user` / `archmox_acl` / `archmox_token` | as the access API | `archmox_token` returns the secret only on creation (use `no_log`) |
| `archmox_cluster_node` | `id` or `name`, `state: accepted\|rejected\|absent` | accepts pending tailnet nodes |
| `archmox_adopt` | `kind: vm\|network`, `name`, `vmid`, `handover_autostart` | check mode = adoption plan; backs up the XML first |
| `archmox_info` | `gather: [nodes, vms, cts, storages, networks, cluster, pending]` | read-only facts |

### VM config cheat-sheet (VMConfig, JSON field names)

```yaml
config:
  name: web01
  ostype: l26                   # l26 | win10 | win11 | other
  machine: q35                  # pinned to pc-q35-X.Y on create
  bios: ovmf                    # seabios | ovmf
  efidisk: {volume: "local:1"}  # with ovmf
  tpm: {version: "2.0", volume: "local:1"}   # Windows 11
  cpu: {sockets: 1, cores: 4, type: host}
  memory: {size: 4096, balloon: 1024}        # MiB
  disks:
    virtio0: {volume: "local:32", discard: true, iothread: true}   # "<storage>:<GiB>" allocates
    ide2: {volume: "local:iso/debian-13.iso", media: cdrom}
  nets:
    net0: {model: virtio, network: default}  # libvirt NAT network or a bridge id, e.g. vmbr0
  agent: {enabled: true}
  boot: {order: [virtio0, ide2], onboot: true, startup: {order: 2, up: 30}}
  cloudinit:
    user: debian
    sshkeys: ["ssh-ed25519 AAAA... me@laptop"]
    ipconfig: {net0: {ip: dhcp}}
  tags: [web, prod]
```

Rules:
- VMIDs are cluster-unique and shared by VMs and CTs (100 to 999999999). Omit `vmid` with `state: present` to get the next free one. Pin it for idempotency.
- `disks.<slot>.volume` takes `"<storage>:<size GiB>"` on create or add (allocates). An existing volid (`local:100/vm-100-disk-0.qcow2`) attaches. `"none"` gives an empty CD-ROM.
- `network` is an archmox network **id on the guest's node**: a libvirt network name (`default`, `sportradar`) or a bridge (`vmbr0`).
- Changes that can't be hot-plugged become **pending**. Use `state: restarted` (or a handler) to apply them.
- To import a cloud image, use `import_from: "/var/lib/archmox/storage/local/import/noble.img"` (or a volid) with `disks.virtio0.volume: "local:0"`. The size is taken from the image; resize afterwards with `size`.

## 6. Recipes

**Two VMs from a cloud image with cloud-init on the default NAT network**

```yaml
- hosts: omarchyhq
  become: true
  tasks:
    - name: Download the Ubuntu cloud image once (idempotent by filename)
      archmox.platform.archmox_volume:
        node: omarchyhq
        storage: local
        content: import
        filename: noble.img
        url: https://cloud-images.ubuntu.com/noble/current/noble-server-cloudimg-amd64.img
        checksum_url: https://cloud-images.ubuntu.com/noble/current/SHA256SUMS

    - name: VMs
      archmox.platform.archmox_vm:
        node: omarchyhq
        vmid: "{{ item.vmid }}"
        state: started
        config:
          name: "{{ item.name }}"
          cpu: {cores: 2, type: host}
          memory: {size: 2048}
          disks:
            virtio0: {volume: "local:0", discard: true}
          import_from: "local:import/noble.img"
          nets: {net0: {model: virtio, network: default}}
          agent: {enabled: true}
          cloudinit:
            user: ubuntu
            sshkeys: "{{ lookup('file', '~/.ssh/id_ed25519.pub') | split('\n') }}"
            ipconfig: {net0: {ip: dhcp}}
      loop:
        - {vmid: 201, name: app01}
        - {vmid: 202, name: app02}
```

Without the collection, the same works with `ansible.builtin.uri` (`unix_socket: /run/archmox/archmoxd.sock`, `url: http://archmoxd/api/v1/nodes/<node>/storage/local/download-url`, `status_code: [202, 409]`) and polling `GET /nodes/<node>/tasks/<upid>/status` until `status != running`.

**Accept a new node discovered on the tailnet**

```yaml
- hosts: omarchyhq
  become: true
  tasks:
    - archmox.platform.archmox_info: {gather: [pending]}
      register: info
    - archmox.platform.archmox_cluster_node:
        id: "{{ item.id }}"
        state: accepted
      loop: "{{ info.pending | selectattr('state', 'equalto', 'pending') | list }}"
      loop_control: {label: "{{ item.node }}"}
```

Prerequisite: the new node has the archmox package, `archmoxd` running, and is logged into the tailnet with tag `tag:archmox` (`tailscale up --advertise-tags=tag:archmox`, or an auth key with that tag). A fresh node accepts the invitation automatically. Otherwise approve it on that node (UI or `archmox cluster invitations`).

**Adopt existing libvirt objects (zero downtime)**: run `playbooks/adopt.yml` with `--check` first, show the plan to the user, then run it for real. Networks go first, then VMs. The XML is backed up to `/var/lib/archmox/backup/libvirt-xml/<ts>/` before anything changes.

## 7. Verifying and debugging

- `archmox api get /cluster/resources` on the node (or `archmox_info`) shows what the platform sees.
- Failed tasks: the module error contains the UPID. Read the log with `archmox task log <upid>` or `GET /nodes/<node>/tasks/<upid>/log`.
- Error `code` values to handle: `conflict` (digest/exists), `locked` (guest busy; retry later), `no_quorum` (cluster write impossible), `validation_failed` (see `fields`), `forbidden` (token lacks privileges; check `GET /access/permissions`).
- The full API contract is `api/openapi.yaml`. Field names in modules are exactly the API's JSON field names.
