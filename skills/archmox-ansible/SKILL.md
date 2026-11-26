---
name: archmox-ansible
description: Write, run and debug Ansible playbooks for archmox, the Proxmox-like virtualization platform for Arch Linux (libvirt/QEMU VMs, LXC containers, Tailscale-only web UI, Raft cluster). Use when asked to install or add an archmox node or cluster member, create or change archmox VMs (cloud-init, cloud images, ISO), containers, storages, networks or bridges, users, groups, ACLs or API tokens, adopt existing libvirt VMs or networks, publish the UI with tailscale serve on 8006, accept discovered nodes, or run the archmox.platform collection (archmox_apply, archmox_vm, archmox_ct, archmox_storage, archmox_volume, archmox_network, archmox_user, archmox_acl, archmox_token, archmox_cluster_node, archmox_adopt, archmox_backup_job, archmox_info, role archmox_node) from the ansible/run.sh Docker runner. Also use for archmox.yaml resources, declarative apply, inventory layout and the pitfalls (Tailscale tag, serve port, Docker coexistence, btrfs nodatacow, ufw SSH rate limit).
license: AGPL-3.0-or-later
compatibility: Needs the archmox repo (ansible/ directory with the archmox.platform collection) and Docker on the workstation. Ansible itself runs in a container (ansible-core 2.20); nothing is installed on the host. Target nodes run Arch Linux with the archmox package.
metadata:
  project: archmox
  api: /api/v1 (api/openapi.yaml)
  collection: archmox.platform 0.1.0
---

# Writing Ansible for archmox

archmox is managed **declaratively**: describe resources, the daemon reconciles them. Every module is idempotent (a second run reports `changed: false`), supports check mode (`--check` runs a server side dry run and shows the planned changes) and diff mode (`--diff`).

Detail lives in `references/` (read the one you need):

| File | Content |
|---|---|
| `references/modules.md` | every module: arguments, return values, examples |
| `references/guest-config.md` | VMConfig / CTConfig field cheat-sheet (disks, nets, cloud-init, boot, features) |
| `references/recipes.md` | add a node, VM from cloud image, container, network, storage, users and ACLs, adopt, declarative apply |
| `references/pitfalls.md` | Tailscale tag, serve port, Docker coexistence, btrfs nodatacow, ufw, host safety rules |

## 1. Ground rules (read first)

1. **Run Ansible from the container**, never install it on the host: `ansible/run.sh [-K] [--check --diff] playbooks/<file>.yml`. It builds the `archmox-ansible` image on first use, mounts the repo at `/work` (so paths inside playbooks are `/work/...`), forwards your SSH agent, and uses `ansible/inventory.yml`. `ansible/run.sh --shell` gives a shell, `ansible/run.sh --test` runs the collection tests. `-K` prompts for the sudo password.
2. **Always `--check --diff` first**, show the planned changes, then run for real. Mandatory for networks, adoption, deletion and anything on `omarchyhq` (a live workstation).
3. Target nodes with `become: true`. The modules run **on the node** and talk to the daemon unix socket `/run/archmox/archmoxd.sock` as root (identity by SO_PEERCRED, no token). Members of group `archmox` can use the socket too but are limited by ACLs. Remote alternative: `api_url: https://<node>.<tailnet>.ts.net:8006` + `api_token: "user@realm!tokenid=secret"` (secret in Ansible Vault).
4. Never touch, from playbooks: libvirt guests/networks you were not asked about (`ubuntu2204` is VMID 100, `default` and `sportradar` networks), Docker, ufw rules other than the one archmox cluster rule, NetworkManager connections not named `archmox-*`, `tailscale up/set/serve reset` on a node that is already logged in. See `references/pitfalls.md`.
5. Prefer **`archmox_apply`** for a whole desired state; use `archmox_vm`/`archmox_ct` when you need power states, cloud images (`import_from`), restart handling or per-object results.
6. Use FQCN `archmox.platform.<name>`. Pin VMIDs (100 to 999999999, shared by VMs and containers) so reruns are idempotent. Test guests use names `amx-test-*`, VMIDs 9000 to 9199.

## 2. Inventory layout

`ansible/inventory.example.yml` (copy to the git-ignored `ansible/inventory.yml`):

```yaml
all:
  vars:
    ansible_user: ionutz
    ansible_become: true
  children:
    archmox:                        # every archmox node
      children:
        archmox_primary:            # ONE node that is already in the cluster; accepts new nodes
          hosts:
            omarchyhq: {ansible_host: 192.168.88.55}
        archmox_extra:              # new nodes
          hosts: {}
```

`ansible/ansible.cfg` is already tuned: one multiplexed SSH connection per host (ufw rate-limits new SSH connections on the workstation), pipelining, collection path. Do not override `ssh_args`.

Useful variables: `archmox_pkg_file` (control-side path of the package, e.g. `/work/packaging/archmox-0.1.0-1-x86_64.pkg.tar.zst`), `archmox_node_name`, `archmox_serve_enabled`, `archmox_cluster_open_port`, `archmox_auto_accept`, `archmox_resources`.

## 3. Node bootstrap: role `archmox.platform.archmox_node`

Build the package first (`cd packaging && makepkg -f`; archmox is not in any repo). The role then: checks Arch, copies and `pacman -U`-installs the package if the version differs, optionally joins the tailnet **with the tag** (only if the node is not logged in and an auth key is given), writes `/etc/archmox/archmox.yaml` (validated with `archmoxd check`), enables and starts `archmoxd archmox-proxy archmox-guests`, waits for the socket, smoke-tests the API, optionally publishes the UI (`archmox-serve`, port 8006 only) and opens tcp/8007 on `tailscale0` in ufw, then applies `archmox_resources`.

```yaml
- hosts: archmox
  become: true
  roles:
    - role: archmox.platform.archmox_node
      vars:
        archmox_pkg_file: /work/packaging/archmox-0.1.0-1-x86_64.pkg.tar.zst
        archmox_serve_enabled: false          # opt in explicitly, it changes Tailscale serve state
        archmox_resources:
          storages:
            - {storage: local, type: dir, path: /var/lib/archmox/storage/local,
               content: [images, rootdir, iso, vztmpl, backup, snippets, import]}
```

| Variable | Default | Meaning |
|---|---|---|
| `archmox_pkg_file` | `""` | package to install; empty = must already be installed |
| `archmox_node_name` | short hostname, lowercase | unique node name |
| `archmox_serve_enabled` | `false` | enable `archmox-serve` (tailscale serve, **only** `archmox_serve_port`) |
| `archmox_serve_remove` | `false` | stop and disable `archmox-serve` (removes only that port) |
| `archmox_serve_port` | `8006` | 443, 8443-8445, 10000 are taken on omarchyhq |
| `archmox_cluster_open_port` | `false` | ufw: allow tcp `archmox_cluster_port` (8007) in on `tailscale0`; needed with 2+ nodes |
| `archmox_discovery_tags` | `[tag:archmox]` | tags that make nodes discoverable |
| `archmox_auto_accept` | `none` | `none`, `all` or a comma separated tag list: accept discovered nodes without a click |
| `archmox_accept_invitations` | `fresh` | what this node does with join offers: `fresh`, `always`, `never`, `cluster:<id>` |
| `archmox_tailscale_authkey` | `""` | with `archmox_tailscale_tags`: `tailscale up` for a node that is not logged in (never runs on a logged-in node) |
| `archmox_tailscale_users` | ionutz.jr@gmail.com as Administrator | tailnet login to role mapping |
| `archmox_config_extra` | `{}` | extra archmox.yaml keys, merged recursively |
| `archmox_resources` / `archmox_resources_prune` | `{}` / `false` | ApplyRequest reconciled after start (owner `ansible`) |

Plug-and-play new node: `playbooks/add-node.yml` (see `references/recipes.md`).

## 4. The declarative model (`archmox_apply`)

The body is an **ApplyRequest**, the same schema as the `resources:` section of `archmox.yaml` and `POST /api/v1/apply`. Lists: `storages`, `networks`, `users`, `groups`, `roles`, `acl`, `vms`, `cts`, `backup_jobs`.

- Objects are matched by id: `storage`, `node`+`id` (network), `userid`, `groupid`, `roleid`, ACL `path+type+ugid+roleid`, `vmid`.
- **Partial semantics:** only the fields you give are compared and changed; omitted fields stay. To clear a field send its explicit empty value (`[]`, `""`).
- `owner` (default `ansible`) is written to `managed_by`. `prune: true` deletes only objects whose `managed_by` equals `owner` and that you did not list; hand-made objects and the config file's objects are never pruned.
- Check mode returns `changes: [{kind, id, action: create|update|delete|noop, fields, pending}]`; `pending: true` means it applies after a guest restart or a network apply.
- Objects created from the config file (`managed_by: config`) are reverted at the next apply if edited via API; do not fight them from Ansible, pick one owner.

```yaml
- archmox.platform.archmox_apply:
    owner: ansible
    resources:
      storages:
        - {storage: local, type: dir, path: /var/lib/archmox/storage/local,
           content: [images, rootdir, iso, vztmpl, backup, snippets, import]}
      groups: [{groupid: operators}]
      users: [{userid: "alice@pam", enable: true, groups: [operators]}]
      acl:
        - {path: /vms, type: group, ugid: operators, roleid: VMUser, propagate: true}
```

## 5. Modules at a glance

All accept the connection options `api_socket` (default `/run/archmox/archmoxd.sock`), `api_url`, `api_token`, `validate_certs`, `timeout` (task wait, seconds, default 600). Full argument tables: `references/modules.md`.

| Module | Purpose | Key arguments |
|---|---|---|
| `archmox_apply` | reconcile any resources | `resources`, `prune`, `owner` |
| `archmox_vm` | VM lifecycle | `vmid`/`name`, `node`, `state` (present, started, stopped, restarted, absent), `config`, `import_from`, `restart_if_pending`, `purge` |
| `archmox_ct` | container lifecycle | as VM plus `ostemplate`, `password`, `ssh_public_keys` |
| `archmox_storage` | storage definition | `storage`, `type`, `content`, `path`, `nocow`, NFS/LVM fields, `state` |
| `archmox_volume` | ISO, template, cloud image, snippet | `storage`, `content`, `filename`, `url`/`src`, `checksum`/`checksum_url`, `state` |
| `archmox_network` | bridge, bond, VLAN, libvirt network | `id`, `type`, `cidr`, `bridge_ports`, `libvirt`, `apply`, `state` |
| `archmox_user` | user | `userid`, `enable`, `groups`, `password`, `state` |
| `archmox_acl` | one ACL entry | `path`, `type`, `ugid`, `roleid`, `propagate`, `state` |
| `archmox_token` | API token (secret returned once) | `userid`, `tokenid`, `rotate`, `state` |
| `archmox_cluster_node` | accept/reject/remove nodes | `name`/`id`, `state`, `wait_for_pending`, `role` |
| `archmox_adopt` | adopt libvirt VM/network in place | `kind`, `name`, `vmid`, `state` (check mode = plan) |
| `archmox_backup_job` | scheduled backup job | `id`, `schedule`, `storage`, `vmids`/`all`, `mode`, `retention`, `run_now`, `state` |
| `archmox_info` | read-only facts | `gather: [version, nodes, members, cluster, pending, vms, cts, storages, networks, users, groups, roles, acl, tasks]` |

Behaviors to remember:

- `archmox_vm`/`archmox_ct` find the guest by `vmid`, else by name on the node; with neither a stored id nor a match, a new id is allocated. Existing guests are reconciled through the server diff; new ones are created with the real create call (so `import_from`, `ostemplate`, start-after-create work). `state: started` on an existing guest starts it; hardware changes on a running guest become **pending** (`needs_restart: true` in the result): use `state: restarted` or `restart_if_pending: true` to apply them with a full stop and start (a guest-internal reboot does not apply them).
- Disk volume `"<storage>:<GiB>"` allocates a new disk when the slot is new; `"<storage>:0"` with `import_from` takes the size from the image. Existing slots are not re-allocated.
- Container `password`/`ssh_public_keys` are applied at creation only. `archmox_user.password` is write-only: sent on create only (`update_password: always` forces it, and then every run reports a change). The VM `cloudinit.password` is write-only too and cannot be compared; prefer `sshkeys`.
- `archmox_token` returns `secret.value` only on the run that creates the token; always `no_log: true`.
- `archmox_volume` is idempotent by filename: if it exists nothing is downloaded again.
- `archmox_network` with `apply: true` applies **all** pending bridge/bond/VLAN changes of the node with auto-revert, then confirms. Never put a physical uplink (`enp86s0`, `wlo1`) into a bridge on omarchyhq.
- `archmox_adopt` check mode returns the adoption plan; networks first, then VMs.

## 6. Recipes (full YAML in `references/recipes.md`)

Two VMs from a cloud image with cloud-init on the default NAT network (complete):

```yaml
- hosts: archmox_primary
  become: true
  vars:
    pubkey: "{{ lookup('ansible.builtin.file', '~/.ssh/id_ed25519.pub') }}"
  tasks:
    - archmox.platform.archmox_volume:          # needs "import" in the storage's content list
        storage: local
        content: import
        filename: noble.img
        url: https://cloud-images.ubuntu.com/noble/current/noble-server-cloudimg-amd64.img
        checksum_url: https://cloud-images.ubuntu.com/noble/current/SHA256SUMS
        checksum_name: noble-server-cloudimg-amd64.img
    - archmox.platform.archmox_vm:
        vmid: "{{ item.vmid }}"
        state: started
        import_from: local:import/noble.img
        config:
          name: "{{ item.name }}"
          cpu: {cores: 2, type: host}
          memory: {size: 2048}
          disks: {virtio0: {volume: "local:0", discard: true}}
          nets: {net0: {model: virtio, network: default}}
          agent: {enabled: true}
          cloudinit: {user: ubuntu, sshkeys: ["{{ pubkey }}"], ipconfig: {net0: {ip: dhcp}}}
      loop: [{vmid: 201, name: app01}, {vmid: 202, name: app02}]
      loop_control: {label: "{{ item.name }}"}
```

- Add a new node (plug and play): `playbooks/add-node.yml -e new_node=node2` (installs, joins the tailnet with the tag if given a key, opens 8007, accepts the node, verifies membership).
- Two VMs from a cloud image with cloud-init on the `default` NAT network: `playbooks/vms.yml` (`archmox_volume` content `import`, then `archmox_vm` with `import_from`, `cloudinit`, `nets.net0.network: default`).
- Container: `playbooks/containers.yml`. Storage and networks: `playbooks/storage-network.yml`. Users, ACLs, tokens: `playbooks/access.yml`. Adoption: `playbooks/adopt.yml` (`--check` first).
- Every name in `vms.yml`, `containers.yml`, `storage-network.yml` and `access.yml` is a play variable, so `-e @file` can point them elsewhere. `ansible/tests/e2e/throwaway.yml` points them at throwaway objects (VMIDs 9010/9110, `amxtest*`/`amxtbr*`) and `ansible/tests/e2e/cleanup.yml` removes them again; the live E2E run used exactly that (`docs/E2E-REPORT.md`). Never run the examples unmodified on omarchyhq: their defaults redefine the existing `local` and `libvirt-images` storages.

## 7. Verify and debug

- `archmox_info` (or `archmox api get /cluster/resources` on the node) shows what the platform sees; `archmox task log <upid>` shows a failed task.
- Module failure fields: `msg`, `code`, `status`, `fields`. Codes: `conflict` (exists/digest), `locked` (guest busy, retry), `no_quorum`, `validation_failed` (see `fields`), `forbidden` (token lacks privileges), `unreachable` (daemon not running, or the task was not run with `become` on the node), `task_failed` (read the task log), `not_found`.
- Syntax and unit checks of the collection: `ansible/run.sh --test`.
- The wire contract is `api/openapi.yaml`; module option names equal the API's JSON field names.
