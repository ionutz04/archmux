# archmox architecture

Status: design baseline v1 (2026-11-26). This document is the contract for all work packages. The code contract lives in `internal/api` (wire types), `internal/server/module.go` (module and route contract), `internal/store/store.go` (store key layout) and `api/openapi.yaml` (REST). If this document and those files disagree, the code wins and this document gets fixed.

Feature IDs (VM-01, CLU-01, ...) refer to the research feature list (milestones M1 to M8).

---

## 1. Overview and goals

archmox is a Proxmox-VE-like virtualization platform for Arch Linux:

- **VMs**: QEMU/KVM through **libvirt**, with a QMP side channel only where libvirt has no API.
- **Containers**: **LXC**, driven through the `lxc-*` tools (no Incus).
- **One Go binary** `archmoxd` (privileged daemon plus an unprivileged proxy mode), a CLI `archmox`, and a React SPA embedded in the binary.
- **Tailscale-native**: the UI is reachable only on the tailnet via `tailscale serve`, login comes from Tailscale identity, and nodes find each other through Tailscale tags.
- **Plug-and-play multi-node**: every node is a working single-node cluster from the first start. A second node that runs archmox and carries `tag:archmox` shows up as *pending*, and one click (or an auto-accept policy) joins it. There is no `pvecm create`/`add`, no corosync, and no fingerprint copy-paste.
- **Declarative and Ansible-first**: `/etc/archmox/archmox.yaml` plus idempotent API operations, an `apply` endpoint, and an Ansible collection.
- **Adopt in place**: existing libvirt VMs and networks are taken over without copying disks or restarting anything.

Non-goals for M1 to M8: HA/fencing, live migration, SDN zones beyond simple bridges and VLANs, Ceph, PBS, an ISO installer. The design leaves room for them; see §7.9 for HA and migration.

## 2. Host constraints (first host: omarchyhq)

Facts from the read-only audit (2026-11-26) that shape the design:

| Fact | Consequence |
|---|---|
| libvirt 12.8 (monolithic `libvirtd`), QEMU 11.1, `ubuntu2204` running (q35 `pc-q35-11.1`, virtio qcow2 `/var/lib/libvirt/images/ubuntu2204.qcow2`, **virtiofs** share of `/home/ionutz/Nextcloud` with **memfd shared memory**, iTCO watchdog, VNC on `127.0.0.1:5900`, guest agent channel, cloud-init seed ISO on sata0) | The libvirt XML must be *merged*, never regenerated from scratch (§5.2). The VNC console proxy must support TCP-listening VNC, not only sockets. |
| libvirt networks `default` (NAT virbr0 192.168.122.0/24) and `sportradar` (NAT virbr-sr 192.168.168.0/24), both autostart | Adopted as `libvirt`-type networks (§12.1). They stay libvirt-managed. |
| libvirt storage pools `images` (`/var/lib/libvirt/images`) and `boot` | archmox does not use libvirt pools. Adoption creates a `dir` storage `libvirt-images` on that path (§15). |
| `ubuntu2204` has libvirt autostart **on**; `libvirt-guests` `ON_BOOT=start`, `ON_SHUTDOWN=shutdown` | Adoption leaves libvirt autostart alone by default (§15.4). |
| Single NVMe, LUKS2 + btrfs, zstd compression, `/var/lib/libvirt/images` **not** nodatacow | New image dirs get `chattr +C` (§11.3). Existing images stay where and as they are. |
| NetworkManager active, systemd-networkd inactive; wired `enp86s0` primary | The network backend is NetworkManager on this host (§12.2). archmox creates no bridge by default. |
| Docker 29 with FORWARD DROP; `libvirt-docker-forward.service` adds DOCKER-USER accepts for virbr0 | New archmox bridges get equivalent DOCKER-USER rules (§12.4). archmox never touches Docker's chains otherwise. |
| ufw active (rules unreadable without root), nftables service inactive | archmox's firewall is disabled by default. When enabled, it only adds its own tables (§12.5). The cluster port needs a ufw allow on `tailscale0` (§9.3). |
| Tailscale 1.104.2, node `omarchyhq` (100.123.22.5, `omarchyhq.tailf118d9.ts.net`), **untagged** (owned by ionutz.jr@gmail.com); `tailscale serve` already uses HTTPS ports **443, 8443, 8444, 8445, 10000** | archmox serves on **8006** and never runs `tailscale serve reset`. It only adds and removes its own port (§9). |
| `ionutz` in groups `libvirt`, `docker`, `wheel` | Dev agents can use `qemu:///system` without root. Root is needed for storage, network and LXC work. |
| Go **not installed** (extra has `go 1.27.3`); Node 26.12 and npm 11.20 present (npm via mise, not pacman) | Prerequisites (§20). |
| `lxc`, `lxcfs`, `swtpm`, `lvm2`, `nfs-utils` not installed | Package dependencies (§16.1). Installing them is a WP-pkg step that needs root. |

## 3. Processes, sockets and ports

```
 tailnet clients (browser, CLI --url, Ansible remote)
        │  HTTPS :8006  (TLS + identity headers by tailscaled)
        ▼
 tailscaled ── tailscale serve --https=8006 unix:/run/archmox/proxy/proxy.sock
        │
        ▼  unix, 0600 archmox:archmox (tailscaled runs as root)
 ┌─────────────────────────────┐
 │ archmoxd proxy  (user archmox, no capabilities, AF_UNIX (+localhost))  │
 │  - serves the embedded SPA                                             │
 │  - strips X-Archmox-* and Tailscale-* from clients                     │
 │  - maps Tailscale-User-* → X-Archmox-Tailscale-* (serve listener only) │
 │  - pipes /api/* incl. WebSocket/SSE to the daemon                      │
 └─────────────────────────────┘
        │  unix /run/archmox/archmoxd.sock, 0660 root:archmox
        ▼
 ┌─────────────────────────────┐        root CLI / Ansible on the node
 │ archmoxd daemon (root)      │◄────── (same socket, SO_PEERCRED identity)
 │  modules: system access cluster host storage network firewall          │
 │           vm ct adopt backup                                           │
 │  - REST API /api/v1, tasks, events, scheduler, stats collector         │
 │  - Raft store, discovery, peer listener                                │
 └──┬──────────┬───────────┬──────────────┬─────────────────────┬────────┘
    │          │           │              │                     │
 libvirt    lxc-* via   NetworkManager   nft / iptables-nft    tailscaled LocalAPI
 (go-libvirt systemctl  D-Bus or        (own tables;          (/run/tailscale/
 over unix)  archmox-   networkd files   DOCKER-USER only      tailscaled.sock,
             ct@.service                 for bridge accepts)   read-only)
    │
    └── peer listener <tailscale-ip>:8007  (TLS 1.3, mTLS between members;
         ALPN "archmox-raft/1" = Raft stream, "http/1.1"/"h2" = peer API)
```

**Why two processes from one binary (decision D1).** The network-facing HTTP parsing, static file serving and WebSocket handling run in a process with no privileges and (by default) no network access: it only talks over unix sockets. A bug there cannot touch libvirt, LXC or the host. The daemon stays root because almost everything it does needs root: libvirt system URI, LXC, mounts, chattr, nft, PAM shadow access. One binary keeps packaging and versioning trivial. This mirrors Proxmox's `pveproxy`/`pvedaemon` split with less machinery: TLS is terminated by tailscaled, and there are no worker pools.

| Endpoint | Owner | Mode / bind | Purpose |
|---|---|---|---|
| `/run/archmox/archmoxd.sock` | archmoxd (root) | 0660 root:archmox | Full API. Identity: SO_PEERCRED (uid 0 → `root@pam`, other uid → `<user>@pam`, archmox uid → trusted proxy). |
| `/run/archmox/proxy/proxy.sock` | proxy (archmox) | 0600 archmox | `tailscale serve` target. Tailscale identity headers are trusted here. |
| `127.0.0.1:8006` (optional, `listen.http`) | proxy | off by default | Local HTTP for tools. Tickets and tokens only; **Tailscale headers never trusted**. |
| `<tailscale-ip>:8007/tcp` | archmoxd | Tailscale IPs only, never 0.0.0.0 | Peer API and Raft (§7). Bound only when Tailscale is up. |
| `https://<node>.<tailnet>.ts.net:8006` | tailscaled | tailnet only | UI and API for users. |

The plain archmox user also needs read access to the daemon socket. The proxy user `archmox` is in group `archmox`. Human admins may be added to group `archmox` to use the CLI without sudo; their ACLs still apply.

## 4. Code layout and module contract

```
cmd/archmoxd/            main: subcommands daemon|proxy|routes|check|version (+ tsserve, WP-core)
cmd/archmox/             CLI entry (internal/cli)
internal/api/            wire types, errors, VolID/UPID/VMID helpers       [CONTRACT, WP-core]
internal/config/         archmox.yaml schema + defaults                     [CONTRACT, WP-core]
internal/store/          Store interface, key layout, in-memory impl        [CONTRACT, WP-core]
internal/server/         router, module contract, dispatch, peercred        [WP-core]
internal/events/         event bus (SSE source)                             [WP-core]
internal/tasks/          task manager contract                              [WP-core]
internal/apply/          declarative reconciliation registry               [WP-core]
internal/system/         /version, /events, /apply, /cluster/resources      [WP-core]
internal/host/           /nodes/{node}/... host endpoints, stats, shell     [WP-core]
internal/proxy/          archmox-proxy                                      [WP-core]
internal/cli/            CLI framework; per-area files cli/<area>.go        [WP-core + areas]
internal/auth/           Principal, privileges, roles, interfaces           [CONTRACT, WP-auth]
internal/access/         authn (peercred/tailscale/PAM/ticket/token), RBAC, /access   [WP-auth]
internal/cluster/        Raft store, discovery, join, forwarding, /cluster  [WP-cluster]
internal/tailscale/      LocalAPI client (status, whois)                    [WP-cluster]
internal/hypervisor/     VM consumer contract                               [CONTRACT, WP-vm]
internal/vm/             libvirt driver, XML merge, /qemu API, consoles     [WP-vm]
internal/qmp/            QMP side channel                                   [WP-vm]
internal/container/      CT consumer contract                               [CONTRACT, WP-ct]
internal/ct/             LXC driver, /lxc API                               [WP-ct]
internal/storage/        Plugin + Manager contract, plugins, /storage API   [WP-storage]
internal/network/        Resolver/Backend contract, NM + networkd backends  [WP-net]
internal/firewall/       nftables compiler, /firewall API                   [WP-net]
internal/adopt/          in-place adoption, /adopt API                      [WP-migrate]
internal/backup/         vzdump-like backup/restore (M7)                    [WP-backup]
web/                     React + Vite SPA; dist/ embedded via go:embed      [WP-ui]
api/openapi.yaml         REST contract                                      [all; see WORKPLAN rules]
packaging/               PKGBUILD, systemd units, sysusers, tmpfiles, pam, hooks   [WP-pkg]
ansible/                 collection archmox.platform (role + modules) + docker runner [WP-ansible]
skills/archmox-ansible/  agent skill                                        [WP-ansible]
```

### 4.1 Module contract (internal/server/module.go)

Each feature area is a `server.Module`: `Name`, `Init(ctx, *Deps)`, `Routes(Router)`, `Start`, `Stop`. Routes are declared as data:

```go
r.Add(server.Route{
    Method: "POST", Pattern: "/nodes/{node}/qemu/{vmid}/status/start",
    Perm:   server.Perm{Path: "/vms/{vmid}", Privs: []auth.Priv{auth.VMPowerMgmt}},
    NodeLocal: true,
    Handler: m.start,   // returns api.TaskRef → 202
})
```

The server does authentication, node forwarding (`NodeLocal` and `{node}` ≠ local), the permission check, JSON encoding, `problem+json` errors and the 202 for `api.TaskRef`. Modules never write responses except for `Raw` routes (WebSocket, SSE, downloads).

Cross-module dependencies are constructor-injected consumer interfaces: `storage.Manager`, `network.Resolver`, `cluster.Service`, `hypervisor.Driver`, `container.Driver`. `cmd/archmoxd/main.go` is already fully wired, so work packages don't edit it. During parallel development an accessor may return nil, and consumers must check for nil in `Init` and disable the affected routes with a log line.

Shared services in `Deps`: config, node name, store, tasks, events, RBAC checker, apply registry, logger.

### 4.2 Conventions

- Go ≥ 1.26 (built with 1.27). `gofmt`, `go vet`, `staticcheck` clean. `log/slog` for logs (journald picks up stderr).
- No cgo except PAM (`msteinert/pam`) in `internal/access`, behind build tag `pam` (default on in the PKGBUILD). Everything else is pure Go: `digitalocean/go-libvirt`, `modernc.org/sqlite` only if needed, `hashicorp/raft` + `raft-boltdb/v2`.
- JSON field names are snake_case and come from `internal/api`. Sizes are in bytes unless the name says MiB (`memory`, `swap`, `size` in `MemoryConfig` = MiB).
- Every state-changing operation that can take more than about 1 s is a task (§14).
- Idempotency: create endpoints return 409 `conflict` if the object exists. `PUT` with an unchanged body returns `changed: false`. The `apply` endpoint gives full declarative semantics (§6.3).

## 5. VM layer (WP-vm)

### 5.1 libvirt access

- `github.com/digitalocean/go-libvirt` (pure Go RPC) over `/run/libvirt/libvirt-sock`. If that is missing, `/run/libvirt/virtqemud-sock` is used, so the modular daemons work too. URI `qemu:///system`.
- The VM config in the store (`/guests/qemu/<vmid>/config`, type `api.VMConfig`) is the **source of truth**. The libvirt persistent definition is derived from it with `virDomainDefineXML`.
- Domain naming: new guests are `vm-<vmid>` (`libvirt.domain_prefix`). Adopted guests keep their name (`ubuntu2204`). The link is the archmox `<metadata>` element (namespace `https://archmox.dev/xmlns/guest/1`) plus the UUID stored in `VMConfig.libvirt.uuid`.
- libvirt events (lifecycle, device-removed, agent connect) feed the event bus and the status cache.
- Machine types are pinned on create: `q35` resolves to the newest `pc-q35-X.Y` that QEMU reports and is stored, so later QEMU upgrades don't change guest hardware (VM-27).
- Firmware: `bios: ovmf` uses libvirt firmware autoselection (`<os firmware='efi'>` with the `secure-boot` feature). The NVRAM lives on a storage volume (`efidisk`). TPM uses `<tpm model='tpm-crb'><backend type='emulator' version='2.0'/>` (swtpm managed by libvirt). The state dir is libvirt's default; `tpm.volume` is recorded for backup.

### 5.2 XML ownership and merge (the hard part)

The generator never builds XML from scratch for an existing domain. It computes `XML = merge(base, render(config))`:

- **base** is the persistent definition at the time archmox last wrote it. For adopted guests the first base is the `--inactive` XML captured at adoption, stored at `/guests/qemu/<vmid>/basexml`. For archmox-created guests it is the XML archmox itself defined.
- **Owned elements** (rendered from the config and replaced or merged): `memory`, `currentMemory`, `memoryBacking` only when `memory.shared` or `hugepages` changes, `vcpu`, `cpu` (mode, model, topology), `cputune` shares/quota, `os/type@machine`, `os` firmware/loader/nvram, `os/boot` vs per-device `<boot order>`, `features/hyperv` (ostype), `devices/disk` (matched by `target@dev` ↔ slot), `devices/interface` (matched by MAC ↔ netN), `devices/graphics[@type='vnc']`, `devices/video/model@type`, `devices/serial`+`console`, the guest-agent `channel`, `devices/tpm`, `devices/memballoon@model`, `metadata/archmox:guest`, `description`, `title`.
- **Everything else is preserved verbatim**: unknown devices (`filesystem`/virtiofs, `watchdog`, `rng`, controllers, `input`, `audio`, hostdev), `seclabel`, `clock`, `pm`, `on_*`, `resource`, and the libosinfo metadata.
- Within an owned element, unmodeled attributes and children are preserved too: `<address>`, `<alias>`, `driver@name`, `backingStore`. Matching uses keys (disk target, NIC MAC), never position.
- **Round-trip invariant (acceptance test):** `generate(parse(X), base=X)` is canonically equal to `X` for every fixture in `internal/vm/testdata/`. That covers `ubuntu2204.inactive.xml` from this host, with virtiofs, memfd and the watchdog. A no-op config save must never redefine a domain with different XML.
- Before every `virDomainDefineXML` on an adopted guest, the previous inactive XML is written to `<state_dir>/backup/libvirt-xml/<vmid>/<timestamp>.xml`. The newest 20 are kept.

### 5.3 QMP side channel

Allowed via `virDomainQemuMonitorCommand` (go-libvirt), read-only by default: `query-status`, `query-blockstats`, `query-block-jobs`, `query-version`, `human-monitor-command info *` (for the `monitor` endpoint, root only). State-changing QMP commands are forbidden unless listed here with a reason. None are allowed for M1 to M8: backup uses libvirt's `virDomainBackupBegin` (push mode) and snapshots use libvirt snapshot APIs. Each future addition must state why libvirt can't do it.

### 5.4 Consoles

- `POST /nodes/{node}/qemu/{vmid}/vncproxy` returns `{ticket, port}`. The ticket is a 60 s one-time HMAC token bound to the principal and vmid. The UI then opens `GET .../vncwebsocket?vncticket=...` (WebSocket, binary subprotocol), and the daemon connects to the VNC endpoint read from the **live** XML: a unix socket (new guests use `<graphics type='vnc'><listen type='socket'/></graphics>`) or a TCP address on localhost (adopted: `127.0.0.1:5900`). noVNC runs in the browser; there is no websockify.
- Serial console: `termproxy` returns a ticket and `.../termproxy/ws` bridges to libvirt's console stream (`virDomainOpenConsole`) for `serial0`. xterm.js runs in the UI. All terminal WebSockets (node shell, VM serial, CT console) speak one protocol (`internal/termws`, OpenAPI response `TermWebSocket`): binary frames carry terminal bytes both ways; client text frames are JSON control messages `{"type":"resize","cols":N,"rows":M}` and `{"type":"ping"}`.
- The same ticket mechanism serves the CT console (`lxc-console` via pty) and the host shell (`login` as the PAM user, root only for root@pam, privilege `Sys.Console`).
- Across nodes, the WebSocket is forwarded by the server's forwarding layer (HTTP Upgrade over the peer mTLS connection).

### 5.5 Lifecycle, pending changes, start order

- `status/start|stop|shutdown|reboot|reset|suspend|resume` are tasks (`qmstart`, ...). Shutdown waits `startup.down` or the default 180 s, then `forceStop` if requested.
- **Pending model (VM-13):** `PUT config` computes, for each changed key, whether libvirt can apply it live (disk and NIC hotplug, CD-ROM media change, memory balloon target, link state, NIC rate). Live-applicable changes are applied with `virDomainAttachDeviceFlags`/`UpdateDeviceFlags` (`LIVE|CONFIG`). The rest are written to the persistent definition only and recorded in `/guests/qemu/<vmid>/pending`. They are shown in `GET .../pending` and cleared when the guest is next cold-started. `revert` keys drop pending values.
- `boot.onboot` and `boot.startup.{order,up,down}` are honoured by `archmox node startall/stopall`, which `archmox-guests.service` runs (§16.2).
- Locks: `config.lock` is set by create/clone/snapshot/backup/adopt/migrate. Power operations don't take the lock, but they fail on `create`, `adopt`, `rollback` and `migrate`. `POST .../unlock` (root) clears a lock.

### 5.6 Needs-restart detection (VM-35)

For running guests, `/proc/<pid>/exe` is compared to `/usr/bin/qemu-system-x86_64`. A `(deleted)` suffix or a different inode sets `needs_restart`. A pacman hook triggers a re-scan after QEMU/libvirt upgrades (§16.4). archmox never restarts guests by itself.

### 5.7 Cloud-init (VM-14)

A NoCloud ISO is generated in-process (pure-Go ISO9660 writer with Rock Ridge names, `cidata` label) into `local:<vmid>/vm-<vmid>-cloudinit.iso` on the guest's first image storage and attached as a CD-ROM (`ide2` on i440fx machines; on q35, which has no IDE controller, the first free `scsi` slot on virtio-scsi, because cloud kernels such as Debian's `linux-image-cloud-amd64` have no AHCI driver and would not see a SATA seed; `sata` only when every SCSI slot is taken; or the existing seed slot for adopted guests). Slots whose target dev is already used (`scsi0` and `sata0` are both `sda`) are skipped. It is regenerated on `PUT .../cloudinit` or on start when the config hash changes. Snippet volids allow custom user/network/meta data.

## 6. Configuration file: /etc/archmox/archmox.yaml

The schema is `internal/config.Config`. A missing file means defaults (a working single node). The file is read at start and on `systemctl reload archmoxd` (SIGHUP). `archmoxd check` validates it. Unknown keys are errors (`KnownFields`).

### 6.1 Full annotated example

```yaml
version: 1

node:
  name: omarchyhq                # default: lowercased short hostname; must be unique in the cluster
  vmid_range: [100, 999999]      # range for auto-allocated VMIDs created on this node
  tags: [workstation]

paths:
  state_dir: /var/lib/archmox
  run_dir: /run/archmox

listen:
  socket: /run/archmox/archmoxd.sock
  proxy_socket: /run/archmox/proxy/proxy.sock
  http: ""                       # e.g. "127.0.0.1:8006": local HTTP, tokens/tickets only
  cluster_port: 8007             # peer port on the Tailscale IPs

tailscale:
  socket: /run/tailscale/tailscaled.sock
  serve:
    enabled: true                # archmox-serve.service publishes https://<node>.<tailnet>.ts.net:<https_port>
    https_port: 8006             # 443/8443/8444/8445/10000 are taken on omarchyhq

auth:
  tailscale:
    enabled: true
    users:                       # mapped logins become users "<login>@tailscale" (managed_by: config)
      - login: ionutz.jr@gmail.com
        roles: [Administrator]
        path: /
    autocreate: false            # true: unknown tailnet users get a user with default_roles
    default_roles: []
    app_capability: ""           # e.g. "archmox.dev/cap/archmox" (roles from tailnet policy grants)
  pam:
    enabled: true
    service: archmox             # /etc/pam.d/archmox
  ticket_lifetime: 2h

cluster:
  name: ""                       # default: first node's name
  discovery:
    enabled: true
    tags: [tag:archmox]
    interval: 30s
  auto_accept: none              # none | all | comma-separated tags ("tag:archmox-prod")
  join:
    accept_invitations: fresh    # fresh | always | never | cluster:<id>[,<id>]
  max_voters: 5

libvirt:
  uri: qemu:///system
  socket: ""                     # auto: libvirt-sock, then virtqemud-sock
  domain_prefix: vm-
  backup_dir: /var/lib/archmox/backup/libvirt-xml

lxc:
  path: /var/lib/lxc
  template_index: https://images.linuxcontainers.org/meta/1.0/index-system

network:
  backend: auto                  # auto | networkmanager | networkd
  apply_timeout: 120s            # auto-revert unless confirmed
  docker_compat: auto            # auto | on | off (DOCKER-USER accepts for archmox bridges)
  ufw_allow_bridges: true        # ufw allow in on <bridge> for bridges/libvirt networks archmox creates (§12.4)

firewall:
  enabled: false
  management_cidrs: [100.64.0.0/10, fd7a:115c:a1e0::/48]

tasks:
  max_workers: 8
  keep_for: 720h

log:
  level: info

# Declarative resources, reconciled at start and on `archmox config apply`.
# Same schema as POST /api/v1/apply (api.ApplyRequest); owner defaults to "config".
resources:
  prune: false
  storages:
    - storage: local
      type: dir
      path: /var/lib/archmox/storage/local
      content: [images, rootdir, iso, vztmpl, backup, snippets, import]
      # nocow: auto (true on btrfs)
    - storage: libvirt-images
      type: dir
      path: /var/lib/libvirt/images
      content: [images, iso]
      nocow: false               # existing CoW files; don't chattr
  networks: []                   # e.g. a bridge (see §12.3); libvirt networks come from adoption
  users:
    - userid: ionutz@pam
      enable: true
      groups: [admins]
  groups:
    - groupid: admins
  acl:
    - {path: /, type: group, ugid: admins, roleid: Administrator, propagate: true}
```

### 6.2 Scope of the file in a cluster

Node keys (`node`, `paths`, `listen`, `tailscale`, `libvirt`, `lxc`, `network`, `log`, `tasks`) are per node. `auth`, `cluster` and `resources` describe cluster-wide state. They are applied to the replicated store by whichever node reads them. Rules:

1. Resources applied from a file get `managed_by: config`. API edits to such objects are allowed but get reverted at the next apply, and the UI shows a "managed by config" badge.
2. In a multi-node cluster, keep cluster-wide sections identical on all nodes (Ansible does this), or set them on one node only. Applying is idempotent, so identical files converge.
3. `prune: true` deletes only objects with `managed_by` equal to the owner.

### 6.3 Declarative apply (POST /api/v1/apply)

Body `api.ApplyRequest`: lists of storages, networks, users, groups, roles, acl, vms, cts, backup_jobs, plus `dry_run`, `prune` and `owner`. The engine (`internal/apply`) calls each module's `Reconciler` in `Order()` and returns `api.ApplyResult{changed, changes[]}`. A dry run has no side effects and returns the same change list. This is the backbone of the Ansible modules (`check_mode` = `dry_run`, `changed` = `result.changed`).

Partial semantics: a field omitted from a desired object is left unchanged. To clear a field, send its explicit empty value (`[]`, `""`) when the type allows, or use the resource's own endpoint with `delete: [keys]`.

## 7. Cluster and discovery (WP-cluster)

### 7.1 Decision D2: embedded Raft (hashicorp/raft) over Tailscale

| Option | Verdict |
|---|---|
| Corosync + pmxcfs-like FS (Proxmox) | AUR-only packages, a C FUSE filesystem to write, and strict manual join. Rejected. |
| Simple leader model (one primary holds the DB, others cache) | Easy at first, but needs hand-written failover, split-brain rules and manual promotion. Rejected. |
| etcd / dqlite / rqlite as external services | Extra daemons and operations work. Rejected. |
| **hashicorp/raft embedded in archmoxd** | Mature (Consul, Nomad, Vault), pure Go, one binary. A single-voter bootstrap makes one node trivial. Membership changes (`AddVoter`, `AddNonvoter`, `RemoveServer`) map directly to accept and remove. **Chosen.** |

Tailscale provides the authenticated, encrypted network and stable per-node IPs. Raft and peer API traffic still uses mTLS with cluster-issued certificates, so a compromised tailnet ACL alone cannot inject Raft messages (defense in depth).

### 7.2 What is replicated

- **Replicated (Raft FSM):** everything under the store key layout in `internal/store/store.go`, including cluster info and members, the VMID index, guest configs, pending changes and base XML, storage definitions, network definitions (keyed by node), firewall, access (users, groups, roles, ACL, token hashes, ticket keys), backup jobs, and the CA.
- **Node-local (never replicated):** tasks and logs, stats/RRD, runtime status caches, node identity (`node.json`), the node TLS key, discovery cache, and Raft's own log.
- Every node holds a full FSM copy. Reads are local. Writes are forwarded to the leader (`raft.Apply` on the leader, an internal peer RPC from followers).

FSM: an in-memory `map[key]Entry` with a global revision. Commands are JSON `{op: put|delete|txn, ops: [...], expect_rev}`. Snapshots are a JSON-lines dump. Storage is `raft-boltdb/v2` (`<state_dir>/cluster/raft/raft.db`) plus a file snapshot store (keep 3).

### 7.3 Single node (the default)

On first start the daemon:
1. Creates `node.json` (`id` UUIDv4, `name`).
2. Creates the cluster CA (ECDSA P-256, 10 years) and the node certificate (CN = node id, SAN = node name, Tailscale IPs and DNS name; 1 year with automatic renewal).
3. Bootstraps Raft with itself as the only voter. The server ID is the node id; the address is `<tailscale-ipv4>:8007`, or `127.0.0.1:8007` when Tailscale is down.
4. Writes `/cluster/info` (`cluster_id` UUID, `name`) and `/cluster/nodes/<self>`.
5. Seeds the built-in defaults: `local` storage, root@pam implicit superuser, and the built-in roles (code-defined, not stored).

The UI shows "Datacenter (single node)". Cluster widgets appear once a pending node is discovered. If the node's address changes while it is the only member (Tailscale comes up later, or its IP changes), the daemon calls `raft.RecoverCluster` with the new address at startup. That is safe with one voter.

### 7.4 Discovery

Every member runs the discovery loop. Only the leader acts on results.

1. Every `discovery.interval` (30 s), and on IPN bus changes later, read `GET /localapi/v0/status`. Candidates are peers that are online, have any tag in `cluster.discovery.tags`, and are not members.
2. Probe `GET https://<peer-ip>:8007/peer/v1/hello` (TLS. Hello needs no client cert, and the candidate's self-signed cert is pinned by the fingerprint it returns). The response is `{node_id, node, version, protocol, cluster_id, cluster_name, fresh, guests: [vmid...], fingerprint}`.
3. Cross-check with `GET /localapi/v0/whois?addr=<peer-ip>:8007`: the WhoIs node must carry the discovery tag. Tailscale (WireGuard keys) authenticates the source IP, so no node can impersonate another's tailnet IP.
4. The leader keeps the pending list in memory and publishes `cluster.pending` events. Rejections persist in `/cluster/rejected/<node_id>`. Followers answer `GET /cluster/pending` by forwarding to the leader.
5. Pending states: `pending`, `joining`, `await_consent` (the candidate wants local approval), `incompatible` (protocol mismatch, name clash, VMID conflict; `reason` says which), `rejected`.

### 7.5 Join handshake

```
 Admin/UI or auto_accept         Leader A (member)                         Candidate B
        │ POST /cluster/pending/{B}/accept │                                     │
        │ ────────────────────────────────►│ checks: protocol, name unique,      │
        │                                  │ B.guests ∩ VMID index = ∅           │
        │                                  │ task "clusterjoin"                  │
        │                                  │ POST /peer/v1/join-offer  (mTLS-A)  │
        │                                  │ {offer_id, cluster_id, name,        │
        │                                  │  ca_cert, join_secret(32B, 10 min), │
        │                                  │  leader_addr, leader_fp}            │
        │                                  │ ───────────────────────────────────►│ WhoIs(A) has tag?  policy:
        │                                  │                                     │  fresh  → accept if B is fresh
        │                                  │                                     │  always → accept
        │                                  │                                     │  never  → Invitation, UI on B
        │                                  │                                     │  cluster:<ids> → accept if listed
        │                                  │◄─────── 202 {accepted|await_consent}│
        │                                  │                                     │ (on accept) CSR with node key
        │                                  │◄─── POST /peer/v1/join (TLS)        │
        │                                  │     {offer_id, join_secret, csr,    │
        │                                  │      node info, guest index}        │
        │                                  │ sign cert; Txn: /cluster/nodes/B +  │
        │                                  │  /cluster/vmids/* for B's guests    │
        │                                  │ raft.AddNonvoter(B) (or AddVoter)   │
        │                                  │ ───── 200 {node_cert, ca, peers} ──►│ stop own Raft, move dir to
        │                                  │                                     │ cluster/raft.pre-join-<ts>,
        │                                  │                                     │ start Raft (no bootstrap),
        │                                  │                                     │ catch up via snapshot,
        │                                  │                                     │ re-put own node-scoped docs
        │                                  │                                     │ (guest configs, networks,
        │                                  │◄──── forwarded writes ──────────────│  node-restricted storages)
        │  event cluster.member            │ voter rebalance                     │
```

Details:
- **Fresh** means no guests, no other members, and no resources except the seeded defaults and a config-file `resources:` section. A fresh node joins without any interaction on its side. That is the plug-and-play path.
- B's cluster-wide data (users, ACLs, roles, cluster-wide storages) is **discarded** in favour of the cluster's. Its node-scoped data (guests, networks, storages restricted to B) is re-imported. If any VMID collides, accept fails with `incompatible` and the conflict list. Renumbering is a later feature.
- The join secret is single-use and expires after 10 min. The offer is bound to B's hello fingerprint.
- The voter set is reconciled by the leader: voters = the largest odd number ≤ `max_voters` and ≤ members, preferring nodes with the longest uptime. **Two nodes means one voter plus one non-voter.** Losing the non-voter changes nothing. Losing the voter makes B read-only until A returns or B is recovered (§7.7). Three or more nodes tolerate a failure.
- Auto-accept: `cluster.auto_accept: all` or a tag list. Ansible can also call `POST /cluster/pending/{id}/accept` (module `archmox_cluster_node`).

### 7.6 Forwarding and cluster-wide views

- The `{node}` path segment decides where a request runs. If it is not local, `cluster.Forward` proxies the HTTP request (including WebSocket upgrades) to `https://<member-ip>:8007/api/v1/...` with the node certificate. It adds `X-Archmox-Forwarded-Principal` (the JSON principal), which the target trusts only on an mTLS connection from a member certificate. RBAC is evaluated on the target, which has the same replicated ACL.
- `/cluster/resources` and `/cluster/tasks` fan out to members (2 s timeout). For offline members, rows come from the VMID index with `status: unknown`.

### 7.7 Quorum loss and recovery

- Writes without quorum fail with 503 `no_quorum`. Reads still work.
- Power operations on existing local guests still work, because they don't write config. Consoles and stats work too.
- `archmox cluster recover --standalone` (root, with a confirmation flag) calls `raft.RecoverCluster` with only the local node. The node becomes a single-node cluster with the last applied state. Use it only when the other members are gone for good. This is like `pvecm expected 1`, but permanent.
- Remove a node with `DELETE /cluster/nodes/{node}`. Its guests must be migrated or deleted first unless `force=1`, which marks their index entries `orphaned`.

### 7.8 Peer API (port 8007, not under /api/v1)

| Path | Auth | Purpose |
|---|---|---|
| `GET /peer/v1/hello` | TLS, any tagged tailnet peer (WhoIs) | Identity and state for discovery |
| `POST /peer/v1/join-offer` | mTLS member cert + WhoIs tag | Leader → candidate offer |
| `POST /peer/v1/join` | TLS + join secret | Candidate → leader completion |
| `POST /peer/v1/store/apply` | mTLS member | Follower → leader write forwarding |
| `* /api/v1/...` | mTLS member + forwarded principal | API forwarding (§7.6) |
| ALPN `archmox-raft/1` | mTLS member | Raft transport stream |

### 7.9 Future (ENT, not M1 to M8)

Live migration (libvirt peer-to-peer over the tailnet with `migrate_uri=tcp://<ts-ip>`) and HA (leader-driven restart on node loss with watchdog self-fencing) build on the same membership and forwarding. The store layout already keys guests by VMID, not by node, so moving a guest is an index and `config.node` update.

## 8. Authentication and authorization (WP-auth)

### 8.1 Trust chain

1. A **tailnet client** connects to `https://omarchyhq.tailf118d9.ts.net:8006`. `tailscaled` terminates TLS (Let's Encrypt cert for the ts.net name) and, for requests from **user-owned** devices, sets `Tailscale-User-Login`, `Tailscale-User-Name` and `Tailscale-User-Profile-Pic`. With `--accept-app-caps` it also sets `Tailscale-App-Capabilities`. Requests from tagged devices carry no identity, so they use tokens or PAM.
2. **archmox-proxy** on `proxy.sock` (reachable only by root/tailscaled and the archmox user) deletes every client-sent `X-Archmox-*` and `Tailscale-*` header from the outgoing request. It then copies the Tailscale headers it received into `X-Archmox-Tailscale-Login/-Name/-Caps`. On the optional `listen.http` listener it does **not** copy them.
3. **archmoxd** reads the peer uid of the proxy connection (SO_PEERCRED). It honours `X-Archmox-Tailscale-*` **only** when the peer uid is the `archmox` user (`ConnInfo.FromProxy`).

### 8.2 Methods (in order of evaluation)

| Method | Credential | Principal |
|---|---|---|
| cluster | mTLS member cert + `X-Archmox-Forwarded-Principal` | as forwarded |
| token | `Authorization: ArchmoxAPIToken=<userid>!<tokenid>=<secret>` | `<userid>!<tokenid>` |
| ticket | cookie `ArchmoxAuthCookie` (+ header `CSRFPreventionToken` on unsafe methods) | userid in the ticket |
| tailscale | `X-Archmox-Tailscale-Login` from the proxy | `<login>@tailscale` |
| peercred | daemon socket, no other credential | uid 0 → `root@pam`; uid of a user in group archmox → `<name>@pam` |

- **Tailscale mapping.** `auth.tailscale.users` entries are applied as users `<login>@tailscale` (managed_by config) with ACL entries (role on `path`, propagate). An unknown login with `autocreate: false` gets 403, and the UI shows a page explaining how to map the user. With `app_capability` set, the grants' `{"roles": [...], "path": "/..."}` objects become `Principal.ExtraRoles` for that request only.
- **PAM** (`POST /access/ticket` with `username: ionutz@pam`). The daemon runs PAM service `archmox` (`/etc/pam.d/archmox`: `auth include system-auth`, `account include system-auth`). A failure costs 2 s. Per userid and client there are 5 failures/min, then 429. The `local` realm uses argon2id hashes in the store.
- **Tickets** look like `AMX:<userid>:<expiry-hex>::<base64url HMAC-SHA256>`. The key is in `/access/authkeys` (replicated). It rotates every 24 h and the previous key stays valid. The lifetime is `auth.ticket_lifetime` (2 h), renewable by `POST /access/ticket` with the old ticket as password (Proxmox style). The cookie is `Secure; HttpOnly; SameSite=Strict; Path=/`.
- **API tokens.** Secrets are 32 random bytes (base64url), shown once and stored as SHA-256. `privsep: true` (the default) means effective privileges = token ACL ∩ user ACL. `privsep: false` means the token has the user's privileges.

### 8.3 CSRF

Tailscale and ticket authentication are ambient: the browser sends them automatically. For unsafe methods (POST/PUT/DELETE):
- ticket auth needs `CSRFPreventionToken` (returned at login).
- tailscale auth needs `X-Requested-With: archmox`. A cross-site page cannot set custom headers without a CORS preflight, and archmox never answers preflights. If `Origin` is present it must equal the serve origin, the scheme://host[:port] the browser used. tailscale serve rewrites `Host` to `localhost` for a unix-socket backend, so the proxy takes it from serve's `X-Forwarded-Host`/`X-Forwarded-Proto` (trusted only from tailscaled on the serve socket). WebSocket upgrades get the same `Origin` check, since browsers send them without CORS.
- Token and peercred auth are exempt.

### 8.4 ACL paths and privileges

Privileges and built-in roles are defined in `internal/auth/privs.go` (Administrator, NoAccess, Auditor, VMAdmin, VMPowerUser, VMUser, DatastoreAdmin, DatastoreUser, NetworkAdmin, NetworkUser, NodeAdmin, ClusterAdmin, UserAdmin). Custom roles are stored in `/access/roles/<id>`.

| Path | Objects | Typical privileges |
|---|---|---|
| `/` | everything | |
| `/vms`, `/vms/{vmid}` | VMs **and** containers (shared VMID space) | VM.* |
| `/storage`, `/storage/{storage}` | storages and their volumes | Datastore.* (`VM.Config.Disk` on the guest also needs `Datastore.AllocateSpace` on the target storage) |
| `/network`, `/network/{node}`, `/network/{node}/{id}` | bridges, libvirt networks | Network.Use to attach a NIC, Network.Modify to change |
| `/nodes`, `/nodes/{node}` | host operations, shell, services, journal, firewall, adoption | Sys.* |
| `/cluster` | membership, discovery, datacenter options | Cluster.* |
| `/access`, `/access/groups/{group}`, `/access/realm/{realm}` | users, groups, tokens, ACL | User.Modify, Group.Allocate, Permissions.Modify, Realm.Allocate |
| `/pool/{pool}` | reserved (ADV, resource pools) | |

Evaluation follows Proxmox semantics. For path P, walk from `/` down to P. At each level, entries for the user (and token) override entries for the user's groups. A deeper level overrides a shallower one. An entry applies below its level only if `propagate`. `NoAccess` at a level removes everything inherited. `root@pam` (peercred or PAM) bypasses ACLs. For tokens with privsep, the token and user evaluations are intersected. `Principal.ExtraRoles` are merged at their paths as if they were user entries.

## 9. Tailscale serve setup

### 9.1 Mechanism

`archmox-serve.service` (oneshot, `RemainAfterExit=yes`) runs:

```
ExecStart=/usr/bin/archmoxd tsserve up     # → tailscale serve --bg --https=<port> unix:/run/archmox/proxy/proxy.sock
ExecStop=/usr/bin/archmoxd tsserve down    # → tailscale serve --https=<port> off
```

`tsserve` (WP-core) reads `tailscale.serve.https_port` and refuses if the port is already served by a different target. It never runs `tailscale serve reset` and never touches other ports. The unit is **not enabled by the package**. `archmox setup serve` (or the Ansible role) enables it, because it changes Tailscale state. The serve config persists in tailscaled, so the unit mainly makes it declarative and reversible.

### 9.2 Tailnet policy (admin console; documented, not automated)

```jsonc
{
  "tagOwners": { "tag:archmox": ["autogroup:admin"] },
  "grants": [
    // users reach the UI/API
    { "src": ["autogroup:admin"], "dst": ["tag:archmox"], "ip": ["tcp:8006"] },
    // members talk to each other (Raft, peer API)
    { "src": ["tag:archmox"], "dst": ["tag:archmox"], "ip": ["tcp:8007"] },
    // optional: roles from policy (auth.tailscale.app_capability)
    { "src": ["group:vm-operators"], "dst": ["tag:archmox"],
      "app": { "archmox.dev/cap/archmox": [ { "roles": ["VMUser"], "path": "/vms" } ] } }
  ]
}
```

A node joins discovery when it is tagged: `tailscale up --advertise-tags=tag:archmox`, or with an auth key that carries the tag. **omarchyhq is currently untagged** (see open questions). An untagged member can still discover and accept tagged candidates, as long as the candidates can reach it on 8007.

### 9.3 Host firewall interplay

On omarchyhq, tailscaled's serve listeners are bound on the Tailscale IP (`100.123.22.5:443`, ...). The existing serve ports work, so ufw evidently allows them; WP-pkg verifies this with `sudo ufw status verbose` before relying on it. The cluster port 8007 is a normal kernel listener on `tailscale0`, so ufw needs `ufw allow in on tailscale0 to any port 8007 proto tcp` once a second node exists. The Ansible role does this when `archmox_cluster_open_port: true`. archmox itself never edits ufw.

## 10. Containers (WP-ct)

**Decision D3: drive the `lxc-*` tools, not liblxc (go-lxc).**
- go-lxc needs cgo and binds to liblxc's C API, which changes with Arch's rolling `lxc` (7.0 now). The CLI is the stable surface.
- Proxmox's pve-container does the same: it writes `/var/lib/lxc/<vmid>/config` and calls `lxc-start`, `lxc-stop`, `lxc-attach`, `lxc-info`, `lxc-freeze`, `lxc-unfreeze`, `lxc-console`, `lxc-usernsexec`. This is a proven model.
- Process supervision: each container runs under **`archmox-ct@<vmid>.service`** (`ExecStart=/usr/bin/lxc-start -F -n %i`, `Delegate=yes`), started via systemd D-Bus. Containers live in their own cgroups, survive daemon restarts, and are not killed by `systemctl restart archmoxd`.

Model: `api.CTConfig`. archmox renders `lxc.*` keys (rootfs on storage volumes, `lxc.idmap` for unprivileged = `0 100000 65536` with `/etc/subuid`/`subgid` entries for root, cgroup2 limits, `lxc.net.N.*` veth on the network's bridge, features → `lxc.apparmor` n/a, `lxc.mount.auto`, nesting via `lxc.include = /usr/share/lxc/config/nesting.conf`). A NIC on a libvirt network (`default`) attaches to its bridge (`virbr0`), and libvirt's dnsmasq serves DHCP.

Templates: the `vztmpl` content type holds rootfs tarballs. The aplinfo-equivalent index comes from images.linuxcontainers.org (`lxc.template_index`), and the download task verifies the SHA-256. Setup inside the container (hostname, network config, root password/ssh keys) is done by archmox, per distribution family, on the stopped rootfs: debian/ubuntu (`/etc/network/interfaces` or netplan), alpine, arch (systemd-networkd), fedora. This is the CT-08 autodetect.

Prerequisites: `lxc`, `lxcfs` (enabled), and root subuid/subgid ranges. The daemon's prerequisite check reports anything missing, and the CT module disables itself with a clear status if `lxc-start` is absent.

## 11. Storage (WP-storage)

### 11.1 Model

`api.StorageConfig` is stored at `/storage/<id>`. A `nodes` restriction is allowed. The plugin types for M1 to M8 are `dir`, `btrfs`, `lvmthin` and `nfs`, plus optional `zfspool`, which is registered only if `/usr/bin/zfs` exists. Volume IDs and per-type layouts are documented in `internal/storage/storage.go`.

| Type | Images | Rootdir | Snapshots | Linked clone | Notes |
|---|---|---|---|---|---|
| dir | qcow2/raw/vmdk files | directory | qcow2 internal (via libvirt) | qcow2 backing file | `nocow` handling (§11.3) |
| btrfs | raw file in a subvolume per disk | subvolume | btrfs subvolume snapshots | subvolume snapshot | Requires the path to be on btrfs |
| lvmthin | thin LV (raw) | thin LV + ext4 | thin snapshots | thin snapshot of a template | Needs `lvm2`, an existing VG/thinpool or `disks/lvmthin` init |
| nfs | as dir, on a mount | as dir | qcow2 internal | qcow2 backing | Mounted via a transient systemd `.mount` unit (§11.4) |
| zfspool | zvol | dataset | zfs snapshots | zfs clone | Optional, AUR `zfs-utils`; never required |

### 11.2 Defaults on first start

`local` is a `dir` storage at `/var/lib/archmox/storage/local` with content `images, rootdir, iso, vztmpl, backup, snippets`. Adoption adds `libvirt-images` (`/var/lib/libvirt/images`, content `images, iso`, `nocow: false`).

### 11.3 btrfs nodatacow

For a `dir` storage whose path is on btrfs, `nocow` defaults to true. `Activate` creates `images/` and runs `chattr +C` on it while it is empty. New image files inherit nodatacow, so qcow2 doesn't fragment. The trade-off: those files lose btrfs checksums and compression. If `images/` already contains files, archmox does **not** convert them and only reports a warning. The `btrfs` storage type is the CoW-friendly alternative (raw images, btrfs-level snapshots, CoW kept on purpose).

### 11.4 Mounts and namespace caveat

archmoxd runs with `ProtectSystem=full` (§16.2), which gives it a private mount namespace. A `mount` call in the daemon would be invisible to libvirt/QEMU. NFS (and any future mount-based storage) is therefore mounted through **transient systemd mount units** (`StartTransientUnit` on `mnt-archmox-<id>.mount`, `What=server:/export`, `Where=/mnt/archmox/<id>`, `Options=`), which live in the host namespace. `Activate` recreates them at daemon start.

### 11.5 Disk management (STO-06)

`/nodes/{node}/disks/*` covers list (lsblk JSON), SMART (`smartctl -j`, optional dependency), wipe, init GPT, create an LVM-thin pool, and create a directory storage on a new filesystem. Destructive operations need `Sys.Modify` on `/nodes/{node}`, a `confirm: "<device path>"` field equal to the target, and refuse any device holding a mounted filesystem, the root filesystem, or a LUKS device in use. On omarchyhq the only disk is the root NVMe, so these operations are always refused there.

## 12. Networking and firewall (WP-net)

### 12.1 Network types

- `libvirt`: a libvirt network (NAT/route/isolated/open). It is created and edited through the libvirt network API, with the XML merged the same way as domains (base XML preserved). `default` and `sportradar` are adopted as-is. archmox shows the bridge, DHCP range and leases (`virNetworkGetDHCPLeases`).
- `bridge`, `bond`, `vlan`: host interfaces written through the active backend.
- `physical`: discovered NICs (read-only).

### 12.2 Backends (decision D4)

`network.backend: auto` picks **NetworkManager** if `NetworkManager.service` is active (as on omarchyhq), else systemd-networkd.
- NetworkManager backend: talks to NM over D-Bus (`github.com/godbus/dbus/v5`). It creates connections named `archmox-<id>`, adds bridge ports as `bridge-slave` connections, and uses NM's **Checkpoint API** (`CheckpointCreate` with a rollback timeout) for auto-revert. It never modifies connections it did not create, except that enslaving a physical NIC to a new bridge requires deactivating that NIC's existing connection. That case needs an explicit `takeover: true` and is guarded by the checkpoint.
- networkd backend: writes `/etc/systemd/network/50-archmox-<id>.{netdev,network}`, then `networkctl reload`. Auto-revert works by restoring the saved previous files.
- Both backends follow pending → `apply` → `confirm` within `network.apply_timeout` (120 s), otherwise automatic rollback (NET-05). The UI shows a countdown and confirms automatically if it can still reach the API after the apply.

### 12.3 omarchyhq specifics

No bridge is created by default. Guests use the adopted `default` NAT network. If LAN bridging is wanted later, `vmbr0` with port `enp86s0` via NetworkManager moves the host IP to the bridge. That is risky on the primary uplink, needs `takeover: true`, is covered by the checkpoint, and is listed in the open questions. Wi-Fi (`wlo1`) cannot be bridged. The odd second default route (via 8.8.8.8, metric 101) is left untouched, because archmox never manages routes on interfaces it does not own.

### 12.4 Docker coexistence

Docker's FORWARD policy is DROP. For every archmox-managed **bridge** (not libvirt networks, which `libvirt-docker-forward.service` already covers for virbr0), when `docker_compat` is `on`, or `auto` with the `DOCKER-USER` chain present, archmox inserts `-I DOCKER-USER -i <br> -j ACCEPT` and `-I DOCKER-USER -o <br> -j ACCEPT` via `iptables-nft`. Each rule carries the comment `archmox:<br>`, and archmox removes only its own rules. libvirt networks need nothing new: sportradar's `virbr-sr` currently has no such rule, but it also has no guests. WP-migrate's preflight reports this and does not "fix" it.

**ufw (`network.ufw_allow_bridges`, default true; pending user confirmation).** ufw's "deny incoming" also blocks DHCP and DNS requests from guests to the host's dnsmasq on a new bridge. While ufw is active, archmox runs `ufw allow in on <br> comment 'archmox:<br>'` for every bridge and libvirt network it **creates** (after the network apply, or right after defining the libvirt network) and `ufw delete allow in on <br>` when it deletes it, but only if `ufw show added` lists the rule with archmox's comment. A rule an admin added for the same interface is never touched (ufw then skips archmox's duplicate, so it never carries the comment). Adopted networks (`default`, `sportradar`) get no rule, and no other ufw rule, default policy or the enabled state is changed. `ufw_allow_bridges: false` keeps archmox from running ufw at all; root tests always set it to false.

### 12.5 Firewall (FW-01 to FW-05)

`firewall.enabled: false` by default on this host; ufw stays the host firewall. When enabled, archmox owns exactly two nft tables, `inet archmox` (node rules, guest routed traffic) and `bridge archmox` (per-guest NIC rules keyed by tap/veth name). Host interface names: VM NIC `netN` of VMID V is `tap<V>i<N>` (WP-vm renders `<target dev='tap<V>i<N>'/>` for archmox-created VMs), CT NIC `netN` is `veth<V>i<N>` (`lxc.net.N.veth.pair`). **Adopted VMs keep libvirt's auto-generated `vnetX` names** (archmox never adds a `<target>` to them, so adoption changes nothing on the host); they get no guest-level firewall rules until a NIC is re-created by archmox. It replaces them atomically (`nft -f` with `table ...; delete table ...; table ...`) and never flushes the ruleset or touches other tables.

nft semantics: an `accept` in archmox's chain does not override a `drop` elsewhere at the same hook, so archmox rules can only add restrictions on top of ufw/Docker/libvirt. Anti-lockout: `management_cidrs` plus established/related always pass to SSH (22), 8006 and 8007 in `inet archmox`, and the compiler refuses a ruleset without them. Macros (SSH, HTTP, DNS, ...) are a built-in table. The log viewer reads `nft monitor trace`/journal entries with prefix `archmox-fw:`.

## 13. Data model and store layout

All wire types live in `internal/api/types.go`. Summary:

| Object | Type | Store key | Scope | Owner WP |
|---|---|---|---|---|
| Cluster info / options | json | `/cluster/info`, `/cluster/options` | cluster | cluster / core |
| Node (member) | `ClusterNode` | `/cluster/nodes/<node>` | cluster | cluster |
| Rejected candidate | json | `/cluster/rejected/<node-id>` | cluster | cluster |
| VMID index | `GuestIndexEntry` | `/cluster/vmids/<vmid>` | cluster | cluster (written by vm/ct via `AllocVMID`) |
| VM | `VMConfig` | `/guests/qemu/<vmid>/config` (+ `/pending`, `/basexml`, `/snapshots/<name>`) | cluster | vm (adopt writes through vm/adopt contract) |
| Container | `CTConfig` | `/guests/lxc/<vmid>/config` (+ `/pending`, `/snapshots/<name>`) | cluster | ct |
| Storage | `StorageConfig` | `/storage/<id>` | cluster (nodes filter) | storage |
| Network | `NetworkConfig` | `/network/<node>/<id>` (+ `/basexml`) | per node | net |
| Firewall | rules/options | `/firewall/cluster`, `/firewall/nodes/<node>`, `/firewall/guests/<vmid>` | mixed | net |
| User, Group, Role | `User`, `Group`, `Role` | `/access/users/<userid>`, `/access/groups/<id>`, `/access/roles/<id>` | cluster | auth |
| ACL | `[]ACLEntry` | `/access/acl` (single document) | cluster | auth |
| API token | `APIToken` + hash | `/access/tokens/<userid>/<tokenid>` | cluster | auth |
| Ticket keys | json | `/access/authkeys` | cluster | auth |
| CA | PEM | `/ca/cert`, `/ca/key` | cluster | cluster |
| Backup job | `BackupJob` | `/backup/jobs/<id>` | cluster | backup |
| Task | `Task` | node-local `tasks/index.db` | node | core |
| Stats | RRD | node-local `rrd/` | node | core |

Values are JSON encodings of the API types. Secrets are never stored in API types (token hashes are stored in a sibling field `secret_sha256`; passwords as argon2id). The API `digest` is the entry revision formatted as hex. `PUT` requests carrying `digest` fail with 409 on mismatch.

## 14. Tasks and events

- **Task IDs** use the UPID format `UPID:<node>:<start-hex>:<seq-hex>:<type>:<id>:<userid>:` (`api.FormatUPID`/`ParseUPID`).
- **Task API:** `GET /nodes/{node}/tasks`, `GET .../tasks/{upid}/status`, `GET .../tasks/{upid}/log?start&limit`, `DELETE .../tasks/{upid}` (abort → ctx cancel). `GET /cluster/tasks` fans out across nodes.
- **Persistence:** a bbolt or SQLite index plus plain log files under `/var/lib/archmox/tasks/`. Tasks found running after a daemon restart are marked `error: "daemon restarted"`. Concurrency: `tasks.max_workers` (8). Guest locks (`Spec.Lock`) are acquired atomically by a CAS write of `config.lock`.
- **Events:** `GET /api/v1/events` is SSE with `event: <type>` and `data: <api.Event JSON>`. Types: `guest.status`, `guest.config`, `task.start`, `task.end`, `node.status`, `cluster.pending`, `cluster.member`, `storage.status`, `network.pending`. The UI uses it to refresh views instead of polling. Every `?types=a,b` filter is applied server-side.
- **Stats collector (MON-01):** every 10 s it samples node (`/proc`), guests (libvirt `GetAllDomainStats`, cgroup v2 for CTs) and storage status into RRD-like ring buffers. Resolutions: 1 min × 70 h, 30 min × 35 d, 6 h × 1 y. Served by `.../rrddata?timeframe=hour|day|week|month|year`.

### 14.1 Backup and restore (WP-backup, M7)

- **Archive** `vzdump-<qemu|lxc>-<vmid>-<YYYY_MM_DD-HH_MM_SS>.tar[.zst|.gz|.lzo]` in `dump/` of a storage with content `backup` (volid `<storage>:backup/<file>`). Members: `archmox-backup.json` first (`api.BackupManifest`: version, type, vmid, node, time, mode, the guest config, the file list), then `disks/<slot>.qcow2` + `disks/efidisk.raw` + `tpm.tar` (VM) or `volumes/<slot>.tar` (CT rootfs and volume mount points, with container ids: tar runs in the CT's user namespace). Restorable by hand with `zstd -dc | tar x`, `qemu-img convert`, `tar xpf`. Notes and protection are the storage's `.notes`/`.protected` sidecars.
- **VM modes** (task `vzdump`, guest lock `backup`): `snapshot` = libvirt push-mode backup job on the running domain (copy-before-write, point in time, no downtime; guest-agent fs-freeze/thaw around the job start when the agent is enabled); `suspend` = pause, backup job, resume; `stop` = clean shutdown, `qemu-img convert` of every disk, start again. Stopped VMs are always copied offline. Disks with `backup: false`, CD-ROMs and `unused*` are skipped. No QMP write is needed (§5.3).
- **CT modes:** `snapshot`/`suspend` freeze the container (cgroup freezer) while its volumes are archived (storage snapshots are not used yet); `stop` shuts it down and starts it again.
- **Restore** (task `qmrestore`/`vzrestore`): to a free VMID, or with `force` over a stopped guest of the same type; `storage` / `storage_map` choose target storages (raw on lvmthin/btrfs/zfs, else the archived format); `unique` regenerates MACs; the VM gets a new UUID and a regenerated cloud-init ISO; disks are allocated, then filled with `qemu-img convert -n`.
- **Jobs** (`/cluster/backup`, store `/backup/jobs/<id>`, per-node state `/backup/state/<node>/<id>`): evaluated by archmoxd's scheduler (decision D13) with systemd calendar syntax; `node` limits a job to one node, otherwise each node backs up its own guests. Retention (`keep-last/hourly/daily/weekly/monthly/yearly`, Proxmox Backup Server semantics, protected archives never count) runs after each guest; `repeat_missed` catches up once after downtime. `POST .../prunebackups` applies the same algorithm on demand (dry run returns the marks).
- **Notifications** (`/cluster/notifications`, store `/backup/notifications`): one target (`sendmail`, `webhook` JSON POST, `gotify`) and a matcher (`on`: backup-ok/failed, updates, needs-restart, cluster); `POST .../test` sends a test message.

## 15. Adoption / migration flow (WP-migrate)

The goal is to take over `ubuntu2204`, `default` and `sportradar` **in place**: no disk copy, no restart, no device change, no network interruption.

### 15.1 Preflight (read-only; `GET /nodes/{node}/adopt/scan`, `archmox adopt scan`)

- List libvirt domains and networks with their state, autostart and archmox metadata.
- For each domain: disks → proposed storage/volid, NICs → network, unmodeled elements (informational: preserved), and blockers. Blockers are: a transient domain, a domain with a snapshot tree that has external snapshots, a disk on a block device outside any storage, and a domain already carrying a foreign archmox metadata cluster ID.
- Host checks: Docker present and FORWARD policy, `libvirt-docker-forward.service` state, ufw state, NetworkManager vs networkd, `libvirt-guests` settings, and nodatacow state of image dirs. Output goes in the response and a report file.

### 15.2 Backup (always first, part of the adopt task)

Under `/var/lib/archmox/backup/libvirt-xml/<UTC timestamp>/`:
`domain-<name>.inactive.xml`, `domain-<name>.live.xml`, `net-<name>.inactive.xml`, `pool-<name>.xml`, `virsh-list.txt`, `autostart.txt`, `libvirt-guests.conf`, root-only reads of `nft list ruleset` and `ufw status verbose` (for the record), and a `SHA256SUMS` manifest. The adopt task fails if the backup cannot be written. The UI and CLI print the restore command: `virsh define <backup>/domain-<name>.inactive.xml`.

### 15.3 Order and steps (one task `adopt`, idempotent, resumable)

1. **Networks:** `RegisterLibvirt("default")` and `("sportradar")` store the base XML and create `NetworkConfig{type: libvirt, libvirt.adopted: true}`. No libvirt call that changes anything.
2. **Storage:** ensure `libvirt-images` (`dir`, `/var/lib/libvirt/images`, `nocow: false`). Disks outside every storage get `path:/abs` volids (allowed, but snapshot/move/resize stay disabled until the disk is moved to a storage).
3. **VM:** reserve a VMID (request, or the next free; **100** for `ubuntu2204`) with lock `adopt`. Parse the inactive XML into `VMConfig` (`libvirt.adopted: true`, `domain: ubuntu2204`, uuid). Map disks: `vda` → `virtio0: libvirt-images:ubuntu2204.qcow2` (dir storages accept top-level image files for adopted guests), `sda` cdrom → `sata0: libvirt-images:ubuntu2204-seed.iso,media=cdrom`. Map NICs: MAC → `net0: {model: virtio, network: default}`. Display: `vnc_listen: 127.0.0.1:5900`. Memory: `shared: true` (memfd). Then store config + base XML.
4. **Tag the domain:** `virDomainSetMetadata(ELEMENT, archmox ns, AFFECT_CONFIG|AFFECT_LIVE)`. This is the only libvirt write. It doesn't touch devices and is safe on a running guest.
5. **Autostart:** set `boot.onboot` to libvirt's autostart value. With `handover_autostart: true`, also disable libvirt autostart. Default `false`: both start the guest, which is harmless.
6. Release the lock. Emit `guest.config`. The guest shows in the UI as running, with "adopted" and a list of preserved, unmodeled elements.

### 15.4 Verification and rollback

- Acceptance: the VM keeps running throughout (`virsh domstate` stays `running` and the uptime doesn't reset). `virsh dumpxml --inactive` differs from the backup **only** by the metadata element. The guest's network still works (agent ping, IP lease unchanged). Docker and ufw are untouched (diff of `nft list ruleset` before/after shows only libvirt's own changes, if any).
- `POST /nodes/{node}/adopt/release {vmid}` removes the metadata, deletes the archmox config, base XML and index entry, and keeps the domain as it is. Full rollback is `virsh define` of the backup.
- Release undoes exactly what the adoption recorded under `/adopt/<node>/vm/<vmid>`: the libvirt networks it registered and the storages it defined (only while unused), and libvirt autostart if it was handed over. Adopt followed by release leaves the inactive and live domain XML byte-identical (libvirt also drops a `<metadata>` wrapper it had to add). The integration tests in `internal/adopt` prove this on a throwaway clone of ubuntu2204. The commands for the real run are in `docs/ADOPT-RUN.md`.

## 16. Packaging and systemd (WP-pkg)

### 16.1 Package

One local package `archmox` (PKGBUILD in `packaging/`, built with `makepkg -si` from the repo checkout, never uploaded):
- `depends=(libvirt qemu-base edk2-ovmf swtpm dnsmasq nftables iptables-nft tailscale lxc lxcfs btrfs-progs pam)`. iptables-nft is already the Arch iptables provider; `qemu-base` is installed on omarchyhq.
- `optdepends=(lvm2 nfs-utils smartmontools zfs-utils qemu-guest-agent)`.
- `makedepends=(go nodejs npm git)`.
- `backup=(etc/archmox/archmox.yaml etc/pam.d/archmox)`.
- Build: `make web` (npm ci with a pinned lockfile; npm runs in `prepare()`, since Arch forbids network in `build()`, and node modules are cached), then `go build -trimpath -buildmode=pie -mod=readonly -ldflags "-linkmode=external -X ...version..."` with `GOFLAGS` for PIE and cgo enabled for PAM.

### 16.2 Units (`packaging/systemd/`)

| Unit | Runs | Key settings |
|---|---|---|
| `archmoxd.service` | `archmoxd daemon` as root | `After=network-online.target libvirtd.service virtqemud.service tailscaled.service`, `Wants=libvirtd.service`, `KillMode=process`, `Restart=on-failure`, `ProtectSystem=full`, `ReadWritePaths=/etc/archmox -/etc/systemd/network -/etc/subuid -/etc/subgid`, `PrivateTmp=yes`, `NoNewPrivileges=yes`, `ProtectHome=no` (storages and virtiofs paths can live in /home), `ExecReload=kill -HUP $MAINPID` |
| `archmox-proxy.service` | `archmoxd proxy` as user archmox | `After=archmoxd.service`, `CapabilityBoundingSet=`, `NoNewPrivileges`, `ProtectSystem=strict`, `ProtectHome=yes`, `PrivateTmp`, `PrivateDevices`, `ProtectKernel*`, `RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6`, `IPAddressDeny=any`, `IPAddressAllow=localhost`, `SystemCallFilter=@system-service`, `MemoryDenyWriteExecute=yes`, `ReadWritePaths=/run/archmox/proxy` |
| `archmox-serve.service` | `archmoxd tsserve up/down` | oneshot, `RemainAfterExit`, `After=tailscaled.service archmox-proxy.service`, `Wants=archmox-proxy.service` (not `Requires=`, so a proxy restart on upgrade does not cycle the serve port); not enabled by default |
| `archmox-guests.service` | `archmox node startall --onboot` / `stopall` | oneshot, `RemainAfterExit`, `After=archmoxd.service libvirt-guests.service`, `TimeoutStopSec=30min` (stops before libvirt-guests on shutdown) |
| `archmox-ct@.service` | `lxc-start -F -n %i` | `Delegate=yes`, `KillMode=mixed`, `ExecStop=lxc-stop -n %i -t 60`, `Restart=no` |

`KillMode=process` on archmoxd means restarting the daemon never kills child helpers such as console pipes or running qemu-img jobs. Guests never run as daemon children: QEMU is a libvirt child and containers are `archmox-ct@` units.

### 16.3 sysusers, tmpfiles, PAM

```
# /usr/lib/sysusers.d/archmox.conf
g archmox -
u archmox -:archmox "archmox web proxy" /var/empty /usr/bin/nologin

# /usr/lib/tmpfiles.d/archmox.conf
d /etc/archmox                0750 root    archmox -
d /run/archmox                0750 root    archmox -
d /run/archmox/proxy          0700 archmox archmox -
d /var/lib/archmox            0700 root    root    -
d /var/lib/archmox/storage    0755 root    root    -
d /var/lib/archmox/backup     0700 root    root    -

# /etc/pam.d/archmox
auth     include system-auth
account  include system-auth
```

### 16.4 pacman hooks (`/usr/share/libalpm/hooks/`)

- `archmox-qemu.hook`: on upgrade of `qemu-*` or `libvirt`, run `archmox node needs-restart --notify`. This only notifies; it never restarts guests or libvirtd.
- `archmox-self.hook`: on upgrade of `archmox`, run `systemctl daemon-reload` and `systemctl try-restart archmoxd archmox-proxy`. That is safe because guests are independent of the daemon.
- `archmox.install`: `post_install` prints the setup steps: `archmox setup` (writes an initial config), `systemctl enable --now archmoxd archmox-proxy archmox-guests`, and the optional `archmox-serve`.

## 17. Filesystem layout

```
/etc/archmox/archmox.yaml                 main config (backup=)
/etc/pam.d/archmox
/usr/bin/archmoxd, /usr/bin/archmox
/usr/lib/systemd/system/archmox*.service
/usr/lib/sysusers.d/archmox.conf, /usr/lib/tmpfiles.d/archmox.conf
/usr/share/archmox/archmox.yaml.example, /usr/share/archmox/macros.json
/usr/share/libalpm/hooks/archmox-*.hook
/run/archmox/archmoxd.sock                daemon API (0660 root:archmox)
/run/archmox/proxy/proxy.sock             serve target (0600 archmox)
/var/lib/archmox/
  node.json                               {id, name, created_at}
  pki/node.key node.crt ca.crt            node TLS identity (0600)
  cluster/raft/raft.db, snapshots/        Raft log + FSM snapshots
  cluster/raft.pre-join-<ts>/             previous single-node state after a join
  tasks/index.db, tasks/<X>/<UPID>.log
  rrd/                                    stats ring buffers
  backup/libvirt-xml/<ts>/...             adoption + pre-redefine XML backups
  storage/local/{images,private,template/iso,template/cache,dump,snippets}/
/var/lib/lxc/<vmid>/config                generated LXC config (+ rootfs mount point)
/mnt/archmox/<storage>/                   NFS mount points
```

## 18. Security model

**Assets:** host root, guest data, tailnet credentials. **Adversaries:** a tailnet user without rights, a compromised tagged device, a local unprivileged user, a malicious web page visited by an admin.

| Threat | Control |
|---|---|
| Internet exposure | Nothing listens on non-tailnet interfaces. The proxy has `IPAddressDeny=any` except localhost. The peer port binds to Tailscale IPs only. `tailscale funnel` is never used. |
| Forged identity headers | The proxy strips client copies. The daemon trusts them only from the proxy uid (SO_PEERCRED). `proxy.sock` is 0600 to archmox, so only root/tailscaled and archmox can connect. The optional TCP listener never trusts them. |
| Tailnet user without mapping | 403 (no autocreate by default). ACLs are least-privilege. Tagged devices get no identity headers. |
| CSRF from a malicious page | Custom header or CSRF token on unsafe methods, origin check, no CORS, `SameSite=Strict` cookies, `X-Frame-Options: DENY`. |
| Rogue tagged node | Accept requires an admin unless auto-accept is configured. Candidates accept invitations automatically only while fresh. The join secret is single-use and short-lived. Raft and peer traffic need mTLS member certs. Tag ownership is restricted in tailnet policy (`tagOwners`). |
| Compromised member node | Members are fully trusted (same as Proxmox), and the CA key is replicated. Mitigation: remove the node, rotate the CA (`archmox cluster rotate-ca`, ADV). This is documented, not hidden. |
| Proxy RCE | The proxy is unprivileged, with no capabilities, a read-only FS, no network beyond localhost, and a syscall filter. It can only issue API calls with credentials it sees. |
| Local unprivileged user | The daemon socket is 0660 root:archmox. Group members are identified by uid and limited by ACLs. Note that `libvirt`/`docker` group membership is already root-equivalent on this host (documented, not changed). |
| PAM brute force | Rate limit with a 2 s delay. Lockout via `pam_faillock` from system-auth applies too. |
| Secrets at rest | Token hashes, argon2id passwords, CA/ticket keys in the Raft store (`/var/lib/archmox` 0700 root). No secrets in archmox.yaml; Ansible passes passwords through the API. |
| Destructive mistakes | `protection` flag, `confirm` fields on disk operations, network auto-revert, adoption backups, never deleting unmanaged resources, never editing foreign nft tables or NM connections. |
| Supply chain | Vendored Go modules (`go mod vendor` in the PKGBUILD), npm lockfile, no runtime downloads except explicit template and ISO downloads with checksums. |

Audit: every state-changing request is logged to the journal as `principal, method, path, status, upid`.

## 19. Ansible and the agent skill (WP-ansible)

- Collection **`archmox.platform`** in `ansible/collections/ansible_collections/archmox/platform/`:
  - role `archmox_node`: installs the package from a built `.pkg.tar.zst` (`pacman -U`), templates `/etc/archmox/archmox.yaml`, enables units, optionally enables `archmox-serve` and opens 8007 on `tailscale0` in ufw, and runs the initial `apply`.
  - modules: `archmox_apply` (whole ApplyRequest), `archmox_vm`, `archmox_ct`, `archmox_storage`, `archmox_volume`, `archmox_network`, `archmox_user`, `archmox_acl`, `archmox_token`, `archmox_cluster_node` (accept/reject/remove), `archmox_adopt`, `archmox_info`. They share `module_utils/archmox.py` (REST client).
  - Transport: by default the modules run on the target node as root (become) and use the daemon socket with peercred, so no token is needed. Alternatively `api_url: https://<node>.<tailnet>.ts.net:8006` with `api_token`.
  - Every module supports check mode (`dry_run`) and reports `changed` and a `diff` from `ApplyResult`.
- Runner: `ansible/docker/Dockerfile` + `ansible/run.sh` run ansible-core in a container against the host over SSH (`become`, password prompted), per the user's preference. Nothing is installed on the host.
- `skills/archmox-ansible/SKILL.md` teaches agents how to write playbooks for archmox.

## 20. Prerequisites and build

| Need | Status on omarchyhq | Action (needs root, not done by the architect) |
|---|---|---|
| Go ≥ 1.26 | **missing** (extra: go 1.27.3) | `pacman -S go` |
| Node + npm | node 26.12 (pacman), npm 11.20 (mise only) | for makepkg: `pacman -S npm`, or build the web with mise's npm before makepkg |
| libvirt, qemu, edk2-ovmf, dnsmasq, nftables | present | |
| swtpm | missing | pulled in by the package |
| lxc, lxcfs | missing | pulled in by the package; root subuid/subgid |
| lvm2, nfs-utils, smartmontools | missing | optional |
| Tailscale | 1.104.2 | tag/ACL decisions (open questions) |

Developer loop: `make build` (Go binaries into `bin/`), `make web`, `make test`, `make run-dev` (daemon with `--config dev/archmox.yaml` against a scratch state dir, as root), `make pkg` (`makepkg` in `packaging/`).

## 21. Decision log

| ID | Decision | Why |
|---|---|---|
| D1 | One binary, two processes (root daemon + unprivileged proxy) over unix sockets | Privilege separation without TLS or worker complexity; tailscaled terminates TLS |
| D2 | hashicorp/raft embedded; Tailscale as the transport; mTLS inside | No AUR dependencies, trivial with one node, automatic leader failover, membership API maps to accept/remove |
| D3 | LXC via `lxc-*` tools and `archmox-ct@.service` | No cgo/ABI coupling to rolling liblxc; Proxmox-proven; containers survive daemon restarts |
| D4 | Network backend auto: NetworkManager when active, else networkd; libvirt networks stay libvirt-managed | Don't fight the host's network manager; NM Checkpoint API gives safe auto-revert |
| D5 | Own desired-state model + XML **merge** with a preserved base | Adopted guests use features the model doesn't cover (virtiofs, memfd, watchdog); regeneration would silently drop them |
| D6 | No libvirt storage pools; own storage plugins and volids | Proxmox-like semantics (content types, linked clones, nocow) that libvirt pools lack |
| D7 | REST + OpenAPI 3.1 hand-written contract (`api/openapi.yaml`), drift-checked against `archmoxd routes` | Agents work in parallel against a fixed contract; a generated spec would only exist after the code |
| D8 | `apply` endpoint and archmox.yaml `resources` share one reconciliation engine | Ansible idempotency and file-driven config behave the same |
| D9 | UI port 8006 on tailscale serve, unix-socket target | 443 is taken on this host; the unix target gives SO_PEERCRED trust |
| D10 | Adoption is metadata-only; libvirt autostart untouched by default | Zero-disruption requirement for the running VM |
| D11 | No envelope in responses (`{"data": ...}` dropped); errors are problem+json; 202 + `{upid}` for tasks | Simpler typed clients |
| D12 | Backup archives are archmox-native tar (+zstd) with qcow2 disks / per-volume tarballs; VM live backups use libvirt push-mode `virDomainBackupBegin` | Restorable with standard tools; no QMP writes; point-in-time copy with no guest downtime (DECISIONS.md 6) |
| D13 | Backup jobs are scheduled by archmoxd itself (systemd calendar syntax), not by systemd timers | Jobs are replicated store documents that every node evaluates for its own guests; a timer could only call back into the daemon; nothing to generate under /etc per node; fake-clock testable |

## 22. Open questions

See `docs/WORKPLAN.md` §6. They're repeated there so the work packages can track them.
