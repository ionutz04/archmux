# First run, step by step

Source: `docs/FIRST-RUN.md`, whose commands passed on omarchyhq on 2026-11-26 (build 2b9c873, user-approved; steps 1 to 5 passed, `archmox-guests` not enabled, nothing adopted). Stop at the first step that fails; do not continue "to see what happens". Steps marked **ROOT** need the user's explicit sudo permission (`references/safety.md`).

What the first start does: creates `/var/lib/archmox` (single-node Raft store, tasks, RRD) and `/run/archmox/{archmoxd.sock,proxy/proxy.sock}`, seeds the default `local` dir storage, listens on the cluster port 8007 **on the Tailscale IP only**, reads the tailnet through the LocalAPI (read-only), and maps the configured tailnet user to a role.

What it does not do: touch libvirt guests or networks (adoption is a separate, later step), Docker, the uplink NIC, NetworkManager connections or ufw rules; add ufw rules (`network.ufw_allow_bridges` only acts when archmox later creates a bridge or libvirt network); enable the nftables firewall (`firewall.enabled: false`); change Tailscale state (only step 5 does).

## 0. Pre-state snapshot (no root)

```sh
scripts/preflight.sh                       # ready? no FAIL lines
SNAP=$HOME/archmox-pre-$(date -u +%Y%m%dT%H%M%SZ)
scripts/verify.sh --save "$SNAP"           # guests (id, state, autostart, QEMU pid), libvirt networks, serve entries, unit times, Docker names
virsh -c qemu:///system list --all         # if the user is in group libvirt
tailscale serve status                     # note the ports in use
```

For a host with guests, also keep root-only evidence for the record, as the adoption runbook does (`references/adopt.md` step 1): `nft list ruleset`, `ufw status verbose`, `docker ps`. Tell the user where `$SNAP` is.

To keep archmox away from ufw entirely, add `network: {ufw_allow_bridges: false}` to the config before step 3. The default is true and only acts on networks archmox creates.

## 1. Install (ROOT)

```sh
sudo pacman -U packaging/archmox-0.1.0-1-x86_64.pkg.tar.zst   # pulls missing runtime deps (e.g. swtpm) from the repos
pacman -Qi archmox | head -3
```

Verify: the package is installed, `archmoxd version` and `archmox version` (the CLI line) print the build, `getent group archmox` exists. Nothing is running yet: `systemctl is-active archmoxd` is `inactive`.

## 2. Check the config and prerequisites (ROOT, no services yet)

```sh
sudo stat -c '%U:%G %a' /etc/archmox/archmox.yaml      # root:archmox 640
sudo cat /etc/archmox/archmox.yaml                     # the intended tailnet user -> Administrator mapping
sudo archmoxd check                                    # "config OK" plus host checks; exit 0
```

If the file is not `root:archmox 0640`, fix it (`sudo systemd-tmpfiles --create`) before starting the proxy: an unreadable config was an actual first-run failure (archmox-proxy runs as `archmox`). Edit the mapping for this host (`references/tailscale-and-access.md`) and re-run `archmoxd check`. Unknown keys are errors.

## 3. Start the daemon and the proxy (ROOT)

```sh
sudo systemctl enable --now archmoxd archmox-proxy
systemctl status archmoxd archmox-proxy --no-pager
journalctl -u archmoxd -b --no-pager | tail -30
```

Verify: both `active`, no error lines in the journal, `ls /run/archmox` shows the sockets (as root). `archmox-guests` is optional and a deliberate separate step: it runs `archmox node startall --onboot` at boot and `archmox node stopall` at shutdown for guests archmox **created**; adopted guests are skipped in both directions and stay with libvirt autostart. With no archmox-created guests it does nothing. Never stop it by hand.

## 4. Verify (read-only)

```sh
sudo archmox version                                  # client + daemon version and node
sudo archmox api get /cluster/status                  # mode "single", quorate true, leader = this node
sudo archmox api get /cluster/resources               # node row + local storage
sudo archmox api get /nodes/<node>/network            # uplink and libvirt networks as unmanaged/discovered entries
sudo archmox api get /nodes/<node>/storage            # "local" (seeded)
sudo archmox api get /access/permissions              # root@pam: everything
sudo systemd-analyze security archmox-proxy | tail -1 # exposure <= 2.0 expected

# nothing else changed:
scripts/verify.sh --baseline "$SNAP"                  # guests, networks, serve entries unchanged
sudo ufw status numbered | head -40                   # compare with the pre-state, if it was recorded
```

For non-root CLI use: `sudo usermod -aG archmox <user>`, log in again. Access is still limited by ACLs and `<user>@pam` has none until one is added (`references/tailscale-and-access.md`).

## 5. Publish the UI on the tailnet (ROOT, changes Tailscale serve state)

```sh
tailscale serve status                      # note the existing ports
sudo systemctl enable --now archmox-serve   # runs /usr/lib/archmox/archmox-serve up: adds https:8006 only
tailscale serve status                      # the same ports as before, plus https:8006 -> unix:/run/archmox/proxy/proxy.sock
```

`sudo archmoxd tsserve up` is the one-off equivalent without the unit; pick one. Both refuse a foreign port and never run `tailscale serve reset`. Verify from a tailnet device (user-owned, not tagged):

```sh
scripts/verify.sh                           # serve entry, /api/v1/version, /access/me, cluster status
curl -s https://<node>.<tailnet>.ts.net:8006/api/v1/access/me | jq '{userid, method}'
# {"userid": "<login>@tailscale", "method": "tailscale"}
```

In a browser, `https://<node>.<tailnet>.ts.net:8006` opens the UI with no login screen (Tailscale identity). A 403 page explaining how to map the user means the login is not in `auth.tailscale.users`.

## 6. Roll back

```sh
sudo systemctl disable --now archmox-serve     # removes only https:8006
sudo systemctl disable --now archmox-proxy archmoxd
sudo pacman -R archmox                         # /var/lib/archmox is kept; the user removes it to forget all state
```

Guests, libvirt networks, Docker, ufw and other serve ports are not affected by any of these. Finish with `scripts/verify.sh --baseline "$SNAP"` (it will report FAIL for the archmox pieces that are gone, and PASS for guests and the other serve entries unchanged).

## Observed during the first real run (already fixed in main)

- The config was unreadable for `archmox-proxy` (tmpfiles `z` entry added).
- A flaky PTY drain in the node shell (termws), RFC 2047 encoded Tailscale display names.
- `archmox-serve` was cycled by upgrades; the unit now uses `Wants=`, not `Requires=`, on the proxy.
- Known gap: the node shell needs a PAM login; Tailscale and token principals get a clear refusal (they have no unix account).
