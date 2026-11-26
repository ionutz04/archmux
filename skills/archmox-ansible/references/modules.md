# archmox.platform modules: arguments and examples

Common to **every** module (connection):

| Option | Default | Meaning |
|---|---|---|
| `api_socket` | `/run/archmox/archmoxd.sock` | daemon socket (run on the node with `become: true`) |
| `api_url` | unset | `https://<node>.<tailnet>.ts.net:8006`; when set the socket is not used |
| `api_token` | unset | `user@realm!tokenid=secret` (use Vault and `no_log`) |
| `validate_certs` | `true` | TLS verification for `api_url` |
| `timeout` | `600` | seconds to wait for tasks the module starts |

All modules support `check_mode` and `diff`. `changed` is computed by the server (ApplyResult) wherever possible.

---

## archmox_apply

`resources` (dict, required): ApplyRequest lists `storages networks users groups roles acl vms cts backup_jobs`. `prune` (bool, false). `owner` (str, `ansible`). Unknown list names fail. Returns `changes`.

```yaml
- archmox.platform.archmox_apply:
    resources:
      storages: [{storage: local, type: dir, path: /var/lib/archmox/storage/local, content: [images, iso]}]
      acl: [{path: /, type: group, ugid: admins, roleid: Administrator, propagate: true}]
  register: r
- ansible.builtin.debug: {msg: "{{ r.changes | rejectattr('action', 'equalto', 'noop') | list }}"}
```

## archmox_vm

| Option | Meaning |
|---|---|
| `node` | node name, default the API's node |
| `vmid` | id; omit to match by `name` / `config.name`, or allocate the next free id |
| `name` | shortcut for `config.name` |
| `state` | `present` (default), `started`, `stopped` (shutdown, hard stop after 120 s), `restarted` (stop+start, only if pending unless `force_restart`), `absent` |
| `config` | VMConfig fields, see `guest-config.md` |
| `import_from` | volid or absolute path of a cloud image, imported as the first disk; creation only |
| `owner` | `managed_by` value, default `ansible` |
| `restart_if_pending` | with `started`: full restart when changes are pending |
| `force_restart` | with `restarted`: always restart |
| `purge`, `destroy_disks` (true), `force` (true) | with `absent`: remove from ACLs/backups, delete unreferenced disks, stop a running VM first |

Returns `vmid`, `node`, `config`, `status`, `needs_restart`, `notes`.

```yaml
- archmox.platform.archmox_vm:
    vmid: 201
    state: started
    import_from: local:import/noble.img
    config:
      name: app01
      cpu: {cores: 2, type: host}
      memory: {size: 2048}
      disks: {virtio0: {volume: "local:0", discard: true}}
      nets: {net0: {model: virtio, network: default}}
      agent: {enabled: true}
      cloudinit: {user: ubuntu, sshkeys: ["{{ pubkey }}"], ipconfig: {net0: {ip: dhcp}}}
```

## archmox_ct

Same as `archmox_vm` plus `ostemplate` (required to create, e.g. `local:vztmpl/debian-13-default_amd64.tar.xz`; `config.ostemplate` works too), `password` (no_log), `ssh_public_keys` (newline separated string). `config` is CTConfig (`hostname`, `cores`, `memory`, `swap`, `rootfs`, `nets`, `features`, `onboot`, `mountpoints`).

```yaml
- archmox.platform.archmox_ct:
    vmid: 301
    state: started
    ostemplate: local:vztmpl/debian-13-default_amd64.tar.xz
    config:
      hostname: ct01
      memory: 1024
      rootfs: {volume: "local:8"}
      nets: {net0: {name: eth0, network: default, ip: dhcp}}
```

## archmox_storage

`storage` (id, required), `state` (`present`/`absent`; absent removes only the definition, never data), `type` (`dir btrfs lvmthin nfs zfspool`; required to create), `content` (list of `images rootdir iso vztmpl backup snippets import`), `path`, `nodes`, `shared`, `disabled`, `nocow`, `vgname`, `thinpool`, `server`, `export`, `options`, `pool`, `format`, `owner`.

```yaml
- archmox.platform.archmox_storage: {storage: libvirt-images, type: dir, path: /var/lib/libvirt/images, content: [images, iso], nocow: false}
- archmox.platform.archmox_storage: {storage: nfs-iso, type: nfs, server: 192.168.88.10, export: /srv/iso, content: [iso, vztmpl]}
```

## archmox_backup_job

`id` (required), `state` (`present`/`absent`; absent keeps the archives), `schedule` (systemd calendar: `daily`, `Mon..Fri 02:00`, `*-*-* 03:30`) and `storage` (content `backup`) required to create, `enabled`, `node` (run only there; default every node for its own guests), `all` + `exclude` or `vmids`, `mode` (`snapshot` = live, no downtime; `suspend`; `stop`), `compress` (`zstd gzip lzo none`), `retention` (`keep_last keep_hourly keep_daily keep_weekly keep_monthly keep_yearly`), `notes_template` (`{{guestname}} {{vmid}} {{node}}`), `protected`, `repeat_missed`, `run_now` (start once and wait), `owner`. archmoxd schedules jobs itself (no systemd timers).

```yaml
- archmox.platform.archmox_backup_job:
    id: nightly
    schedule: "*-*-* 02:30"
    storage: local
    all: true
    retention: {keep_daily: 7, keep_weekly: 4}
```

## archmox_volume

`storage`, `content` (`iso vztmpl import snippets`), `filename` (all required), `state` (`present`/`absent`), `url` (the node downloads it) or `src` (file on the node to upload), `checksum` + `checksum_algorithm` (`sha256`/`sha512`), or `checksum_url` + `checksum_name` (name in a SHA256SUMS file, default the URL basename). `node` optional. Returns `volid` (`<storage>:<content>/<filename>`). Existing filename means no change and no download. `absent` is refused while a guest uses the volume.

```yaml
- archmox.platform.archmox_volume:
    storage: local
    content: import
    filename: noble.img
    url: https://cloud-images.ubuntu.com/noble/current/noble-server-cloudimg-amd64.img
    checksum_url: https://cloud-images.ubuntu.com/noble/current/SHA256SUMS
    checksum_name: noble-server-cloudimg-amd64.img
```

## archmox_network

`id` (required), `node`, `state`, `type` (`bridge bond vlan libvirt`; required to create), `autostart`, `comments`, `bridge_ports`, `vlan_aware`, `stp`, `slaves`, `bond_mode`, `bond_xmit_hash_policy`, `vlan_raw_device`, `vlan_id`, `method` (`static dhcp manual`), `cidr`, `gateway`, `cidr6`, `gateway6`, `mtu`, `libvirt` (dict: `forward` nat/route/isolated/open, `bridge`, `cidr`, `dhcp_range: [start, end]`), `apply` (bool, false), `confirm_timeout` (60), `owner`. Returns `changes`, `applied`.

- libvirt networks take effect immediately. Bridge/bond/VLAN changes stay pending until `apply: true` (or `archmox network apply` in the UI/CLI); apply auto-reverts unless confirmed, the module confirms when it still reaches the API.
- `state: absent` is refused while guests use the network and is pending until applied.

```yaml
- archmox.platform.archmox_network:
    id: lab
    type: libvirt
    autostart: true
    libvirt: {forward: isolated, bridge: virbr-lab, cidr: 192.168.150.1/24, dhcp_range: [192.168.150.10, 192.168.150.200]}
```

## archmox_user

`userid` (`name@realm`; realms `pam`, `local`, `tailscale`), `state`, `enable`, `groups` (complete list; missing groups are created), `firstname`, `lastname`, `email`, `comment`, `expire` (RFC 3339), `password` (no_log, `local` realm), `update_password` (`on_create` default / `always`), `owner`. Tailnet users are written `login@tailscale` (e.g. `bob@example.com@tailscale`).

## archmox_acl

`path`, `type` (`user group token`), `ugid`, `roleid` (all required), `propagate` (true), `state`. Roles: Administrator, NoAccess, Auditor, VMAdmin, VMPowerUser, VMUser, DatastoreAdmin, DatastoreUser, NetworkAdmin, NetworkUser, NodeAdmin, ClusterAdmin, UserAdmin (custom roles via `archmox_apply` `roles:`). Paths: `/`, `/vms`, `/vms/<vmid>`, `/storage/<id>`, `/network/<node>`, `/nodes/<node>`, `/cluster`, `/access`. A changed `propagate` updates the entry.

## archmox_token

`userid`, `tokenid` (required), `state`, `comment`, `expire`, `privsep` (true: effective rights = token ACL intersect user ACL), `rotate` (delete and recreate). Returns `secret: {full_tokenid, value}` **only when created**, and `token`. Give the token rights with `archmox_acl` `type: token`, `ugid: user@realm!tokenid`.

## archmox_cluster_node

`name` or `id`, `state` (`accepted` default, `rejected`, `unrejected`, `absent`), `role` (`auto voter nonvoter`), `force` (remove with guests), `wait_for_pending` (seconds; rescans discovery every 5 s). A node that is already a member is unchanged. Not found fails with `not_found`: check that archmoxd runs there, the tag, and tcp/8007.

## archmox_adopt

`kind` (`vm network`), `name` (libvirt name) required, `node`, `state` (`present`=adopt, `absent`=release), `vmid`, `create_storage`, `handover_autostart` (default false: libvirt keeps autostart). Check mode returns `plan` and `blockers`; adoption with a `blocker` issue fails. Idempotent (already adopted = no change).

## archmox_info

`gather` list from `version nodes members cluster pending vms cts storages networks users groups roles acl tasks` (default `[version, nodes]`), `node` for `networks`. Returns each part as a variable. Never changes anything.

```yaml
- archmox.platform.archmox_info: {gather: [pending, vms]}
  register: info
- ansible.builtin.debug: {msg: "{{ info.pending | map(attribute='node') | list }}"}
```
