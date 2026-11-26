# Tailscale serve and access setup

Sources: `packaging/libexec/archmox-serve`, `packaging/systemd/archmox-serve.service`, `docs/ARCHITECTURE.md` sections 8 and 9, `docs/INSTALL.md` section 4.

## Publishing the UI

Mechanism: `archmox-serve.service` (oneshot, `RemainAfterExit=yes`, `Wants=` the proxy and tailscaled) runs `/usr/lib/archmox/archmox-serve up`, which reads `tailscale.serve.https_port` from `/etc/archmox/archmox.yaml` (default **8006**) and runs

```
tailscale serve --bg --https=<port> unix:/run/archmox/proxy/proxy.sock
```

Rules the helper enforces (tested by `packaging/test/test.sh`, `make pkg-test`):

- It only adds or removes **its own port**. Never `tailscale serve reset`, never funnel, never `tailscale up/set`, never the tailnet policy.
- It refuses a port that already serves something else and the reserved ports 443, 8443, 8444, 8445, 10000.
- `up` on a port that already serves the archmox socket is a no-op; `down` removes the port only when it points at the archmox proxy socket.
- `archmox-serve status` prints `port N -> target` (exit 3 when unserved).

### Port choice

1. `tailscale serve status` (or `--json`): list ports in use. 2. Keep 8006 if free (the docs, tailnet policy snippets and Ansible default assume it). 3. Otherwise set `tailscale.serve.https_port: <free port>` in the config, `sudo archmoxd check`, then `sudo systemctl enable --now archmox-serve`; the policy grant and `archmox_serve_port` (Ansible) must use the same port. Never pick a port another service already serves, and never "free" one by removing its serve entry.

`scripts/preflight.sh --port N` reports whether N is free, already archmox, or taken.

### Removing

`sudo systemctl disable --now archmox-serve` removes only the archmox port. Removing the package does the same (scriptlet). The serve configuration persists inside tailscaled, so the unit is what makes it declarative and reversible.

## Trust chain, why Origin and Host matter

`tailscaled` terminates TLS (Let's Encrypt for the ts.net name) and, for requests from **user-owned** devices, sets `Tailscale-User-Login` and friends. `archmox-proxy` (user `archmox`, sandboxed) deletes any client-sent `X-Archmox-*` and `Tailscale-*` headers and forwards the identity to `archmoxd` over a unix socket; `archmoxd` honours it only when the peer uid is `archmox`. Requests from **tagged devices carry no identity**.

Lessons from the real deployment:

- **tailscale serve rewrites `Host` to `localhost`** for a unix-socket backend. The browser's real origin is therefore taken from serve's `X-Forwarded-Host` / `X-Forwarded-Proto` (trusted only from tailscaled on the serve socket).
- **The proxy's Origin check.** For unsafe methods (POST, PUT, DELETE) with Tailscale auth, and for every WebSocket upgrade (console, shell), a present `Origin` header must equal the serve origin (`scheme://host[:port]` the browser used, including a non-default port such as `:8006`). Otherwise the API answers 403 `cross-origin request refused (Origin "...")`. Also required: `X-Requested-With: archmox` on unsafe methods. archmox never answers CORS preflights. Practical consequences: open the UI at the exact `https://<node>.<tailnet>.ts.net:<port>` name; a different alias, the bare IP, or a second reverse proxy in front breaks writes and consoles while reads still work. The CLI over `--url` sets the header itself; token and local-socket (peercred) callers are exempt.
- The proxy's `listen.http` (optional localhost listener) does not copy Tailscale identity headers: tickets and tokens only.

## Access setup

### 1. Tailscale user to role mapping (web UI)

`/etc/archmox/archmox.yaml`:

```yaml
auth:
  tailscale:
    enabled: true
    users:                              # become users "<login>@tailscale" (managed_by: config)
      - {login: you@example.com, roles: [Administrator], path: /}
    autocreate: false                   # true: unknown tailnet users get default_roles (do not enable casually)
    default_roles: []
    app_capability: ""                  # e.g. archmox.dev/cap/archmox: roles from tailnet policy grants
```

- Only logins listed here get an account; with `autocreate: false` an unknown login gets 403 and the UI shows a page explaining how to map the user. Decision on the first host: one Administrator, no automatic accounts.
- Built-in roles: Administrator, NoAccess, Auditor, VMAdmin, VMPowerUser, VMUser, DatastoreAdmin, DatastoreUser, NetworkAdmin, NetworkUser, NodeAdmin, ClusterAdmin, UserAdmin. ACL paths: `/`, `/vms`, `/vms/<vmid>`, `/storage/...`, `/network/...`, `/nodes/...`, `/cluster`, `/access/...`.
- With `app_capability` set, tailnet policy `app` grants of the form `{"roles": ["VMUser"], "path": "/vms"}` give roles for that request only (policy example: `references/add-node.md`).
- After editing: `sudo archmoxd check`, then `sudo systemctl reload archmoxd` (SIGHUP re-reads the config; guests are never affected). Check with `scripts/verify.sh` (`/access/me` shows userid, method `tailscale`, privileges).
- `archmox setup --admin-login <login>` writes a minimal config with this mapping (`--output -` prints it).

### 2. The `archmox` group for the CLI

The daemon socket `/run/archmox/archmoxd.sock` is `0660 root:archmox`. `sudo usermod -aG archmox <user>`, then log in again. Identity is by SO_PEERCRED: uid 0 is `root@pam` (bypasses ACLs); a member of group `archmox` is `<name>@pam` and is limited by ACLs, so grant one:

```yaml
resources:
  groups: [{groupid: admins}]
  users:  [{userid: you@pam, enable: true, groups: [admins]}]
  acl:    [{path: /, type: group, ugid: admins, roleid: Administrator, propagate: true}]
```

(`archmox setup --pam-admin <unix-user>` generates exactly this.) Apply with `sudo archmox config apply`, or reload the daemon. Config-owned objects (`managed_by: config`) are re-applied by the daemon; do not fight them from Ansible or the API: pick one owner.

### 3. PAM logins (node shell, password login)

The node shell (`/nodes/<node>/shell`) needs a real unix account, so it needs a **PAM login** (realm `pam`, `POST /access/ticket` with `username: <name>@pam`; PAM service `archmox` = `/etc/pam.d/archmox`, which includes `system-auth`). Tailscale and API-token principals get 403 "the host shell needs a PAM user (log in with the pam realm)". A Tailscale-authenticated administrator therefore also needs a `<unix-user>@pam` login for the shell. Failed PAM logins cost 2 s and are limited to 5 per minute per user and client.

### 4. API tokens

`archmox access token create <userid> <tokenid>` prints the secret once; send it as `Authorization: ArchmoxAPIToken=<userid>!<tokenid>=<secret>`. Tokens are the way for tagged devices and automation (Ansible `api_url` mode) to reach the API. `privsep` tokens get token ACL intersect user ACL.

## Tailnet policy (the user edits it; agents only propose)

Needed for the UI: users may reach the node on the serve port (a grant such as `{"src": ["autogroup:admin"], "dst": ["tag:archmox"], "ip": ["tcp:8006"]}`, or for an untagged first node the equivalent for that device). Node-to-node (cluster) needs `tcp:8007`; see `references/add-node.md`. DECISIONS #9: no ACL changes by agents.
