# archmox work plan

Companion to `docs/ARCHITECTURE.md` (design) and `api/openapi.yaml` (REST contract). Each work package (WP) has an owned directory set, explicit inputs and outputs, acceptance tests, a difficulty rating and its root needs.

Difficulty: **normal**, **hard**, **very-hard**. The last is reserved for genuinely hard parts: the libvirt XML merge and hotplug model (WP-vm) and Raft membership with join/discovery (WP-cluster).

---

## 1. Rules for all work packages

### 1.1 Ownership

- Edit only your **owned paths**. If you need something from another WP, code against its **consumer interface** (`storage.Manager`, `network.Resolver`, `cluster.Service`, `hypervisor.Driver`, `container.Driver`, `auth.Checker`, `tasks.Manager`) and use a fake in tests.
- **Contract files** are owned by WP-core:
  - `internal/api/*`
  - `internal/config/config.go`
  - `internal/store/store.go`
  - `internal/server/module.go`
  - `internal/auth/auth.go` and `internal/auth/privs.go` (co-owned with WP-auth)
  - `api/openapi.yaml`

  Any WP may make **additive** edits to them: a new type, a new optional field, a new store key helper, a new path in its own tag section of the OpenAPI file. Make the Go and OpenAPI change in the same commit, and add a line to §5 "Contract changes". Renaming, removing or changing the meaning of a field needs the owning WP's agreement, recorded in §5.
- **Consumer interfaces** (`internal/hypervisor`, `internal/container`, the `Manager`/`Resolver`/`Service` interfaces) belong to the implementing WP. You may add methods; changing or removing one needs the consumers' agreement.
- `cmd/archmoxd/main.go` is pre-wired. Don't edit it, except WP-core adding subcommands.
- CLI: WP-core owns `internal/cli/cli.go` (framework). Each area adds its commands in `internal/cli/<area>.go` through `init()` + `Register`, as listed in each WP.
- `go.mod`/`go.sum`: WP-core adds the baseline dependencies in phase 0 (§3). Later additions: `go get <mod>@<version> && go mod tidy`. Resolve merge conflicts by re-running `go mod tidy`, never by hand. Pin versions; use only pure-Go modules except `msteinert/pam` (cgo, build tag `pam`).

### 1.2 Git

- The repo is `/home/ionutz/archmox`, branch `main`. Each WP works on `wp/<name>` (a git worktree is recommended: `git worktree add ../archmox-wp-<name> -b wp/<name>`). The coordinator merges to `main`. Rebase onto `main` at least daily.
- Every commit must keep `go build ./... && go vet ./... && go test ./...` green (the default test set needs no root and no network).
- Commit messages end with `Co-Authored-By: Claude Opus 5.5 <noreply@anthropic.com>`. Never push anywhere.

### 1.3 Tests

| Layer | How | Tag/env |
|---|---|---|
| Unit | fakes (`store.NewMemory()`, fake drivers), golden files in `testdata/` | default |
| Integration (no root) | real libvirt `qemu:///system` (ionutz is in group `libvirt`), real tailscaled LocalAPI (read-only) | `-tags integration`, `ARCHMOX_IT=1` |
| Root | storage (chattr, LVM loop devices, NFS), LXC, network, nft, package install | `-tags root`, run via `sudo -E go test` |

### 1.4 Host safety rules (omarchyhq is a live workstation)

1. **Never touch** `ubuntu2204`, libvirt networks `default`/`sportradar`, `/var/lib/libvirt/images/*`, Docker, ufw, NetworkManager connections not named `archmox-*`, or the Tailscale configuration (`tailscale up/set/serve reset`). The only exceptions are WP-migrate's final, user-approved adoption run and WP-pkg's user-approved `archmox-serve` enablement.
2. Test guests: names `amx-test-*`, VMIDs **9000 to 9099** (VMs) and **9100 to 9199** (CTs). Test storage: `/var/lib/archmox-test/`. Test libvirt networks: `amxtest*` (isolated mode only). Test bridges: `amxtbr*` with **no physical ports**. Clean up in `t.Cleanup`.
3. Never bridge or reconfigure `enp86s0` or `wlo1`. Never change routes.
4. Test nft tables are named `archmox_test`. Never `nft flush ruleset`.
5. Test daemons run with `--config dev/<wp>.yaml` and their own state dir, sockets under `/tmp/archmox-<wp>/`, and `listen.cluster_port` 18007+ (bound to 127.0.0.1 in tests).
6. Root is available through the user's temporary sudoers drop-in `/etc/sudoers.d/archmox-dev`. Use it only for the root-tagged tests and the steps listed under "Root" below. Remind the user to remove the drop-in when the build is finished.

## 2. Work packages

### WP-core: daemon, server, config, store wiring, tasks, events, apply engine, CLI framework, host endpoints, proxy (hard)

- **Owned:** `cmd/`, `internal/{api,config,store,server,events,tasks,apply,system,host,proxy,cli/cli.go,version}`, `Makefile`, `dev/`, contract files (§1.1).
- **Inputs:** ARCHITECTURE §3, 4, 6, 13, 14, 16. OpenAPI tags `system` and `nodes`.
- **Outputs:**
  - Phase 0 (blocking, first ~day):
    1. baseline deps in go.mod (§3)
    2. YAML loading (`config.Load` with `KnownFields`)
    3. `tasks.Manager` implementation (bbolt index + log files, abort, locks via store CAS)
    4. cobra CLI framework with `Register(func(*App) *cobra.Command)`, `--output json|yaml|table`, the `archmox api` (pvesh) command and wait-for-task helpers
    5. `gofmt` of the skeleton
    6. a route-registration test that inits all modules (catches ServeMux pattern conflicts)
    7. `make build test vet`
  - Then:
    - SSE `/events`, `/apply` engine (dry-run, ordering, owner/prune semantics), `/cluster/resources` aggregation (local plus a fan-out hook for WP-cluster), `/cluster/tasks`, `/cluster/options`
    - host module: `/nodes`, status, prereqs checks, services (allow-list), journal, DNS/time, power, `termproxy` host shell, startall/stopall, updates, stats collector with RRD ring buffers and all `rrddata` endpoints
    - proxy hardening (WebSocket passthrough test, header stripping test)
    - `archmoxd tsserve up|down` (calls `tailscale serve`, refuses foreign ports)
    - `archmoxd check`
    - `sd_notify` READY (then WP-pkg switches the unit to `Type=notify`)
    - config reload on SIGHUP
    - audit log line per mutating request
    - CLI commands: `archmox node ...`, `archmox task ...`, `archmox apply -f`, `archmox config apply|check`, `archmox setup` (writes an initial archmox.yaml)
- **Acceptance:**
  - `go build ./... && go vet ./... && go test ./...` green.
  - The daemon runs as root with a dev config. `archmox version` via the socket shows both versions. A non-root uid outside group archmox is refused at the socket. A peercred non-root user in group archmox gets 403 on admin routes.
  - Proxy test: a request with forged `Tailscale-User-Login` on the HTTP listener is not trusted. The same header on the serve socket reaches the daemon as `X-Archmox-Tailscale-Login`. Client-sent `X-Archmox-*` is stripped.
  - A task test covers start, log, abort and the "daemon restarted" state, and that a lock conflict returns `locked`.
  - Apply test: same input twice gives the second result `changed=false`; prune removes only `managed_by=owner`.
  - `archmoxd routes` output vs `api/openapi.yaml`: CI script `scripts/route-drift.sh` reports paths implemented but not in the spec as errors, and paths in the spec but not implemented as warnings.
  - Stats: 10 s samples for the node visible in `rrddata?timeframe=hour`.
- **Root:** to run the daemon for real (socket in /run, PAM, journal). Unit tests need no root.
- **Milestones:** M1 (core), M3 (host, stats, consoles infrastructure), M5 (startall), M7 (updates).

### WP-auth: authentication, RBAC, access API (hard)

- **Owned:** `internal/access/`, `internal/auth/` (co-owned contract), `internal/cli/access.go`, `packaging/pam/archmox` (content; WP-pkg installs it).
- **Inputs:** ARCHITECTURE §8. OpenAPI tag `access`. `store.Store`, `config.AuthConfig`.
- **Outputs:**
  - `Authenticator` with all five methods (§8.2), PAM via `msteinert/pam/v2` (build tag `pam`; a stub without it), local realm (argon2id), tickets with rotating HMAC keys, CSRF rules (§8.3), API tokens (hash storage, privsep)
  - Tailscale mapping from `auth.tailscale.users` applied as `managed_by: config` users and ACLs; autocreate; app-capability `ExtraRoles`
  - `Checker` with Proxmox-style propagation semantics (§8.4)
  - `/access/*` endpoints, the login rate limiter, `Reconciler`s for kinds `user`, `group`, `role`, `acl`
  - `/access/me`, `/access/permissions`
  - CLI `archmox access user|group|role|acl|token ...`
- **Acceptance:**
  - A table-driven RBAC test suite (≥ 40 cases) covering propagation, user-over-group precedence, NoAccess override, token privsep intersection, root bypass and ExtraRoles.
  - A ticket test: forged, expired and old-key-rotated tickets.
  - CSRF tests: POST with ticket but no token gives 403; tailscale without `X-Requested-With` gives 403; a foreign `Origin` gives 403.
  - A token test: the secret is shown once, the hash is stored, `expire` is enforced.
  - A PAM test (root tag): a throwaway local user `amxtest` created by the test (`useradd`, removed in cleanup) logs in, and a wrong password gives 401 after a ≥ 2 s delay.
  - Through the proxy socket with a Tailscale header for `ionutz.jr@gmail.com`, `GET /access/me` returns `method=tailscale` and Administrator privileges given the default mapping.
- **Root:** the PAM tests only.
- **Milestones:** M1 (peercred, PAM, tickets, tokens, tailscale), M6 (roles, ACL, groups, admin UI support).

### WP-cluster: Raft store, discovery, join, forwarding (very-hard)

- **Owned:** `internal/cluster/`, `internal/tailscale/`, `internal/cli/cluster.go`.
- **Inputs:** ARCHITECTURE §7, §9.2. OpenAPI tags `cluster` and `peer`. `store.Store` contract, `server.Forward` hook.
- **Outputs:**
  - `cluster.OpenStore`: hashicorp/raft + raft-boltdb/v2, a JSON FSM implementing `store.Store` (CAS, Txn, Watch, ReadBarrier), single-voter bootstrap, address recovery, leader write forwarding
  - node identity and PKI (CA, node certs, renewal)
  - the peer listener on `<ts-ip>:8007` with an ALPN mux (Raft stream layer + peer HTTP)
  - discovery loop (LocalAPI status + whois + hello)
  - pending list, accept/reject, invitations, auto-accept policy, the join handshake (§7.5) including re-import of node-scoped docs and VMID conflict detection
  - voter rebalancing, member removal, `recover --standalone`
  - `Service.Forward` (HTTP and WebSocket) with forwarded-principal trust only over member mTLS
  - `AllocVMID`/`ReleaseVMID`, `/cluster/nextid`, the `/cluster/resources` fan-out hook, `cluster.*` events
  - CLI `archmox cluster status|nodes|pending|accept|reject|remove|invitations|recover`
- **Acceptance:**
  - Store conformance suite (shared with `store.Memory`): CAS create/update/delete, Txn atomicity, Watch ordering, a revision that never decreases.
  - In-process multi-node tests (3 daemons on 127.0.0.1:18007..18009 with a fake Tailscale client):
    - single-node bootstrap
    - join of a fresh node (auto)
    - join requiring consent (`accept_invitations: never`), accepted on the candidate
    - VMID conflict leading to `incompatible`
    - a 2-node cluster where the second node is a nonvoter, and losing it keeps writes working
    - a 3-node cluster tolerating one failure
    - removal
    - `recover --standalone`
    - forwarding a request to another node with the RBAC evaluated there
    - forwarding a WebSocket
  - Security tests: hello needs a tagged WhoIs; join-offer without a member cert is refused; join with a reused/expired secret is refused; a forwarded-principal header over non-mTLS is ignored.
  - Live read-only integration (`integration` tag): discovery against the real tailnet lists no candidates (no `tag:archmox` peers today) and does not error. The local node appears in `/cluster/status` as `single`.
- **Root:** none for tests (bind to 127.0.0.1 high ports). The real daemon runs as root (WP-core).
- **Milestones:** M1 (single-node Raft, status, discovery, pending UI support). The join flow is implemented in M1 too (user requirement), even though only one node exists.

### WP-vm: libvirt VM layer (very-hard)

- **Owned:** `internal/vm/`, `internal/qmp/`, `internal/hypervisor/` (consumer contract), `internal/cli/vm.go` (`archmox vm ...`, qm-like).
- **Inputs:** ARCHITECTURE §5. OpenAPI tag `qemu`. `storage.Manager`, `network.Resolver`, `cluster.Service` (all may be nil or faked early). Fixtures in `internal/vm/testdata/` (ubuntu2204 inactive/live XML from this host).
- **Outputs:**
  - go-libvirt connection management with reconnect and an event loop
  - `VMConfig` ↔ XML parse and **merge renderer** (§5.2)
  - create (disk allocation via storage, ISO/cdrom, OVMF/secure boot, swtpm TPM, machine pinning, cloud-init NoCloud ISO)
  - lifecycle tasks, status/current with agent IPs and needs-restart, the pending/hotplug model
  - resize, move_disk (libvirt blockcopy), clone (full/linked), template, snapshots via libvirt (internal qcow2; storage-native via `storage.Manager` where supported)
  - VNC proxy (socket and TCP endpoints), serial termproxy, agent commands, unlock, delete with disk cleanup
  - `hypervisor.Driver` implementation (used by adopt and backup), `Reconciler` for kind `vm`
- **Acceptance:**
  - **Golden round-trip:** for every XML in `testdata/`, `render(parse(x), base=x)` is canonically equal to `x` (canonical = sorted attributes, normalized whitespace). `ubuntu2204.inactive.xml` keeps virtiofs, memfd, watchdog, rng, controllers and addresses byte-for-byte after canonicalization.
  - Merge tests: changing `memory.size`, `cpu.cores`, adding `net1`, or changing a disk's cache alters only those elements.
  - Integration (no root; uses storage `/var/lib/archmox-test` through a fake `storage.Manager` that returns paths readable by libvirt-qemu, or the real storage WP when merged): create `amx-test-9001` (q35, OVMF, 1 GiB, cloud-init, NIC on an isolated `amxtest0` network), start it, VNC WebSocket handshake returns the RFB banner, shutdown with timeout, snapshot create/rollback/delete, clone full, hot-add a disk and see it in the live XML, a cold-only change listed in `/pending`, delete it and its disks.
  - The needs-restart check: a guest whose `/proc/<pid>/exe` is unchanged reports false.
  - Never modifies domains without archmox metadata (test: listing `ubuntu2204` is read-only).
- **Root:** for storage paths outside the user's reach, swtpm state, and running the real daemon. Most integration tests run as ionutz via the libvirt group.
- **Milestones:** M2 (lifecycle, create, disks, NICs, display, needs-restart, unlock), M3 (consoles), M5 (hotplug/pending, cloud-init, templates, clones, snapshots, agent, move/resize).

### WP-ct: LXC containers (hard)

- **Owned:** `internal/ct/`, `internal/container/` (consumer contract), `internal/cli/ct.go` (`archmox ct ...`, pct-like), `packaging/systemd/archmox-ct@.service` (content; WP-pkg installs it).
- **Inputs:** ARCHITECTURE §10. OpenAPI tag `lxc`. `storage.Manager`, `network.Resolver`, `cluster.Service`.
- **Outputs:**
  - lxc config rendering, template index + download (SHA-256 verified)
  - create from vztmpl (unprivileged by default, idmap, subuid/subgid check)
  - in-rootfs setup per distro family (hostname, network, root password/keys)
  - lifecycle via `archmox-ct@<vmid>.service` (systemd D-Bus), status (cgroup v2 stats, IPs via `lxc-info`)
  - console/shell termproxy (pty), mount points and bind mounts, resize, move_volume, snapshots and clones via `storage.Manager`, pending changes, freeze/unfreeze
  - `container.Driver`, `Reconciler` for kind `ct`
- **Acceptance (root tag):**
  - Create `amx-test-9101` from a Debian 13 and an Alpine template on test storage, with a NIC on the `amxtest0` network.
  - Start it; DHCP gives an IP; `exec` of `cat /etc/hostname` matches.
  - Console WebSocket shows a login prompt.
  - Memory limit is visible in the cgroup.
  - Snapshot and rollback restore a file. A linked clone of a template boots.
  - `systemctl restart archmoxd` leaves the container running.
  - Delete removes the volumes.
  - Unit tests: config rendering golden files, per-distro network file generation.
- **Root:** yes (lxc, subuid, cgroups). The `lxc` and `lxcfs` packages must be installed first (WP-pkg dependency, or `pacman -S lxc lxcfs` by the user).
- **Milestones:** M8.

### WP-storage: storage plugins, volumes, disks (hard)

- **Owned:** `internal/storage/`, `internal/cli/storage.go` (`archmox storage ...`, pvesm-like).
- **Inputs:** ARCHITECTURE §11. OpenAPI tag `storage` (except `prunebackups`). `store.Store`, tasks.
- **Outputs:**
  - the `Manager` implementation
  - plugins `dir` (with nocow), `btrfs`, `lvmthin`, `nfs` (transient systemd mount units), and `zfspool` (registered only if `zfs` exists)
  - volume naming and listing per content type, alloc/free/resize/snapshot/clone/path/features
  - `FindByPath` and `Ensure` for adoption (dir storages accept top-level image files for adopted guests)
  - upload (multipart, streamed to a temp file on the target storage, checksum) and download-url tasks
  - storage status and RRD feed
  - `disks/*` (lsblk JSON, smartctl, guarded destructive operations), `scan/nfs`
  - `Reconciler` for kind `storage`
  - default `local` storage seeding on first start
- **Acceptance:**
  - Unit: volid parsing/naming, `FindByPath` mapping.
  - Root tag:
    - a dir storage on a btrfs test dir gets `+C` on `images/` (lsattr shows C) and a qcow2 alloc/resize/snapshot/clone/free cycle works
    - a btrfs plugin subvolume per disk with snapshot and rollback
    - lvmthin on a loop device (`losetup` of a sparse file in `/var/lib/archmox-test`): alloc/snapshot/clone/free, then the loop is detached
    - NFS against a local `nfs-server` export of a test dir, only if `nfs-utils` is installed (skipped otherwise); the mount is visible from the host namespace (`findmnt` outside the daemon)
    - destructive disk operations refuse the root NVMe and anything mounted
  - Upload of a 10 MiB ISO with a correct checksum succeeds; a wrong checksum fails and leaves no file.
- **Root:** yes (chattr, losetup, LVM, mounts).
- **Milestones:** M2 (dir, volumes, content, upload/download, defaults), M5 (lvmthin, nfs, disks), btrfs as ADV in M5 if time allows.

### WP-net: networking and firewall (hard)

- **Owned:** `internal/network/`, `internal/firewall/`, `internal/cli/network.go` (`archmox network ...`, `archmox firewall ...`).
- **Inputs:** ARCHITECTURE §12. OpenAPI tags `network` and `firewall`. `store.Store`, tasks.
- **Outputs:**
  - the `Resolver` implementation
  - libvirt network management (create/update via XML merge, leases, adoption `RegisterLibvirt`)
  - backends: NetworkManager (D-Bus, connections `archmox-*`, Checkpoint API) and networkd (files + reload)
  - pending → apply → confirm with auto-revert, `docker_compat` DOCKER-USER rules
  - `Reconciler` for kind `network`
  - firewall compiler (`inet archmox`, `bridge archmox`, atomic replace, macros, anti-lockout validation), guest NIC rules keyed by tap/veth, log viewer
- **Acceptance:**
  - Unit: NM settings dicts and networkd file rendering (golden files), firewall compile (golden nft scripts), anti-lockout refusal.
  - Root tag:
    - create bridge `amxtbr0` (no ports, static 10.250.0.1/24) via the NM backend, apply, then confirm; it exists and NM shows connection `archmox-amxtbr0`
    - apply a change and don't confirm; it reverts after the timeout (use 10 s)
    - an isolated libvirt network `amxtest0` with its leases endpoint
    - a DOCKER-USER rule present while `amxtbr0` exists, removed with it, with no other DOCKER-USER rule changed (diff `iptables -S DOCKER-USER` before/after)
    - the firewall test table `archmox_test` loads and is removed; `nft list tables` is otherwise unchanged
  - Read-only integration: `GET /nodes/{node}/network` lists `enp86s0` (physical), `default` and `sportradar` (libvirt, after adoption or as unmanaged discovered entries) without modifying anything.
- **Root:** yes.
- **Milestones:** M2 (Resolver + libvirt networks for adoption), M4 (bridges/bonds/VLANs, apply/revert, DNS integration with WP-core), M6 (firewall).

### WP-ui: web UI (hard)

- **Owned:** `web/` (except `web/embed.go`, which WP-core may touch).
- **Inputs:** `api/openapi.yaml` (generate types with `openapi-typescript` into `web/src/api/schema.d.ts`), ARCHITECTURE §5.4 (console protocols), §7 (cluster UX), §8.3 (CSRF headers).
- **Outputs:** a React 19 + TypeScript + Vite SPA built into `web/dist/`.
  - Layout: resource tree (Server view; Tag view later), a global task bar fed by SSE, search.
  - Datacenter summary, nodes with a **"Pending nodes"** panel (accept/reject, state badges, conflicts), invitations panel, cluster status.
  - Node: summary graphs, services, journal, network (pending diff, apply with a countdown and auto-confirm), DNS/time, host shell.
  - VM: create wizard, summary, hardware editor with pending markers, options, cloud-init, snapshots tree, console (noVNC), serial (xterm.js), "adopted" badge with the list of preserved unmodeled elements.
  - CT: wizard, resources, network, console.
  - Storage: content browser, upload, download from URL.
  - Access: users, groups, roles, ACL, tokens (secret shown once).
  - Firewall, backup jobs, adoption wizard (scan → plan → adopt).
  - Login: if `GET /access/me` works (Tailscale), there is no login screen. Otherwise a PAM/local form. All unsafe requests send `X-Requested-With: archmox` and the CSRF token when present. Light/dark theme.
  - A mock mode (`npm run dev:mock`) with MSW handlers generated from OpenAPI examples, so the UI progresses without a backend.
- **Acceptance:**
  - `npm ci && npm run build` produces `web/dist/index.html`. `npm run lint` and `npm run typecheck` are clean.
  - Playwright smoke tests in mock mode: create-VM wizard submits the expected JSON; pending-node accept calls the right endpoint; the network apply countdown confirms.
  - Against a dev daemon through the proxy socket: the VM console connects to a test VM.
  - Bundle under 2 MB gzipped (noVNC and xterm lazy-loaded).
- **Root:** no.
- **Prereqs:** Node 26 and npm (present via mise).
- **Milestones:** M3 (shell, tree, consoles, tasks), with feature views following the backend milestones.

### WP-pkg: PKGBUILD, systemd units, install (normal)

- **Owned:** `packaging/` (except the content of files marked as owned by another WP), `Makefile` targets `pkg`/`install-dev` (coordinate with WP-core).
- **Inputs:** ARCHITECTURE §16, §17, §20.
- **Outputs:**
  - `PKGBUILD`: local source from the repo checkout, vendored Go modules, prebuilt web assets via `make web` in `prepare()`, PIE build, `backup=()`
  - units, sysusers, tmpfiles, PAM file, pacman hooks, `archmox.install`
  - `/usr/share/archmox/archmox.yaml.example` (from ARCHITECTURE §6.1)
  - a `namcap`-clean package
  - `docs/INSTALL.md` (build, install, first-run steps, serve enablement, uninstall)
- **Acceptance:**
  - `makepkg -f` in `packaging/` builds `archmox-*.pkg.tar.zst`; `namcap` reports no errors.
  - Root: `pacman -U` installs it; `systemctl enable --now archmoxd archmox-proxy` brings both up; `archmox version` works as root; `systemd-analyze security archmox-proxy` exposure ≤ 2.0.
  - `systemctl restart archmoxd` does not affect running guests (`ubuntu2204` uptime unchanged).
  - `pacman -R archmox` leaves `/var/lib/archmox` and all guests in place.
  - `archmox-serve` is enabled only after the user confirms. It then adds `https:8006` to `tailscale serve status` and leaves the other five ports unchanged; `systemctl stop archmox-serve` removes only 8006.
- **Root:** yes (install, units).
- **Milestones:** M1.

### WP-ansible: collection, Docker runner, agent skill (normal)

- **Owned:** `ansible/`, `skills/archmox-ansible/`.
- **Inputs:** `api/openapi.yaml`, ARCHITECTURE §6 and §19, the user preference to run Ansible from a Docker container against the host (nothing installed on the host).
- **Outputs:**
  - collection `archmox.platform`:
    - `galaxy.yml`
    - role `archmox_node` (install from a local pkg file, template archmox.yaml, enable units, optional serve and ufw 8007, initial apply)
    - modules `archmox_apply`, `archmox_vm`, `archmox_ct`, `archmox_storage`, `archmox_volume`, `archmox_network`, `archmox_user`, `archmox_acl`, `archmox_token`, `archmox_cluster_node`, `archmox_adopt`, `archmox_info`
    - `module_utils/archmox.py` (unix socket or HTTPS + token; task waiting; problem+json errors)
    - check mode and diff everywhere
  - `ansible/docker/Dockerfile` (python + ansible-core, pinned), `ansible/run.sh`
  - example playbooks (`site.yml`, `adopt.yml`, `vms.yml`)
  - `skills/archmox-ansible/SKILL.md` kept in sync with the modules
- **Acceptance:**
  - `ansible-test sanity` in the container passes for the collection.
  - Against a dev daemon: `archmox_storage`/`archmox_vm` create a test VM `amx-test-9050`; the second run has `changed=false`; check mode reports the change without applying it; `state: absent` removes it.
  - `run.sh --check site.yml` against omarchyhq completes without changes to the host (check mode).
  - The skill passes a review: an agent following only SKILL.md can write a correct playbook for "two VMs from a cloud image with cloud-init on the default network".
- **Root:** become on the target, for real runs only.
- **Milestones:** M1 (role + apply module), then modules follow their backend milestones.

### WP-migrate: adoption of the live VM and networks (hard)

- **Owned:** `internal/adopt/`, `internal/cli/adopt.go`, `docs/ADOPT-RUN.md` (the runbook).
- **Inputs:** ARCHITECTURE §15. OpenAPI tag `adopt`. `hypervisor.Driver` (ParseXML, SetMetadata, DomainXML), `storage.Manager` (Ensure, FindByPath), `network.Resolver` (RegisterLibvirt), `cluster.Service` (AllocVMID). Fixtures in `internal/adopt/testdata/`.
- **Outputs:**
  - scan/preflight with host checks
  - backup writer (§15.2)
  - an idempotent, resumable `adopt` task (networks → storage → VM → metadata → autostart policy)
  - `release`, the backups listing
  - CLI `archmox adopt scan|vm|network|release|backups`
  - the runbook with exact commands and rollback
- **Acceptance:**
  - Unit: the plan for the ubuntu2204 fixture equals
    - VMID 100, `virtio0: libvirt-images:ubuntu2204.qcow2`, `sata0` cdrom seed ISO
    - `net0` on `default`, `memory.shared: true`, `vnc_listen 127.0.0.1:5900`
    - issues listing virtiofs/watchdog/rng as preserved (info)
  - Integration on a **throwaway clone** first: define `amx-test-9090` from a copy of the fixture XML with a fake small disk and an `amxtest0` network, start it, adopt it. The domain stays running with unchanged uptime, `dumpxml --inactive` diff vs backup = the metadata element only, and release restores the XML exactly.
  - **Final run on the real objects** (only after the user approves the runbook): adopt `default`, `sportradar`, then `ubuntu2204`. Verify the same invariants plus: guest agent ping OK, guest IP unchanged, `docker ps` and `systemctl is-active docker ufw libvirt-docker-forward` unchanged, Tailscale serve status unchanged.
- **Root:** yes for the final run (backup of root-only state, PAM-free root API). Clone tests work via the libvirt group.
- **Depends on:** WP-vm (parse + metadata), WP-storage (Ensure/FindByPath), WP-net (RegisterLibvirt), WP-cluster (AllocVMID; a fake is OK until it is ready). Starts in wave 1 with fakes; the final run is in wave 2.
- **Milestones:** M2.

### WP-backup: backup and restore (hard; wave 2)

- **Owned:** `internal/backup/`, `internal/cli/backup.go`.
- **Inputs:** ARCHITECTURE §14 (scheduler), §13. OpenAPI tag `backup`. `hypervisor.Driver`, `container.Driver`, `storage.Manager`.
- **Outputs:**
  - `vzdump` tasks: VM via libvirt `virDomainBackupBegin` (push to a qcow2 per disk) plus config JSON packed into `vzdump-qemu-<vmid>-<ts>.tar.zst`; CT via a tar of the rootfs (snapshot mode when the storage supports snapshots, else suspend/stop)
  - guest-agent fsfreeze, restore (new VMID, unique MACs, target storage), scheduled jobs (systemd calendar parsing, repeat-missed), retention/prune with dry-run, protected flag, notes
  - notification target (sendmail/webhook)
  - `Reconciler` for `backup_job`
- **Acceptance:** back up a running `amx-test-9001` in snapshot mode while it stays running; restore it to 9002; it boots and the files match. A prune dry-run matches the expected keep set (table tests). A job runs on schedule in a test with a fake clock.
- **Root:** yes.
- **Open:** archive format (see §6, Q8).
- **Milestones:** M7.

## 3. Phase 0 baseline dependencies (WP-core adds them all at once)

```
gopkg.in/yaml.v3
github.com/spf13/cobra
github.com/digitalocean/go-libvirt
github.com/hashicorp/raft
github.com/hashicorp/raft-boltdb/v2
go.etcd.io/bbolt
github.com/godbus/dbus/v5
github.com/coreos/go-systemd/v22
github.com/msteinert/pam/v2          (cgo; build tag "pam")
golang.org/x/crypto                  (argon2id)
github.com/coder/websocket           (WebSocket server/client)
github.com/kdomanski/iso9660         (cloud-init NoCloud ISO)
```

Prerequisite before phase 0: **Go is not installed on omarchyhq.** The user runs `sudo pacman -S go` (extra has 1.27.3). The skeleton was written without a compiler. Phase 0 begins with `go build ./... && go vet ./...` and fixing anything the architect missed.

## 4. Schedule (waves)

| Wave | Work packages (parallel) | Exit criteria |
|---|---|---|
| 0 | WP-core phase 0 (about 1 day; others may read code and write fakes) | build/vet/test green, cobra CLI, tasks, YAML config |
| 1 | WP-core, WP-auth, WP-cluster, WP-vm, WP-storage, WP-net, WP-ct, WP-ui, WP-pkg, WP-ansible, WP-migrate (with fakes) | M1 + M2 demo: package installed, daemon up, UI on tailnet port 8006 via Tailscale login, test VM lifecycle, adoption plan for ubuntu2204 shown (dry run) |
| 2 | WP-migrate (real adoption, after user approval), WP-backup, plus wave 1 continuing to M3 through M6 | ubuntu2204 managed in place; consoles; networking with revert; RBAC/firewall |
| 3 | WP-ct (M8), WP-backup (M7) completion, hardening, docs | all CORE features M1 through M8 |

Milestone → WP map: **M1** core, auth, cluster, pkg, ansible (role). **M2** vm, storage, net (libvirt part), migrate. **M3** ui, core (host, stats), vm (consoles). **M4** net. **M5** vm, storage, core. **M6** auth, net (firewall), ui. **M7** backup, core (updates). **M8** ct.

## 5. Contract changes (append-only log)

| Date | WP | Change | Agreed by |
|---|---|---|---|
| 2026-11-26 | architect | Initial contracts (internal/api, config, store, server, auth, consumer interfaces, openapi.yaml) | n/a |
| 2026-11-26 | WP-core | Additive: `api.TaskLog{total, lines}` is the body of `GET /nodes/{node}/tasks/{upid}/log` (OpenAPI schema `TaskLog`, same shape as the former inline schema). | n/a (additive) |
| 2026-11-26 | WP-core | `config.Config.Resources` has yaml tag `-`: `config.Load` decodes the `resources:` key separately through encoding/json into `api.ApplyRequest` (API snake_case names, unknown fields rejected, `owner` defaults to `config`, `dry_run` refused). File format unchanged. New helpers `config.Parse`, `Config.StateFile`, `config.FormatError`. | n/a (no format change) |
| 2026-11-26 | WP-core | `tasks.Manager` implemented by `tasks.LocalManager` (`tasks.Open(tasks.Options{...})`, `Close`). Spec semantics documented: `User` defaults to `root@pam`; `ID` defaults to `VMID`; Type/ID/User must not contain `:` or `/`; `Lock` is the `lock` field of the guest config doc (`KeyVM`, else `KeyCT`), CAS-set at Start (fail fast `locked`), cleared at end only if unchanged, skipped for `LockCreate` when the config doesn't exist yet; workers that rewrite the config must keep `lock`. `Stop` on a finished task is a no-op. `Log` limit <= 0 = all. Events `task.start`/`task.end` carry the `api.Task` JSON. | n/a (implementation of the existing interface) |
| 2026-11-26 | WP-core | `server`: `Init` returns an error (instead of panicking) on invalid/conflicting route patterns; `Server.Handler()` and `server.WithConnInfo(ctx, auth.ConnInfo)` added for tests and other listeners; a request without transport ConnInfo is treated as `PeerUID: -1` (previously the zero value meant uid 0). | n/a (additive / security fix) |
| 2026-11-26 | WP-core | CLI framework is cobra: `cli.Register(func(*cli.App) *cobra.Command)` replaces the skeleton's `Register(cli.Command)`. `App` helpers: `Client()`/`Do(ctx, method, path, body, out)`, `Print(v, cols...)` (honours `-o json|yaml|table`), `RunTask(ctx, method, path, body)` / `FinishTask(ctx, upid)` (wait + stream log to stderr, exit 1 unless ok; `--async` prints the UPID), `WaitTask`, `LocalNode(ctx)`, `cli.TaskPath(upid, suffix)`. Built-in commands: `version`, `api` (pvesh), `task list|status|log|wait|stop`. Exit codes: 0 ok, 1 error, 2 usage. | n/a (planned in §2 WP-core) |
| 2026-11-26 | WP-core | `server.Route.Public` (handler runs with an empty Principal when authentication fails; login and realm list). Optional `server.Reloader` interface + `Server.Reload(ctx, cfg)` (SIGHUP); `Deps.Config` is never swapped. `server.ConnInfoFrom(ctx)`, `server.WriteError`/`WriteJSON` for Raw handlers. Audit log line (`principal method path status upid`) for every non-GET request. | n/a (additive) |
| 2026-11-26 | WP-core | `config.Config.ResourcesJSON` (raw JSON of `resources:` with `owner` filled in) so the apply engine sees field presence. | n/a (additive) |
| 2026-11-26 | WP-core | Apply engine: `apply.ParseRequest`, `Registry.Plan` → `Plan{Changes, Skipped}`, `Plan.Execute` (creates/updates in `Order()`, deletes in reverse), `Plan.CheckPerms`; optional `apply.PermReconciler` (`Perms(change, desired) []apply.PermReq`, all must pass; else `apply.DefaultPerm`); helpers `apply.Fields`/`Overlay`/`HasField`; action constants `apply.Action*`. `POST /apply` returns `ApplyResult` (200) with `upid` of the `apply` task when something changes; `prune` requires a non-empty `owner`; kinds without a reconciler → 501 `not_supported` (the config file skips them with a log line). | n/a (WP-core owns apply) |
| 2026-11-26 | WP-core | Additive API types: `api.ClusterOptions`/`NextIDRange` (schema already in the spec), `api.Updated` (the `Updated` response), `api.Digest(rev)`, `api.RateLimited` / `CodeRateLimited` (429). `system.Module.AddResourceSource` / `SetClusterTaskSource` are the fan-out hooks for `/cluster/resources` and `/cluster/tasks` (WP-cluster). | n/a (additive) |
| 2026-11-26 | WP-auth | Pools: `api.Pool`, `store.KeyPool` (`/access/pools/<id>`), privileges `Pool.Allocate`/`Pool.Audit` (roles `PoolAdmin`, `PoolUser`; Auditor gains `Pool.Audit`), `ApplyRequest.Pools` (kind `pool`), OpenAPI `/pools`, `/pools/{poolid}`. An ACL on `/pool/<id>` is unioned into the privileges on member guests/storages. | n/a (additive) |
| 2026-11-26 | WP-auth | `api.ManagedByTailscale = "tailscale"`: users/ACL entries generated from `auth.tailscale.users` use this owner (not `config`) so they are re-synced and removed with the mapping at start/reload, independently of `resources.prune`. | WP-auth (deviation from §6.2 wording, documented) |
| 2026-11-26 | WP-auth | `auth.HdrOrigin` (`X-Archmox-Origin`, set by the proxy to the origin it was reached at; compared with the browser `Origin` on unsafe ticket/tailscale requests), `auth.HdrRequestedWith`. `auth.HdrForwarded` format fixed: base64url (no padding) of the JSON `auth.Principal`, honoured only when `ConnInfo.ClusterPeer` is set. | n/a (additive) |
| 2026-11-26 | WP-pkg | `archmox-serve.service` runs `/usr/lib/archmox/archmox-serve up\|down` (bash + jq helper in `packaging/libexec/`, tested offline) instead of `archmoxd tsserve up\|down`, so the unit works without a Go subcommand; `tsserve` in WP-core is now optional. Same rules (own port only, no reset). `archmox-qemu.hook` runs `/usr/lib/archmox/qemu-check` (scans /proc for replaced QEMU binaries, prints a warning, then best-effort `archmox node needs-restart --notify`). PKGBUILD: `jq` dependency; static `pkgver` (makepkg rewrites `pkgver()` results into the file). `packaging/spdx.sh` + `make spdx`/`spdx-check`: SPDX headers added to all existing Go/TS/py/sh files (header-only edits in other WPs' files; re-run `make spdx` after merging). `LICENSE` = AGPL-3.0 text. | n/a (packaging) |
| 2026-11-26 | WP-ansible | No contract change. Assumptions the modules rely on (backend WPs: please keep): `POST /apply` with `vms`/`cts` entries that carry `vmid`+`node` diffs existing guests and leaves an existing disk slot's `"<storage>:<GiB>"` volume alone (no re-allocation); `GET /nodes/{node}/{qemu,lxc}/{vmid}/config` answers 404 for a missing guest; `GET /cluster/resources?type=qemu|lxc` rows carry `name` (CT: hostname) and `vmid`; `GET /nodes/{node}/storage/{s}/content?content=` lists volumes with `volid`; POST create accepts `managed_by`; `GET /nodes/{node}/network/{id}` returns `pending`; adopt dry run answers 200 with the plan. Modules send header `X-Requested-With: archmox`. | n/a |
| 2026-11-26 | WP-storage | `storage.Manager` unchanged. `storage.Module.Manager()` now returns a non-nil `*storage.LocalManager` from construction (usable after `Init`); `Module.Local()` exposes it with extra helpers (`NodeStatus`, `Status`, `ListContent`, `Info`, `References`, `Create`/`Update`/`Delete`, `SeedDefaults`) for WP-core's stats collector and tests. `storage.Plugin` (WP-storage internal) gained `Info(ctx, cfg, volname)`. | n/a (additive) |
| 2026-11-26 | WP-storage | Volume conventions for consumers (documented in `internal/storage/storage.go`): `Alloc` with format `"subvol"` (or a name `subvol-*`) creates a container rootdir; `Path` returns format `"subvol"` for directory volumes (dir/nfs/btrfs) and `"raw"` for lvmthin rootdirs (thin LV with ext4, LV tag `archmox-rootdir`). Rootdir volumes live in `images/<vmid>/subvol-...` (Proxmox layout), not `private/`. btrfs image volnames are `<vmid>/vm-<vmid>-disk-<n>.raw` (subvolume `images/<vmid>/vm-<vmid>-disk-<n>/` holding `disk.raw`) instead of `<vmid>/vm-<vmid>-disk-<n>/disk.raw`. Dir storages accept top-level image/ISO volnames (`libvirt-images:ubuntu2204.qcow2`). Linked clones on dir/nfs do not require a `base-` volume (the VM layer marks templates). | n/a (WP-storage owned) |
| 2026-11-26 | WP-net | Additive: `api.FirewallGroup`, `api.FirewallIPSet`, `api.IPSetEntry`, `api.FirewallRuleset`; OpenAPI paths `/cluster/firewall/groups[/{group}[/{pos}]]`, `/cluster/firewall/ipset[/{name}[/{cidr}]]`, `/nodes/{node}/firewall/ruleset`, and a `moveto` query parameter on the firewall rule PUT operations. New rules are inserted at position 0 (Proxmox semantics). | n/a (additive) |
| 2026-11-26 | WP-net | `network.Backend` (WP-net-internal contract): `Apply` takes `ApplyOptions{RollbackTimeout}` and a `Commit(ctx, Checkpoint)` method was added; `Checkpoint` has JSON tags. `network.Module.Resolver()` returns the module itself (non-nil before `Init`; calls before `Init` return `unavailable`). `Resolve` falls back to unmanaged live libvirt networks (read-only); `FindByBridge`/`FindByLibvirtNetwork` only report registered networks. `RegisterLibvirt` stores `managed_by: adopt`, `libvirt.adopted: true` and is idempotent. Store keys under `/network/<node>/<id>/pending` hold pending host-interface changes. | n/a (owned by WP-net) |
| 2026-11-26 | WP-net | Convention for WP-vm/WP-ct (firewall keys guest rules by host interface name): VM NIC `netN` of VMID V is `tap<V>i<N>` (libvirt `<target dev=.../>`), CT NIC `netN` is `veth<V>i<N>` (`lxc.net.N.veth.pair`). Adopted guests keep their `vnetX` names and get no guest-level firewall until they are renamed. | proposal; WP-vm, WP-ct to confirm |
| 2026-11-26 | WP-vm | Additive, OpenAPI tag `qemu`: `POST /nodes/{node}/qemu/{vmid}/monitor` (root only; read-only QMP allow-list / HMP `info ...`, ARCHITECTURE §5.3). The `termproxy/ws` description now states the WebSocket protocol (Proxmox termproxy framing: server "OK" then raw output; client `0:<len>:<data>`, `1:<cols>:<rows>`, `2`). | n/a (additive) |
| 2026-11-26 | WP-vm | Additive methods on the `hypervisor.Driver` implementation (`*vm.driver`, not on the interface): `Register(ctx, cfg, baseXML)` stores config + base XML of an adopted domain without any libvirt call, `Forget(ctx, vmid)` deletes the guest documents, `Config(ctx, vmid)`. WP-migrate may type-assert `interface{ Register(...); Forget(...) }` or ask for them to be lifted into the interface. `ParseXML` returns `path:/abs` volids and NIC `network` = libvirt network/bridge name; the caller maps them with `storage.FindByPath` / `network.FindByLibvirtNetwork`. | n/a (additive) |
| 2026-11-26 | WP-vm | New vm-owned store key `/guests/qemu/<vmid>/cloudinit` (`{"hash": ...}`, input hash of the generated NoCloud ISO); `/guests/qemu/<vmid>/pending` holds `{"live": {key: value-the-running-guest-uses}}` (see `internal/vm/store.go`). `/guests/qemu/<vmid>/snapshots/<name>` holds the config at snapshot time. | n/a (keys under the vm prefix) |
| 2026-11-26 | WP-vm | Events: `guest.status` (`{vmid, status}`) and `guest.config` (`{vmid, ...}` or the VMConfig) with `ID: "qemu/<vmid>"`. Nil consumer contracts are tolerated: without `storage.Manager` only `path:` volumes work (no allocation/clone/cloud-init); without `network.Resolver` a NIC `network` is used as a libvirt network name; without `cluster.Service` VMIDs are reserved directly at `/cluster/vmids/<vmid>`. | n/a |
| 2026-11-26 | WP-ct | No contract file changed. Conventions other WPs rely on: (1) console WebSocket (`.../termproxy/ws?vncticket=`) speaks the Proxmox termproxy protocol: server sends raw output as binary messages; client sends text `0:<len>:<data>` (input), `1:<cols>:<rows>:` (resize), `2` (keepalive); tickets are one-time, 60 s, bound to principal + vmid, node-local. (2) Host-side CT NIC is `veth<vmid>i<n>` (firewall key). (3) `storage.Manager` expectations: `Alloc(..., format "subvol")` returns a directory volume for content `rootdir` (`"raw"` on lvmthin, formatted ext4 by ct); `Path` resolves a not-yet-existing `<storage>:vztmpl/<file>` (template download target); `Features().Snapshot/Clone/LinkedClone` gate CT snapshots and clones. (4) With `cluster.Service` nil, ct reserves VMIDs by CAS on `/cluster/vmids/<vmid>` itself. (5) Unprivileged CTs need a root range in `/etc/subuid`/`/etc/subgid` (lxc-start uses newuidmap); ct appends `root:<first free 65536-aligned block>:65536` when missing, never changing existing lines. | n/a (no contract change) |
| 2026-11-26 | WP-cluster | Additive to `server.Deps`: `API http.Handler`, set by `Server.Init` to the full API mux before any module `Init` runs. The cluster peer listener (port 8007) serves forwarded `/api/v1/...` requests through it in-process with `auth.ConnInfo{PeerUID: -1, ClusterPeer: <member name>}`, so WP-auth's authenticator can trust `X-Archmox-Forwarded-Principal` only when `ConnInfo.ClusterPeer != ""`. | n/a (additive; WP-core to confirm) |
| 2026-11-26 | WP-cluster | Additive to `api.GuestIndexEntry`: `orphaned` (bool, omitempty). Set by `DELETE /cluster/nodes/{node}?force=1` and by `recover --standalone` for guests of dropped nodes; the VMID stays reserved. OpenAPI schema updated. | n/a (additive) |
| 2026-11-26 | WP-cluster | New OpenAPI paths in the cluster/peer sections: `POST /cluster/recover` (root only; body `{standalone: true, confirm: <node>}`), `POST /peer/v1/join-decline`, `GET /peer/v1/ping`, `POST /peer/v1/store/apply`, `GET /peer/v1/store/index`, `POST /peer/v1/renew`, `POST /peer/v1/leader/{op}`, `/api/v1/{path}` on the peer port (forwarded API). `cluster.OpenStore` returns `*cluster.Store` (a `store.Store`); the module finds its `*cluster.Node` behind `Deps.Store`, so `cmd/archmoxd/main.go` is unchanged. `cluster.Service` is unchanged; `*cluster.Node` additionally offers `AcceptRole`, `Scan`, `Unreject`, `Fanout` (the `/cluster/resources` and `/cluster/tasks` fan-out hook, 2 s default timeout) and `RecoverStandalone`. Events: `cluster.pending` (data: PendingNode), `cluster.member` (data: `{node, id, action: joined|removed|recovered}`), `cluster.invitation` (data: Invitation). Tasks: `clusterjoin` (leader: ID = candidate name; candidate: ID = cluster name), `clusterremove`. | n/a (additive) |
| 2026-11-26 | integration | `auth.EncodeForwarded`/`DecodeForwarded`: the one format of `X-Archmox-Forwarded-Principal` (base64url, no padding, of the JSON `auth.Principal`), used by the cluster forwarder/fan-out and the access authenticator. Additive `system.ClusterResourceSource` + `Module.SetClusterResourceSource` (fan-out with the caller's principal). `/cluster/resources` and `/cluster/tasks` do not fan out for requests with `Method == cluster` (no recursion). `cluster.Node.RemoteResources`/`RemoteTasks` keep only rows whose `node` is the answering member; an unreachable member yields a `node/<name>` row with status `offline`. cmd/archmoxd adds live rows for local guests (driver Status) and storages (`LocalManager.NodeStatus`). No guest/storage RRD hooks exist yet (only node rrddata). | integrator |
| 2026-11-26 | WP-ui | Additive: `api.ClusterStatus.policy` (`api.ClusterPolicy{auto_accept, accept_invitations, discovery_enabled, discovery_tags, discovery_interval, max_voters}`, OpenAPI `ClusterPolicy`, read-only) so the Cluster page can show the join policy of `cluster.*` in archmox.yaml. WP-cluster fills it from the loaded config; the UI copes with it missing. | n/a (additive) |
| 2026-11-26 | WP-ui | Additive: `api.FirewallRule.moveto` (`*int`, OpenAPI `moveto`, writeOnly): on `PUT .../firewall/rules/{pos}` it moves the rule to that position (the UI's up/down arrows). Servers that ignore it only lose reordering. | n/a (additive) |
| 2026-11-26 | WP-ui | termproxy WebSocket framing (ARCHITECTURE §5.4 said only "xterm.js protocol"), used by the UI for `.../termproxy/ws` (node shell, VM serial, CT console): URL `...?vncticket=<ticket>` (or `ws_path` from the ticket response). Server → client: binary (or text) frames = terminal output bytes. Client → server: binary frames = input bytes (UTF-8); text frames = JSON control `{"type":"resize","cols":N,"rows":M}` (sent on open and on every resize) or `{"type":"ping"}` (every 30 s, ignore). vncwebsocket is raw RFB with subprotocol `binary`; the UI also offers the ticket as VNC password if the server asks. WP-core/WP-vm/WP-ct implement it. | WP-core, WP-vm, WP-ct to confirm |
| 2026-11-26 | WP-ui | `go.mod`: `ignore ./web/node_modules ./packaging/src ./packaging/pkg` (Go ≥ 1.25 directive) so `go build/vet/test ./...` don't pick up Go sources shipped inside npm packages (flatted does) and PKGBUILD `check()` doesn't fail on makepkg's unreadable `packaging/pkg`. `web/dist` is emptied by every `npm run build`; a Vite plugin re-creates `dist/.gitkeep`. | n/a (build hygiene) |
| 2026-11-26 | integration | **One terminal WebSocket protocol** (supersedes the WP-vm "Proxmox termproxy framing" and WP-ct console rows above; WP-ui's framing wins): package `internal/termws` (`ReadInput`, `Output`, `ParseControl`) used by the VM serial console and the CT console/shell, and by the node shell when it is implemented. Server → client binary frames = output, no "OK" handshake; client → server binary frames = input, text frames = JSON `{"type":"resize","cols","rows"}` / `{"type":"ping"}`. OpenAPI response `TermWebSocket` on all three `termproxy/ws` paths. | integrator (WP-vm, WP-ct, WP-ui) |
| 2026-11-26 | integration | **Firewall `moveto`: one definition**, the write-only body field `api.FirewallRule.moveto` (WP-ui). WP-net's `?moveto=` query parameter is removed from the server, the CLI (`archmox firewall rule set <pos> moveto=N` now sends it in the body) and the OpenAPI spec (`components/parameters/moveto` deleted). The field is never stored. | integrator (WP-net, WP-ui) |
| 2026-11-26 | integration | `ClusterStatus.policy` is filled by WP-cluster's `/cluster/status` from the node's loaded config (`auto_accept`, `join.accept_invitations`, `discovery.{enabled,tags,interval}`, `max_voters`). | integrator |
| 2026-11-26 | integration | `make web-check` (generated `schema.d.ts` up to date, typecheck, lint, vitest; ~25 s); `make check` runs it when `web/node_modules` exists. `web/src/openapi-usage.test.ts`: `NOT_IN_UI` (root-only CLI ops, peer-port forwarded API) and `UI_TODO` (pools, firewall groups/ipsets/ruleset added by backend WPs; the test fails once the UI uses one so the list shrinks). | integrator |
| 2026-11-26 | integration | WP-net's NIC naming proposal confirmed: WP-vm renders `<target dev='tap<vmid>i<N>'/>` for archmox-created VMs (`vm.NICTarget`; also on hot-plug and on the next config render of existing VMs); adopted VMs (`libvirt.adopted`) keep `vnetX` and no `<target>`. WP-ct already used `veth<vmid>i<N>`. Documented in ARCHITECTURE §12. | integrator (WP-vm, WP-ct, WP-net) |
| 2026-11-26 | integration | Additive `api.CTConfig.ostemplate` (OpenAPI `CTConfig.ostemplate`, writeOnly; the create body's separate `ostemplate` property is gone, the field comes from CTConfig): create only, never stored, ignored for existing CTs. The `ct` reconciler now creates a missing CT that has `ostemplate` (action `create`, run synchronously in the apply task; unprivileged only, no host bind mounts; `Perms` adds Datastore.AllocateSpace, Network.Use and Datastore.Audit on the template storage). Ansible `archmox_ct` accepts `config.ostemplate` as well as the `ostemplate` option; `archmox_apply` and the skill docs updated. | integrator (WP-ct, WP-ansible) |
| 2026-11-26 | integration | Additive `config.NetworkConfig.UFWAllowBridges` (`network.ufw_allow_bridges`, `*bool`, unset = true): while ufw is active WP-net adds `ufw allow in on <br>` (comment `archmox:<br>`) for bridges and libvirt networks archmox creates and deletes only those rules with them (`network.UFW`). Ansible role var `archmox_ufw_allow_bridges`. **Pending user confirmation** (§6 Q12). | integrator |
| 2026-11-26 | WP-migrate | Additive `api.AdoptCandidate` fields `autostart`, `nets` (`api.AdoptNIC{slot, mac, source, network}`), `create_storages`, `register_networks`, `config` (the VMConfig of a dry run); OpenAPI `AdoptCandidate` updated, `adoptRelease` documents 404/409 and the same permission as `adopt` (root, or Sys.Modify on `/nodes/{node}` + VM.Allocate on `/vms`). New store key `store.KeyAdoptRecord(node, kind, name)` = `/adopt/<node>/<vm\|network>/<vmid\|name>` (`PrefixAdopt`), the record of what one adoption created (backup dir, networks, storages, autostart handover); release undoes exactly that. Task types `adopt` (ID = VMID or network) and `adoptrelease`. `GET /adopt/backups` lists only `<UTC 20060102T150405Z>[.n]` directories under `libvirt.backup_dir`; the last scan is kept as `scan-report.json` there. | n/a (additive) |
| 2026-11-26 | WP-migrate | WP-net: additive `(*network.Module).UnregisterLibvirt(ctx, name)` (not on `Resolver`; adopt type-asserts it), the inverse of `RegisterLibvirt`: deletes config + base XML of an adopted libvirt network, conflict while guests use it, no libvirt call. WP-vm: **bug fix** in `driver.SetMetadata`: the element passed to `virDomainSetMetadata` declared the namespace, which libvirt 12.8 rejects ("failed to create a new XML namespace"); it is now sent without declaration and prefixes (`setMetadataXML`), libvirt applies `archmox:` itself. Proven against real libvirt by `internal/adopt` integration tests. Adoption uses `Register` (create-only) + `Forget` and clears the `adopt` lock by CAS on the config document like the task manager. | WP-net, WP-vm (additive / fix) |

| 2026-11-26 | WP-backup | Additive `api.BackupJob` fields `protected`, `repeat_missed` and read-only `next_run`, `last_run`, `last_status`, `last_upid` (never stored with the job); `api.RestoreRequest.storage_map` (source → target storage) and `name`; new types `api.BackupJobState`, `api.BackupManifest`, `api.BackupFile`, `api.NotificationTarget` (+ `gotify` type with write-only `gotify_token`), `api.Notification`, `api.PackageUpdate`. Store keys `store.KeyBackupJobState(node, id)` = `/backup/state/<node>/<id>`, `store.KeyNotifications` = `/backup/notifications`. OpenAPI: `POST /cluster/notifications/test` (`NotificationTestResult`), `GET /nodes/{node}/updates/changelog` (`PackageChangelog`); schemas updated. Task types `vzdump` (ID = VMID, or the job id for multi-guest job runs), `qmrestore`, `vzrestore`, `prunebackups`, `updatecheck`. Event `node.updates` (`{count, new, affects}`). | n/a (additive) |
| 2026-11-26 | WP-backup | Additive methods outside the consumer interfaces (type-asserted by `internal/backup`, like adopt's): `vm` driver `BackupPush`, `DomainLabel`, `TPMStateDir`, `Restore`, `Destroy`; `ct` `*Driver` `Config`, `ArchiveVolumes`, `Restore`, `Destroy`. Fixes found by the real round trip: the cloud-init ISO volume is now `vm-<vmid>-cloudinit.raw` (dir storages refused `.iso` image names, so cloud-init failed on every dir storage); a CT daemon with its own `lxc.path` next to the packaged `archmox-ct@.service` uses transient units named `archmox-ct-<vmid>.service` (systemd refuses a transient unit named like a template instance). `scripts/route-drift.sh` skips operations tagged `peer` (`/api/v1/{path}` is the cluster-port forwarded API). | WP-vm, WP-ct (additive / fix) |

## 6. Open questions for the user

1. **Tag omarchyhq with `tag:archmox`?** Discovery and the plug-and-play join need candidates to be tagged. Tagging this host changes its tailnet identity from user-owned to tagged, which affects ACLs and the device list. It is needed only once a second node is added. It also requires a `tagOwners` entry in the tailnet policy. Default plan: leave it untagged for now.
2. **Tailnet policy edits:** who adds the grants for tcp:8006 (users → tag:archmox) and tcp:8007 (tag ↔ tag)? archmox only documents them (§9.2).
3. **ufw:** confirm that ufw allows the Tailscale serve ports on `tailscale0` (the existing serve ports work, which suggests it does). OK to add `ufw allow in on tailscale0 to any port 8007 proto tcp` when a second node arrives?
4. **VMID for ubuntu2204:** 100 is proposed.
5. **Autostart hand-over:** keep libvirt autostart on for ubuntu2204 (default, safest), or hand start-on-boot to archmox (`handover_autostart`)?
6. **Admin mapping:** `ionutz.jr@gmail.com` → Administrator on `/`. Any other tailnet users (the tailnet also has stefanzahariuc007@ and ianisasd@ devices)? Default: no autocreate.
7. **LAN bridge:** create `vmbr0` on `enp86s0` via NetworkManager for LAN-bridged guests? It moves the host IP to the bridge. Default: no; guests use the libvirt NAT networks.
8. **Backup archive format (M7):** own tar.zst with qcow2 disk images (simple, restorable with standard tools), or restic/borg repositories (dedup, encryption)? Proposed: own format first, restic target as ADV.
9. **License** for archmox (MIT/Apache-2.0 vs AGPL)? It matters only if Proxmox code is ever reused (it isn't planned).
10. **Root during development:** the temporary `/etc/sudoers.d/archmox-dev` drop-in should be removed when the build is done.
11. **Packages to install** (needs root, not done by the architect): `go` (build), and for runtime `swtpm lxc lxcfs` (plus optional `lvm2 nfs-utils smartmontools`). The PKGBUILD pulls the runtime ones in. OK to let WP-pkg install them?
12. **ufw for new bridges:** archmox adds `ufw allow in on <bridge>` only for bridges/libvirt networks it creates (so guests get DHCP/DNS) and removes it with them (`network.ufw_allow_bridges`, default true). Confirm, or set it to false.
