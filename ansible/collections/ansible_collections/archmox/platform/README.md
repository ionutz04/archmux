# archmox.platform

Ansible collection for archmox (AGPL-3.0-or-later). Part of the archmox repo; see `docs/WORKPLAN.md` and
`skills/archmox-ansible/SKILL.md` (the complete usage guide for humans and agents).

## Contents

| Kind | Name | Purpose |
|---|---|---|
| role | `archmox_node` | install the locally built package, write `/etc/archmox/archmox.yaml`, enable services, optional `tailscale serve` on 8006 and ufw 8007, cluster auto-accept settings, initial resources |
| module | `archmox_apply` | declarative reconcile of the whole `resources:` tree (`POST /apply`) |
| module | `archmox_vm`, `archmox_ct` | guest lifecycle (create, reconfigure, start, stop, restart, delete) |
| module | `archmox_storage`, `archmox_volume` | storage definitions; ISO/template/cloud-image volumes |
| module | `archmox_backup_job` | scheduled backup jobs (schedule, selection, mode, retention, notes, protection; optional run now) |
| module | `archmox_network` | bridges, bonds, VLANs, libvirt networks (apply with auto-revert) |
| module | `archmox_user`, `archmox_acl`, `archmox_token` | users, permissions, API tokens |
| module | `archmox_cluster_node` | accept/reject/remove cluster nodes |
| module | `archmox_adopt` | adopt existing libvirt VMs/networks in place (check mode = plan) |
| module | `archmox_info` | read-only facts |

All modules are idempotent, support check mode (server-side `dry_run`) and diff mode.

## Connection

Run the tasks **on the node with `become: true`**: the modules use the daemon socket
`/run/archmox/archmoxd.sock` and the daemon identifies root by SO_PEERCRED (no token). Alternatively set
`api_url: https://<node>.<tailnet>.ts.net:8006` and `api_token: user@realm!id=secret`.

## Running and testing

Nothing is installed on the workstation; Ansible runs from a container:

```sh
ansible/run.sh -K --check --diff playbooks/site.yml
ansible/test.sh            # unit tests (fake daemon), yamllint, syntax checks, ansible-test sanity
```
