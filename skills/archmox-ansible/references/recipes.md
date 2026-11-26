# Recipes

All tasks run on the node with `become: true`. Run every playbook with `ansible/run.sh -K --check --diff <playbook>` first. Ready-made versions live in `ansible/playbooks/`.

## 1. Install archmox on a node (first node)

```sh
cd packaging && makepkg -f          # builds packaging/archmox-0.1.0-1-x86_64.pkg.tar.zst (no install)
ansible/run.sh -K --check --diff playbooks/site.yml
ansible/run.sh -K playbooks/site.yml
ansible/run.sh -K -e archmox_serve_enabled=true playbooks/site.yml   # only when the user agreed to publish the UI
```

`site.yml` picks the newest `packaging/archmox-*.pkg.tar.zst` (override with `-e archmox_pkg_file_override=/work/packaging/<file>`). The UI then answers on `https://<node>.<tailnet>.ts.net:8006` (tailscale serve, own port only).

## 2. Add a new node (plug and play)

Prerequisites (once): the tailnet policy has `tag:archmox` in `tagOwners` and allows `tcp:8006` (users) and `tcp:8007` (between tagged nodes); you have a reusable or ephemeral auth key that may advertise the tag. Put the node under `archmox_extra` in the inventory.

```sh
ansible/run.sh -K --check -e new_node=node2 playbooks/add-node.yml
ansible/run.sh -K -e new_node=node2 -e @secrets.yml playbooks/add-node.yml     # secrets.yml: archmox_tailscale_authkey (Vault)
```

What it does:

```yaml
- hosts: "{{ new_node }}"
  become: true
  vars: {archmox_cluster_open_port: true}          # ufw: allow 8007 on tailscale0 (only that rule)
  roles: [archmox.platform.archmox_node]           # package, config, units, tailnet login with tag if a key is given

- hosts: archmox_primary
  become: true
  tasks:
    - community.general.ufw: {rule: allow, direction: in, interface: tailscale0, port: "8007", proto: tcp, comment: archmox cluster}
    - archmox.platform.archmox_cluster_node:
        name: "{{ new_node }}"
        wait_for_pending: 180                      # discovery runs every 30 s
        timeout: 600
    - archmox.platform.archmox_info: {gather: [members]}
      register: info
```

A fresh node accepts the invitation automatically (`archmox_accept_invitations: fresh`). To skip the explicit accept set `archmox_auto_accept: "tag:archmox"` (or `all`) on the primary in its role vars. A node that already has guests with VMIDs that collide is reported `incompatible` with the conflicting ids.

## 3. Two VMs from a cloud image with cloud-init on the default network

```yaml
- hosts: archmox_primary
  become: true
  vars:
    pubkey: "{{ lookup('ansible.builtin.file', '~/.ssh/id_ed25519.pub') }}"
  tasks:
    - name: Cloud image, downloaded once
      archmox.platform.archmox_volume:
        storage: local
        content: import
        filename: noble.img
        url: https://cloud-images.ubuntu.com/noble/current/noble-server-cloudimg-amd64.img
        checksum_url: https://cloud-images.ubuntu.com/noble/current/SHA256SUMS
        checksum_name: noble-server-cloudimg-amd64.img

    - name: VMs
      archmox.platform.archmox_vm:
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
          cloudinit:
            user: ubuntu
            sshkeys: ["{{ pubkey }}"]
            ipconfig: {net0: {ip: dhcp}}
      loop:
        - {vmid: 201, name: app01}
        - {vmid: 202, name: app02}
      loop_control: {label: "{{ item.name }}"}
```

The `local` storage must list `import` in `content` (declare it with `archmox_storage` first if not). To change a VM later (memory, cores), edit `config` and rerun: the result shows `needs_restart: true`; add `restart_if_pending: true` to apply it.

## 4. Container

```yaml
- archmox.platform.archmox_volume: {storage: local, content: vztmpl, filename: debian-13-default_amd64.tar.xz, url: "<template url>"}
- archmox.platform.archmox_ct:
    vmid: 301
    state: started
    ostemplate: local:vztmpl/debian-13-default_amd64.tar.xz
    ssh_public_keys: "{{ pubkey }}"
    config:
      hostname: ct01
      cores: 2
      memory: 1024
      rootfs: {volume: "local:8"}
      nets: {net0: {name: eth0, network: default, ip: dhcp}}
      features: {nesting: true}
```

## 5. Storage

```yaml
- archmox.platform.archmox_storage:          # new, managed directory (nodatacow automatic on btrfs)
    storage: local
    type: dir
    path: /var/lib/archmox/storage/local
    content: [images, rootdir, iso, vztmpl, backup, snippets, import]
- archmox.platform.archmox_storage:          # existing directory with CoW images: do not chattr
    storage: libvirt-images
    type: dir
    path: /var/lib/libvirt/images
    content: [images, iso]
    nocow: false
- archmox.platform.archmox_storage:
    storage: nfs-iso
    type: nfs
    server: 192.168.88.10
    export: /srv/iso
    content: [iso, vztmpl]
```

## 6. Network

```yaml
- archmox.platform.archmox_network:          # libvirt NAT/isolated network, effective immediately
    id: lab
    type: libvirt
    autostart: true
    libvirt: {forward: nat, bridge: virbr-lab, cidr: 192.168.150.1/24, dhcp_range: [192.168.150.10, 192.168.150.200]}
- archmox.platform.archmox_network:          # host-only bridge, no physical port
    id: vmbr1
    type: bridge
    autostart: true
    method: static
    cidr: 10.10.10.1/24
    apply: true
```

Do not add `bridge_ports: [enp86s0]` on omarchyhq (user decision: VMs stay on NAT networks; bridging the uplink can cut the workstation off). Use `--check --diff` and keep an out-of-band way in if you ever do it on another host.

## 7. Users, groups, ACLs, token

```yaml
- archmox.platform.archmox_apply: {resources: {groups: [{groupid: operators}]}}
- archmox.platform.archmox_user: {userid: "alice@pam", enable: true, groups: [operators]}
- archmox.platform.archmox_user: {userid: "bob@example.com@tailscale", groups: [operators]}
- archmox.platform.archmox_acl: {path: /vms, type: group, ugid: operators, roleid: VMUser}
- archmox.platform.archmox_acl: {path: /storage/local, type: group, ugid: operators, roleid: DatastoreUser}
- archmox.platform.archmox_token: {userid: "alice@pam", tokenid: automation}
  register: tok
  no_log: true
- ansible.builtin.copy:
    content: "{{ tok.secret.full_tokenid }}={{ tok.secret.value }}"
    dest: /root/.archmox-token
    mode: "0600"
  when: tok.secret is defined
  no_log: true
```

Administrators come from `archmox_tailscale_users` in the role (tailnet login to roles); there are no automatic accounts for other tailnet users.

## 8. Adopt existing libvirt objects (zero downtime)

```sh
ansible/run.sh -K --check playbooks/adopt.yml     # prints the plan: disks, NICs, preserved elements, blockers
ansible/run.sh -K playbooks/adopt.yml             # networks first, then ubuntu2204 as VMID 100
```

The libvirt XML is backed up to `/var/lib/archmox/backup/libvirt-xml/<timestamp>/` first. The guest keeps running and libvirt keeps autostart (`handover_autostart` stays false). Roll back with `archmox_adopt` `state: absent` (release).

## 9. Whole desired state in one task

```yaml
- archmox.platform.archmox_apply:
    owner: ansible
    prune: false          # true deletes ansible-owned objects that are not listed here
    resources:
      storages: [...]
      networks: [...]
      vms:
        - {vmid: 201, node: omarchyhq, name: app01, cpu: {cores: 2, type: host}, memory: {size: 2048}}
```

`archmox_apply` cannot import a cloud image or start a guest: use `archmox_vm` for those.

## 10. Without the collection

```yaml
- ansible.builtin.uri:
    url: http://archmoxd/api/v1/nodes/omarchyhq/storage/local/download-url
    method: POST
    unix_socket: /run/archmox/archmoxd.sock
    body_format: json
    body: {url: "https://...", filename: noble.img, content: import}
    status_code: [202, 409]
```

Then poll `GET /api/v1/nodes/<node>/tasks/<upid>/status` until `status != running`.
