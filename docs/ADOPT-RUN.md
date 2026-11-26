<!-- SPDX-License-Identifier: AGPL-3.0-or-later -->
# Adoption run on omarchyhq

These are the exact commands for adopting the real libvirt objects on
omarchyhq: the networks `default` and `sportradar`, then the domain
`ubuntu2204` as VMID **100** (DECISIONS.md #2). **Run on 2026-11-26** with
the user's approval; see the run log at the end. WORKPLAN §1.4 allows
touching these objects only through this runbook. Run the steps in order and stop at the first surprise.

Prerequisites: archmoxd and archmox-proxy run as in `docs/FIRST-RUN.md`
(steps 1 to 4), built from a commit that contains WP-migrate.
`sudo archmox adopt --help` must list `scan`, `vm`, `network`, `release` and
`backups`.

## 0. What adoption does and does not do

For a VM, adoption does exactly this, in this order, as one task:

1. It writes a backup of every libvirt definition to
   `/var/lib/archmox/backup/libvirt-xml/<UTC timestamp>/`. That covers all
   domains (inactive and live XML), all networks, all pools, `virsh-list.txt`,
   `autostart.txt`, `libvirt-guests.conf`, `nft-ruleset.txt` and
   `ufw-status.txt` (root only, for the record), plus `SHA256SUMS`. The task
   fails if the backup cannot be written.
2. It registers the libvirt networks the NICs use, if they aren't
   registered yet. This writes to the archmox store only.
3. It defines the dir storage `libvirt-images` on `/var/lib/libvirt/images`
   (`nocow: false`). This also writes to the archmox store only: no
   directory is created, and no file or attribute changes.
4. It reserves the VMID, then stores the config and the base XML (the
   unchanged `--inactive` XML) with lock `adopt`.
5. It writes the archmox `<metadata>` element with `virDomainSetMetadata`
   (persistent and live). **This is the only libvirt write.** It doesn't
   restart the domain, change devices, touch disks or change autostart.
6. It clears the lock and checks that the persistent XML differs from the
   original only by that element.

libvirt autostart stays on and `boot.onboot` mirrors it (DECISIONS.md #3). Do
not pass `--handover-autostart`. Adopting a network only registers it: libvirt
does not change and no ufw rule is added. Docker, ufw, nftables,
NetworkManager and Tailscale are never touched.

The flow was proven on a throwaway clone of ubuntu2204 (`amx-test-9090`, with
virtiofs, memfd shared memory, the iTCO watchdog, rng, the guest-agent channel
and a fixed-port VNC):
`ARCHMOX_IT=1 go test -tags integration -run TestIntegration -v ./internal/adopt/`.
Adopting and then releasing left the inactive and the live XML byte-identical,
and the domain kept running with the same domain ID.

## 1. Pre-flight backup (independent of archmox)

```sh
PRE=/root/adopt-preflight-$(date -u +%Y%m%dT%H%M%SZ)
sudo install -d -m 700 "$PRE"
sudo sh -c "virsh -c qemu:///system dumpxml --inactive ubuntu2204 > $PRE/ubuntu2204.inactive.xml"
sudo sh -c "virsh -c qemu:///system dumpxml ubuntu2204            > $PRE/ubuntu2204.live.xml"
for n in default sportradar; do
  sudo sh -c "virsh -c qemu:///system net-dumpxml --inactive $n > $PRE/net-$n.inactive.xml"
  sudo sh -c "virsh -c qemu:///system net-dumpxml $n            > $PRE/net-$n.live.xml"
done
sudo sh -c "virsh -c qemu:///system list --all --id --name > $PRE/virsh-list.txt; virsh -c qemu:///system list --all >> $PRE/virsh-list.txt"
sudo sh -c "virsh -c qemu:///system net-list --all > $PRE/net-list.txt"
sudo sh -c "virsh -c qemu:///system dominfo ubuntu2204 > $PRE/dominfo.txt"        # Id, State, Autostart
sudo sh -c "virsh -c qemu:///system domid ubuntu2204 > $PRE/domid.txt"
sudo sh -c 'PID=$(cat /run/libvirt/qemu/ubuntu2204.pid); echo $PID; ps -o pid=,lstart= -p $PID' | sudo tee "$PRE/qemu-pid.txt"
sudo sh -c "virsh -c qemu:///system domifaddr ubuntu2204 --source agent > $PRE/domifaddr.txt"
sudo sh -c "virsh -c qemu:///system net-dhcp-leases default > $PRE/leases-default.txt"
sudo virsh -c qemu:///system qemu-agent-command ubuntu2204 '{"execute":"guest-ping"}'   # {"return":{}}
sudo sh -c "nft list ruleset > $PRE/nft-ruleset.txt; ufw status verbose > $PRE/ufw-status.txt"
sudo sh -c "docker ps --format '{{.Names}} {{.Status}}' > $PRE/docker-ps.txt"
sudo sh -c "systemctl is-active docker ufw libvirt-docker-forward libvirtd > $PRE/units.txt"
sudo sh -c "tailscale serve status > $PRE/tailscale-serve.txt"
sudo sh -c "cd $PRE && sha256sum * > SHA256SUMS"
sudo ls -l "$PRE"
```

Keep `$PRE` in this shell. Every later step refers to it.

## 2. Scan (read-only)

```sh
sudo archmox adopt scan
sudo archmox adopt scan -o json | sudo tee "$PRE/scan.json" >/dev/null
```

Expected: VM `ubuntu2204` (running, not adopted, 0 blockers), networks
`default` and `sportradar` (active, not adopted, 0 blockers), and pools
`images`/`boot` (informational). Host checks: `docker-forward`,
`libvirt-docker-forward` (active), `ufw`, `network-backend` (NetworkManager),
`libvirt-guests` (a warning, because `ON_SHUTDOWN=shutdown` is expected) and
`btrfs-nocow` (a warning, left unchanged). **Stop if anything reports a
blocker.**

## 3. Dry-run plans (read-only; review them)

```sh
sudo archmox adopt network default --dry-run
sudo archmox adopt network sportradar --dry-run
sudo archmox adopt vm ubuntu2204 --vmid 100 --dry-run
sudo archmox adopt vm ubuntu2204 --vmid 100 --dry-run -o json | sudo tee "$PRE/plan-ubuntu2204.json" >/dev/null
```

The VM plan must read:

```
domain ubuntu2204 (running, uuid b40fabd1-7ac3-48a3-8cf8-481a558605a2) becomes VM 100; libvirt autostart on
  disk sata0    sda  /var/lib/libvirt/images/ubuntu2204-seed.iso -> libvirt-images:ubuntu2204-seed.iso
  disk virtio0  vda  /var/lib/libvirt/images/ubuntu2204.qcow2 -> libvirt-images:ubuntu2204.qcow2
  nic  net0     52:54:00:27:d7:c8 on default -> network default
  creates storage: libvirt-images
  registers network: default
  info    domain is running; adoption does not restart or redefine it
  info    libvirt autostart stays on; boot.onboot mirrors it
  info    preserved: filesystem share /home/ionutz/Nextcloud -> nextcloud (virtiofs) preserved
  info    preserved: watchdog itco (action reset) preserved
  info    preserved: rng virtio preserved
```

`registers network: default` appears because `default` isn't adopted yet.
Step 4 adopts it on its own first, so the VM adoption doesn't register it
again (and releasing the VM won't unregister it). In the JSON, check that `config.memory.shared` is `true`,
`config.display.vnc_listen` is `127.0.0.1:5900` and `config.libvirt.adopted`
is `true`. **Stop on any blocker or any warning**: a disk that stays a
`path:` volume, a NIC that isn't on `default`, a VMID that is in use, or an
interrupted earlier adoption.

The same plan through Ansible (it changes nothing):
`ansible/run.sh -K --check playbooks/adopt.yml`.

## 4. Adopt

```sh
sudo archmox adopt network default
sudo archmox adopt network sportradar
sudo archmox adopt vm ubuntu2204 --vmid 100
```

Each command streams its task log and ends with `TASK OK`. The VM task log
must contain these lines:

```
backup: <n> files and SHA256SUMS written to /var/lib/archmox/backup/libvirt-xml/<ts>
rollback at any time: virsh define /var/lib/archmox/backup/libvirt-xml/<ts>/domain-ubuntu2204.inactive.xml
storage: libvirt-images (dir /var/lib/libvirt/images, nocow false) defined
disk sata0: libvirt-images:ubuntu2204-seed.iso
disk virtio0: libvirt-images:ubuntu2204.qcow2
nic net0: 52:54:00:27:d7:c8 on default
config and base XML of VMID 100 stored (lock adopt)
domain ubuntu2204 tagged with archmox metadata (persistent and live)
libvirt autostart unchanged (on)
verified: the persistent XML differs from the original only by the archmox metadata element
verified: domain state unchanged (running)
adopted ubuntu2204 as VMID 100
```

Note the backup directory:
`BK=$(sudo archmox adopt backups -o json | jq -r '.[0].dir')`.

The Ansible equivalent is `ansible/run.sh -K playbooks/adopt.yml`. Use either
the CLI or Ansible, not both.

## 5. Verify

```sh
# Still the same running QEMU process: same domain ID, same PID and start time.
virsh -c qemu:///system domstate ubuntu2204                    # running
virsh -c qemu:///system domid ubuntu2204; sudo cat "$PRE/domid.txt"
sudo sh -c 'PID=$(cat /run/libvirt/qemu/ubuntu2204.pid); echo $PID; ps -o pid=,lstart= -p $PID'; sudo cat "$PRE/qemu-pid.txt"

# The XML differs only by the archmox metadata element.
sudo virsh -c qemu:///system dumpxml --inactive ubuntu2204 | sudo diff "$PRE/ubuntu2204.inactive.xml" -
sudo virsh -c qemu:///system dumpxml ubuntu2204            | sudo diff "$PRE/ubuntu2204.live.xml" -
```

Both diffs must show only added lines inside `<metadata>`, after the libosinfo
element:

```
>     <archmox:guest xmlns:archmox="https://archmox.dev/xmlns/guest/1">
>       <archmox:vmid>100</archmox:vmid>
>       <archmox:node>omarchyhq</archmox:node>
>       ...                                  (cluster, onboot, adopted, ...)
>     </archmox:guest>
```

The same check, done mechanically:

```sh
strip() { sed '/<archmox:guest /,/<\/archmox:guest>/d'; }
sudo virsh -c qemu:///system dumpxml --inactive ubuntu2204 | strip | sudo cmp - "$PRE/ubuntu2204.inactive.xml" && echo inactive-OK
sudo virsh -c qemu:///system dumpxml ubuntu2204            | strip | sudo cmp - "$PRE/ubuntu2204.live.xml"     && echo live-OK

# Networks, autostart and the rest of the host did not change.
for n in default sportradar; do sudo virsh -c qemu:///system net-dumpxml --inactive $n | sudo cmp - "$PRE/net-$n.inactive.xml" && echo net-$n-OK; done
virsh -c qemu:///system dominfo ubuntu2204 | grep -i autostart        # enable
virsh -c qemu:///system net-list --all                                # both active, autostart yes
sudo virsh -c qemu:///system qemu-agent-command ubuntu2204 '{"execute":"guest-ping"}'
sudo virsh -c qemu:///system domifaddr ubuntu2204 --source agent | sudo diff "$PRE/domifaddr.txt" -   # same IP
sudo sh -c "docker ps --format '{{.Names}}' > $PRE/after-docker-names.txt; cut -d' ' -f1 $PRE/docker-ps.txt | diff - $PRE/after-docker-names.txt" && echo docker-OK
systemctl is-active docker ufw libvirt-docker-forward libvirtd | sudo diff "$PRE/units.txt" -
tailscale serve status | sudo diff "$PRE/tailscale-serve.txt" -
sudo nft list ruleset | sudo diff "$PRE/nft-ruleset.txt" -           # only libvirt's own changes, if any
sudo ufw status verbose | sudo diff "$PRE/ufw-status.txt" -

# What archmox recorded.
sudo archmox adopt scan                                   # ubuntu2204 adopted as vmid 100; default, sportradar adopted
sudo archmox api get /nodes/omarchyhq/qemu/100/config     # libvirt.adopted true, lock unset, disks libvirt-images:...
sudo archmox api get /nodes/omarchyhq/qemu/100/status/current   # running
sudo archmox adopt backups
sudo sh -c "cd $BK && sha256sum -c --quiet SHA256SUMS" && echo backup-OK
```

In the UI (`https://omarchyhq.<tailnet>.ts.net:8006`), VM 100 is listed as
running, with the "adopted" badge and the preserved elements.

## 6. Rollback

**Level 1: archmox release.** This undoes exactly what the adoption did and
leaves the domain running:

```sh
sudo archmox adopt release --vmid 100          # removes the metadata (persistent + live), the config, VMID 100 and the libvirt-images definition
sudo archmox adopt release --network sportradar
sudo archmox adopt release --network default
sudo virsh -c qemu:///system dumpxml --inactive ubuntu2204 | sudo cmp - "$PRE/ubuntu2204.inactive.xml" && echo byte-identical
sudo virsh -c qemu:///system dumpxml ubuntu2204            | sudo cmp - "$PRE/ubuntu2204.live.xml"     && echo byte-identical
```

The release task log ends with
`verified: the persistent XML is identical to the backup in <BK>`. Release
never deletes data: the storage definition goes, and the images stay.

**Level 2: full libvirt rollback from the backup.** Use this if the daemon is
unusable, or if anything other than the metadata changed:

```sh
sudo virsh -c qemu:///system define "$BK/domain-ubuntu2204.inactive.xml"       # or "$PRE/ubuntu2204.inactive.xml"
sudo virsh -c qemu:///system metadata ubuntu2204 --uri https://archmox.dev/xmlns/guest/1 --live --remove   # running instance; harmless if absent
sudo virsh -c qemu:///system autostart ubuntu2204                              # only if autostart was changed (it is not by default)
sudo virsh -c qemu:///system dumpxml --inactive ubuntu2204 | sudo cmp - "$PRE/ubuntu2204.inactive.xml" && echo restored
```

`virsh define` replaces only the persistent definition. The running guest is
not restarted, and its live XML keeps the metadata element until the
`--live --remove` above or its next restart. The networks were never changed.
If needed, they come back with
`sudo virsh -c qemu:///system net-define "$BK/net-<name>.inactive.xml"`.

To drop the archmox side as well, without the API: stop the daemon and
remove its state, as in `docs/FIRST-RUN.md` §6
(`sudo systemctl disable --now archmox-proxy archmoxd`; `/var/lib/archmox`).
libvirt doesn't depend on that state.

## 7. Afterwards

- Don't enable `archmox-guests` yet. libvirt autostart stays in charge of
  start-on-boot (DECISIONS.md #3).
- Keep `$PRE` and `$BK` until the adoption has been in use for a while.

## Run log (2026-11-26, user-approved)

Build 2b9c873 (installed per `docs/FIRST-RUN.md`). Steps 1 to 5 passed;
no rollback was needed.

- **Pre-flight:** `/root/adopt-preflight-20261126T202337Z` (everything in §1, plus `enp86s0`, routes,
  `ip rule`, Docker networks and NetworkManager connections). Readable copy:
  `/home/ionutz/archmox-adopt-20261126T202337Z/`. QEMU PID 1911 (started 13:58:11), domain ID 1, guest IP
  192.168.122.179.
- **Scan:** as expected, 0 blockers and 0 warnings on every object; the
  `libvirt-guests` and `btrfs-nocow` host warnings as expected.
- **Dry runs:** the VM plan matched §3 line for line;
  `memory.shared` true, `vnc_listen` `127.0.0.1:5900`, `libvirt.adopted` true.
- **Adopt:** `default`, `sportradar`, then `ubuntu2204 --vmid 100`, each
  `TASK OK`, the VM log identical to §4. Backups:
  `/var/lib/archmox/backup/libvirt-xml/20261126T202354Z` (default),
  `...T202354Z.1` (sportradar), `...T202359Z` (VM; `sha256sum -c` OK).
- **Verify:** domain ID 1 and QEMU PID 1911 (same start time) before and
  after. Both `dumpxml` diffs show only the added `<archmox:guest>` element
  (vmid, node, cluster, onboot, ostype, adopted); the `strip | cmp` checks
  print `inactive-OK` and `live-OK`. Network XML (inactive and live), net-list,
  autostart (enable), guest-ping, `domifaddr`, DHCP leases, Docker (containers
  and networks), units, Tailscale serve, nft (counters aside), ufw, routes,
  `ip rule` and NM connections are unchanged; `enp86s0` differs only in the
  address lifetime countdown.
- **archmox:** `vm list` and `/cluster/resources` show VMID 100 running;
  config has disks on `libvirt-images` and `net0` on `default`, lock unset,
  pending empty; both networks are `managed_by: adopt`; rrddata fills and
  survives a daemon restart. Through `https://omarchyhq.<tailnet>.ts.net:8006`
  as the Tailscale user, the vncproxy ticket and WebSocket return
  `RFB 003.008`, and the serial termproxy WebSocket returns
  `ubuntu2204 login:`. The VM's hardware config wasn't changed and the VM
  wasn't stopped.
- **Fix during the run:** networks were listed in `/cluster/resources` with
  status `unknown`; the network module now provides live `active`/`inactive`
  rows (5b9a5c4). Rebuilt and reinstalled with `makepkg -f` and `pacman -U`:
  archmoxd and archmox-proxy restarted, archmox-serve did not, and the checks
  above passed again (same PID 1911).
- **Not done (as planned):** `archmox-guests` stays disabled and libvirt
  autostart stays on (DECISIONS.md #3).
