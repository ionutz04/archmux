# VM and container config cheat-sheet

Field names are exactly the API's JSON names (`api/openapi.yaml` schemas `VMConfig`, `CTConfig`). Put them under `config:` of `archmox_vm` / `archmox_ct` (or in `vms:` / `cts:` of `archmox_apply`, together with `vmid`/`node`).

## VMConfig

```yaml
config:
  name: web01
  description: "text"
  tags: [web, prod]
  ostype: l26                    # l26 | win10 | win11 | other
  machine: q35                   # pinned to a versioned machine type on create
  bios: ovmf                     # seabios | ovmf
  efidisk: {volume: "local:1"}   # with ovmf
  secureboot: false
  tpm: {version: "2.0", volume: "local:1"}     # Windows 11 (swtpm)
  cpu: {sockets: 1, cores: 4, type: host}      # type: host | x86-64-v3 | named model; limit, units, flags optional
  memory: {size: 4096, balloon: 1024}          # MiB; shared: true for virtiofs; hugepages
  disks:                                       # slots virtio0.., scsi0.., sata0.., ide0..
    virtio0: {volume: "local:32", discard: true, iothread: true, cache: none}
    sata0:   {volume: "local:iso/debian-13.iso", media: cdrom}
  nets:
    net0: {model: virtio, network: default}    # model: virtio | e1000 | e1000e | vmxnet3 | rtl8139; mac, tag, mtu, rate, firewall
  display: {type: std}                         # std | virtio | qxl | serial0 | none
  agent: {enabled: true}
  boot: {order: [virtio0, sata0], onboot: false, startup: {order: 2, up: 30, down: 60}}
  cloudinit:
    user: ubuntu
    sshkeys: ["ssh-ed25519 AAAA... me@laptop"]
    ipconfig: {net0: {ip: dhcp}}               # or {ip: 10.0.0.5/24, gw: 10.0.0.1}
    nameserver: 1.1.1.1
    searchdomain: lan
    user_data: ""                              # raw cloud-init user-data (advanced)
  protection: false
```

Rules:

- `disks.<slot>.volume`: `"<storage>:<GiB>"` allocates on create or when the slot is new; an existing volid (`local:100/vm-100-disk-0.qcow2`) attaches; `"<storage>:iso/<file>"` with `media: cdrom` attaches an ISO. With `import_from` use `"<storage>:0"` for the first disk (size comes from the image); grow it afterwards with the resize API.
- `nets.<slot>.network` is an archmox network id on the guest's node: a libvirt network (`default`, `sportradar`) or a bridge you defined. NAT networks need no bridge.
- Cloud-init is rendered into a NoCloud ISO (`cidata`) attached as CD-ROM and regenerated when the config changes (takes effect on next boot).
- Changes that cannot be hot-plugged are **pending** until a full stop and start: `state: restarted` or `restart_if_pending: true`.
- Disk `size` in a read config is bytes and read only; do not write it.
- Adopted guests (`libvirt.adopted`) keep their unmodeled XML (devices archmox does not know are preserved).

## CTConfig

```yaml
config:
  hostname: ct01
  ostemplate: local:vztmpl/debian-13-default_amd64.tar.xz   # create only; never stored, ignored afterwards
  description: ""
  tags: [infra]
  unprivileged: true             # default; privileged containers are discouraged
  cores: 2
  cpulimit: 0
  memory: 1024                   # MiB
  swap: 512
  rootfs: {volume: "local:8"}    # "<storage>:<GiB>" allocates
  mountpoints:
    mp0: {volume: "local:20", mp: /data, backup: true}
  nets:
    net0: {name: eth0, network: default, ip: dhcp}      # ip: dhcp | CIDR (with gw) | manual; hwaddr, tag, mtu, firewall
  nameserver: 1.1.1.1
  features: {nesting: true, keyctl: false, fuse: false, mount: "nfs;cifs"}
  onboot: false
  startup: {order: 3, up: 15}
  protection: false
```

`ostemplate` is the only way to create a container declaratively: `archmox_apply` (and the `resources.cts` section of archmox.yaml) creates a missing CT from it (unprivileged only, no host bind mounts); `archmox_ct` also takes it as its own `ostemplate` option and can set a root password and SSH keys.

Containers run as `archmox-ct@<vmid>.service`; the `lxc` and `lxcfs` packages must be installed (the archmox package depends on them). Templates come from `archmox_volume` with `content: vztmpl`.

## Backup jobs (via `archmox_apply` `backup_jobs`)

```yaml
backup_jobs:
  - {id: nightly, enabled: true, schedule: "02:00", storage: local, all: true, mode: snapshot, compress: zstd,
     retention: {keep_last: 3, keep_weekly: 4}}
```
