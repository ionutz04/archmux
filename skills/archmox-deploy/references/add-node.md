# Adding a second node (plug and play)

Sources: `docs/ARCHITECTURE.md` section 7 and 9.2, `ansible/playbooks/add-node.yml`, role `archmox_node`, `docs/INSTALL.md` section 4. Playbook syntax and variables are documented in the `archmox-ansible` skill (`skills/archmox-ansible/SKILL.md`, `references/recipes.md` recipe 2); this file is the operational checklist.

How it works: every member runs a discovery loop (every `cluster.discovery.interval`, 30 s) reading the tailnet through the LocalAPI. Candidates are online peers carrying a tag in `cluster.discovery.tags` (default `tag:archmox`) that are not members. The leader probes `https://<peer-ip>:8007/peer/v1/hello`, cross-checks WhoIs (the peer must carry the tag), and lists it as pending. Accepting starts a `clusterjoin` task: the leader sends a join offer (mTLS, single-use secret valid 10 minutes), the candidate applies its `accept_invitations` policy, then joins. A **fresh** node (no guests, no other members, only seeded defaults plus a config `resources:` section) joins with no interaction on its side. Embedded Raft: two nodes means one voter and one non-voter; losing the voter makes the other read-only until it returns or is recovered.

## Checklist

1. **Decide the tag.** Per DECISIONS #1, do not tag the first node `tag:archmox` until a second node exists. An untagged member can still discover and accept tagged candidates, provided they reach it on 8007. Tag the first node (user's step: `tailscale set --advertise-tags=tag:archmox` or re-login with a tagged key) only if the new node must also discover it, and note that **tagged devices lose user identity**: open the UI from a user-owned device, or use a token or PAM login.
2. **Tailnet policy (the user edits it in the admin console; agents propose, never apply):**

   ```jsonc
   {
     "tagOwners": { "tag:archmox": ["autogroup:admin"] },
     "grants": [
       { "src": ["autogroup:admin"], "dst": ["tag:archmox"], "ip": ["tcp:8006"] },   // users reach the UI/API
       { "src": ["tag:archmox"],    "dst": ["tag:archmox"], "ip": ["tcp:8007"] },    // nodes talk to each other (Raft, peer API)
       // optional roles from policy (auth.tailscale.app_capability: archmox.dev/cap/archmox)
       { "src": ["group:vm-operators"], "dst": ["tag:archmox"],
         "app": { "archmox.dev/cap/archmox": [ { "roles": ["VMUser"], "path": "/vms" } ] } }
     ]
   }
   ```

   The auth key used to enroll the node must be allowed to advertise the tag (`tagOwners`). Keep it in Ansible Vault; a reusable or ephemeral key.
3. **Install archmox on the new node** (package built on the control host: `references/prerequisites-and-build.md`), config written `root:archmox 0640`, units `archmoxd archmox-proxy archmox-guests` enabled. Use the role/playbook below, or by hand follow `references/first-run.md` steps 1 to 4 on that node. Node names must be unique (`node.name`, default lowercase short hostname). Do not adopt or create guests on it before joining if you want the plug-and-play path (a node with guests joins only if VMIDs do not collide; collisions are reported `incompatible` with the conflicting ids).
4. **Tailscale login with the tag** on the new node, only if it is **not logged in yet**: `tailscale up --auth-key=<key> --advertise-tags=tag:archmox --hostname=<node>`. The role does this only when `archmox_tailscale_authkey` is set and the backend state is `NeedsLogin`/`NoState`/`Stopped`; it never re-runs `tailscale up` on a logged-in node (that can drop other settings). An already logged-in node must be tagged by the user.
5. **ufw: allow 8007 on tailscale0** on every node with ufw active: `sudo ufw allow in on tailscale0 to any port 8007 proto tcp` (comment `archmox cluster`). archmoxd listens on the Tailscale IP, a normal kernel listener, so the serve ports working says nothing about 8007. The role adds this one rule with `archmox_cluster_open_port: true`; `add-node.yml` sets it for the new node and also opens it on the primary. archmox itself never edits ufw for this. (Docker, other ufw rules: untouched.)
6. **Publish the UI** on the new node if wanted: `archmox_serve_enabled: true` (adds only its own serve port) or `sudo systemctl enable --now archmox-serve`. Same port rules as the first node.
7. **Accept.** Pending nodes appear after at most one discovery interval:

   ```sh
   sudo archmox cluster pending          # candidate, state: pending | joining | await_consent | incompatible | rejected
   sudo archmox cluster accept <node-id> # on a member (the leader acts); or click Accept in the UI
   sudo archmox cluster status           # members, quorum, leader
   ```

   `await_consent` means the candidate's `join.accept_invitations` is `never` or a cluster-id list: on the candidate run `archmox cluster invitations` then `archmox cluster accept <invitation-id>` (or `decline`). Reject with `archmox cluster reject <node-id>` (`--undo` to allow again). **Auto-accept:** set `cluster.auto_accept` on the leader to `all` or a tag list such as `tag:archmox-prod` (default `none`; Ansible `archmox_auto_accept`). Only enable it when the tag is trusted.
8. **Verify:** `archmox cluster status` shows both nodes online, `quorate: true`; `archmox cluster nodes`; `scripts/verify.sh` on each node (cluster line, version, serve); in the UI the datacenter shows both nodes. Cluster-wide data (users, ACLs, roles, cluster-wide storages) of the new node is discarded in favour of the cluster's; its node-scoped data (guests, networks, node-restricted storages) is re-imported.

## Ansible path (recommended)

Inventory (`ansible/inventory.yml`, copy of `inventory.example.yml`): the existing node under `archmox_primary`, the new one under `archmox_extra`. `ansible/ansible.cfg` multiplexes SSH (ufw LIMIT); do not override it.

```sh
ansible/run.sh -K --check -e new_node=node2 playbooks/add-node.yml                     # plan; changes nothing
ansible/run.sh -K -e new_node=node2 -e @secrets.yml playbooks/add-node.yml             # secrets.yml (Vault): archmox_tailscale_authkey
```

Play 1 installs the package (`archmox_pkg_file`, newest `packaging/archmox-*.pkg.tar.zst` by default), logs in with the tag if given a key, writes the config, enables the units, opens 8007. Play 2 (on `archmox_primary`) opens 8007 on `tailscale0`, waits up to 180 s for discovery, accepts the node (`archmox_cluster_node`) and asserts it is a member. Run the check first and show the plan; the real run needs `-K` (sudo password) and the user's approval for the Tailscale login, the ufw rule and the accept.

## Removing or recovering a node

`archmox cluster remove <node>` (its guests must be migrated or deleted first; `force=1` through the API marks them `orphaned`). Losing the only voter leaves the other node read-only for config writes; power operations on existing guests, consoles and stats keep working. If the others are gone for good: `sudo archmox cluster recover --standalone --yes` (root; drops the other members from this node's view permanently).
