# Pitfalls and host rules

## Tailscale tag (cluster discovery)

- Nodes find each other through **tailnet tags**. A node is discovered only when it carries a tag listed in `archmox_discovery_tags` (default `tag:archmox`). An untagged node is invisible to others (it can still discover and accept tagged candidates).
- A new node gets the tag at login: `tailscale up --advertise-tags=tag:archmox`, or an auth key that carries the tag. The tag must exist in `tagOwners` of the tailnet policy and the key owner must be allowed to use it. The role does this only with `archmox_tailscale_authkey` set and **only if the node is not logged in** (`BackendState` needs login); a logged-in node is never re-`up`ed because that can drop its other settings.
- User decision: do **not** tag `omarchyhq` yet; tag only once a second node exists. Never run `tailscale up/set/serve reset` or edit the tailnet policy from playbooks; the policy (8006 for users, 8007 between nodes) is edited by the user in the admin console.
- Tagged devices get no user identity: the web UI login relies on Tailscale user identity, so open the UI from a user device, not from a tagged node.

## tailscale serve port

- archmox publishes the UI with `tailscale serve --bg --https=8006 unix:/run/archmox/proxy/proxy.sock` through `archmox-serve.service`. It is **opt-in** (`archmox_serve_enabled: true`) and touches only its own port.
- Ports already taken on omarchyhq: **443, 8443, 8444, 8445, 10000**. The helper refuses those and refuses a port that serves something else. Never run `tailscale serve reset`; never use funnel.
- Stopping the unit (`archmox_serve_remove: true`) removes only the archmox port.
- The cluster port 8007 is a normal listener on `tailscale0`: with ufw active it needs `ufw allow in on tailscale0 to any port 8007 proto tcp` once a second node exists (`archmox_cluster_open_port: true`). The role adds only this one rule and never edits other ufw rules.

## ufw SSH rate limit

ufw on the workstation uses `LIMIT` for SSH, which blocks after about 6 new connections in 30 s. `ansible/ansible.cfg` uses one multiplexed SSH connection (ControlMaster/ControlPersist) and pipelining. Do not set `forks` high against one host, do not disable multiplexing, and avoid `ansible -m ping` loops.

## Docker coexistence

- Docker sets the FORWARD policy to DROP. archmox handles this: for bridges **it manages** it inserts `DOCKER-USER` accept rules with the comment `archmox:<br>` (`network.docker_compat: auto`, set via `archmox_config_extra`), and removes only its own.
- libvirt networks are covered by the existing `libvirt-docker-forward.service` for `virbr0`; a second libvirt network (e.g. `virbr-sr` of `sportradar`) may have no such rule, which matters only once it has guests. Adoption reports this and does not "fix" it.
- Never manage Docker, its networks or iptables rules from archmox playbooks.

## btrfs and nodatacow

- `dir` storages on btrfs get `nocow` automatically: `images/` is created and `chattr +C` is set **while empty**, so new qcow2/raw images do not fragment. Trade-off: those files lose btrfs checksums and compression.
- A directory that already holds images (for example `/var/lib/libvirt/images`) is **not converted**; declare it with `nocow: false` to avoid a warning. Do not run `chattr +C` yourself on non-empty directories; it does not apply to existing extents.
- The `btrfs` storage type is the copy-on-write friendly alternative (subvolumes and btrfs-level snapshots, CoW kept on purpose).

## Host safety (omarchyhq is a live workstation)

- Never touch: guest `ubuntu2204` (VMID 100 after adoption; keep its libvirt autostart), libvirt networks `default` and `sportradar`, `/var/lib/libvirt/images/*`, Docker, ufw (except the one archmox rule), NetworkManager connections not named `archmox-*`, routes, `enp86s0`, `wlo1`.
- Test objects: names `amx-test-*`, VMIDs 9000 to 9099 (VMs) and 9100 to 9199 (containers), test storage under `/var/lib/archmox-test/`, test libvirt networks `amxtest*` (isolated), test bridges `amxtbr*` with no ports.
- Adoption and any network apply: `--check --diff` first, show the plan, then run.
- Admins: only `ionutz.jr@gmail.com` is Administrator; no automatic accounts for other tailnet users.

## Module and API behaviors that bite

- Not running the task on the node as root: the error code is `unreachable` ("cannot reach archmoxd ... become"). Add `become: true` or use `api_url` + `api_token`.
- `archmox_vm` on a running guest: CPU/memory/hardware changes are **pending**; the play reports `changed` and `needs_restart: true` until a full stop/start. A reboot from inside the guest does not apply them.
- Secrets are write-only: token secret once, user and container passwords on create. Do not expect idempotent password rotation; use `archmox_token` `rotate: true` for tokens.
- `archmox_volume` identifies a volume by filename only; to refresh a cloud image use a new filename or `state: absent` first (refused while a guest references it).
- `prune: true` deletes `managed_by == owner` objects not listed. Use a distinct `owner` per playbook if several playbooks manage different slices.
- Objects with `managed_by: config` (from `/etc/archmox/archmox.yaml` `resources:`) are re-applied by the daemon; API/Ansible edits to them get reverted. The role writes no `resources:` into the config file, it applies them through the API with owner `ansible`.
- VMIDs are cluster-wide and shared by VMs and containers; auto-allocation needs quorum (`no_quorum`).
- Check mode cannot show what a task-based change (disk allocation, adoption) will find at run time; adoption check mode returns the scan plan.
- The role in check mode on a node without the package installed skips the unit, config and API steps (nothing exists to inspect); it still reports the package copy.
