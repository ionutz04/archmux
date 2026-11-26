<!-- SPDX-License-Identifier: AGPL-3.0-or-later -->
# First run on omarchyhq

These are the exact commands for the first install and start of archmox on
omarchyhq. Run the steps in order and stop at the first one that fails.

**Run on 2026-11-26** (user-approved) with the package built by `makepkg -f`
from main at 2b9c873 (`swtpm` installed from the repos, no `--nodeps`).
Steps 1 to 5 passed; `archmox-guests` was not enabled and nothing was
adopted. Pre/post snapshots: `/home/ionutz/archmox-firstrun-20261126-221422/`.
Fixes found during the run: the config was unreadable for `archmox-proxy`
(tmpfiles `z` entry), a flaky PTY drain (`termws`), RFC 2047 display names,
and `archmox-serve` being cycled by upgrades (`Wants=` instead of `Requires=`).
pacman prints a harmless `directory permissions differ on /etc/archmox/`
warning on reinstall (tmpfiles sets 0750 root:archmox).

## 0. What first start does and does not do

The first start does:

- create `/var/lib/archmox` (single-node Raft store, tasks, RRD) and
  `/run/archmox/{archmoxd.sock,proxy/proxy.sock}`
- seed the default `local` dir storage
- listen on the cluster port 8007 on the Tailscale IP only
- read the tailnet through the LocalAPI (read-only; omarchyhq is not tagged,
  so discovery finds nothing)
- map `ionutz.jr@gmail.com` to Administrator on `/`
  (`/etc/archmox/archmox.yaml`; autocreate is off, so other tailnet users get
  no account)

It does not:

- touch `ubuntu2204`, the libvirt networks `default` and `sportradar`, Docker,
  `enp86s0`, NetworkManager connections or the ufw rules. Adoption is a separate,
  later step (`docs/ADOPT-RUN.md`, WP-migrate).
- add ufw rules. `network.ufw_allow_bridges` (default true, **pending
  confirmation**) only acts when archmox later creates a bridge or libvirt
  network. To rule it out entirely, add `network: {ufw_allow_bridges: false}` to
  `/etc/archmox/archmox.yaml` before step 3.
- enable the nftables firewall (`firewall.enabled: false`).
- change Tailscale state. Only step 5 does that: it adds `https:8006` and
  nothing else.

## 1. Install

```sh
cd /home/ionutz/archmox/packaging
sudo pacman -U ./archmox-0.1.0-1-x86_64.pkg.tar.zst
# pulls in the missing runtime dependency swtpm from the repos
pacman -Qi archmox | head -3
```

The package enables nothing. It creates the `archmox` user and group, which
`systemd-sysusers` sets up during the transaction.

## 2. Check the config and the prerequisites (no services yet)

```sh
sudo cat /etc/archmox/archmox.yaml        # should contain the ionutz.jr@gmail.com -> Administrator mapping
sudo archmoxd check                       # "config OK" + host checks; exit 0 expected
```

## 3. Start the daemon and the proxy

```sh
sudo systemctl enable --now archmoxd archmox-proxy
systemctl status archmoxd archmox-proxy --no-pager
journalctl -u archmoxd -b --no-pager | tail -30
```

`archmox-guests` (optional, a deliberate step) runs `archmox node startall
--onboot` at boot and `archmox node stopall` at shutdown. It only handles
guests archmox created: adopted guests, including `ubuntu2204`, are skipped
in both directions and stay with libvirt autostart and `libvirt-guests`. With
no archmox-created guests it does nothing. Never stop it by hand: that runs
`stopall`.

## 4. Verify (read-only)

```sh
sudo archmox version                                  # client + daemon version (f9f1cc6 or later)
sudo archmox api get /cluster/status                  # mode "single", quorate, leader omarchyhq, policy shown
sudo archmox api get /cluster/resources               # node row + local storage; ubuntu2204 not listed (not adopted)
sudo archmox api get /nodes/omarchyhq/network         # enp86s0, default, sportradar as unmanaged/discovered entries
sudo archmox api get /nodes/omarchyhq/storage         # "local" (seeded)
sudo archmox api get /access/permissions              # root@pam: everything
sudo systemd-analyze security archmox-proxy | tail -1 # exposure <= 2.0 expected

# nothing else changed:
virsh -c qemu:///system list --all                    # ubuntu2204 still running, same state as before
virsh -c qemu:///system net-list --all                # default, sportradar unchanged
tailscale serve status                                # unchanged (no 8006 yet)
sudo ufw status numbered | head -40                   # unchanged
docker ps --format '{{.Names}}'                       # unchanged
```

Optional, for CLI use without sudo: `sudo usermod -aG archmox ionutz`, then
log in again. Access is still limited by ACLs, and `ionutz@pam` has no ACL
until one is added.

## 5. Publish the UI on the tailnet, port 8006 (changes Tailscale serve state)

```sh
tailscale serve status                     # note the existing ports: 443, 8443, 8444, 8445, 10000
sudo systemctl enable --now archmox-serve  # runs /usr/lib/archmox/archmox-serve up: adds https:8006 only
tailscale serve status                     # the same ports as before, plus https:8006 -> unix:/run/archmox/proxy/proxy.sock
```

`sudo archmoxd tsserve up` does the same one-off, without the unit. Pick one
of the two. Both refuse a foreign port and never run `tailscale serve reset`.

Verify in a browser on a tailnet device:
`https://omarchyhq.<tailnet>.ts.net:8006` opens the UI with no login screen
(Tailscale identity). Then:

```sh
# through the proxy, as the Tailscale user (from a tailnet device):
curl -s https://omarchyhq.<tailnet>.ts.net:8006/api/v1/access/me | jq '{userid, method}'
# expected: {"userid": "ionutz.jr@gmail.com@tailscale", "method": "tailscale"}, Administrator privileges
```

## 6. Roll back

```sh
sudo systemctl disable --now archmox-serve     # removes only https:8006
sudo systemctl disable --now archmox-proxy archmoxd
sudo pacman -R archmox                         # /var/lib/archmox is kept; remove it by hand to forget all state
```

Guests, libvirt networks, Docker, ufw and the other Tailscale serve ports are
not affected by any of these.

## Known gaps at this build

- These are spec-only: adopt, backup/restore, updates, DNS PUT.
  The UI shows errors for those views.
- The node shell needs a PAM login (realm `pam`); Tailscale and token
  principals get a clear refusal because they have no unix account.
- Remind the user to remove `/etc/sudoers.d/archmox-dev` at the end of the
  build (DECISIONS.md #10).
