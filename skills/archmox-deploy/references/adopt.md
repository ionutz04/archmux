# Adopting existing libvirt VMs and networks

Source: `docs/ADOPT-RUN.md` (run and verified on omarchyhq 2026-11-26: networks `default`, `sportradar`, then domain `ubuntu2204` as VMID 100; the QEMU PID and domain ID were unchanged afterwards) and `docs/ARCHITECTURE.md` section 15. **Adopt only objects the user named, one object at a time, after the user approved the dry-run plan.** Replace `ubuntu2204`, `default`, `sportradar` and VMID 100 below with the objects of the host at hand; use `virsh -c qemu:///system list --all` and `net-list --all` to find them.

Prerequisites: `archmoxd` and `archmox-proxy` run (`references/first-run.md` steps 1 to 4); `sudo archmox adopt --help` lists `scan`, `vm`, `network`, `release`, `backups`.

## What adoption does (and does not)

For a VM, in one task: (1) writes a backup of **every** libvirt definition to `/var/lib/archmox/backup/libvirt-xml/<UTC timestamp>/` (domains inactive+live, networks, pools, `virsh-list.txt`, `autostart.txt`, `libvirt-guests.conf`, `nft-ruleset.txt`, `ufw-status.txt`, `SHA256SUMS`; the task fails if it cannot write it); (2) registers the libvirt networks the NICs use (archmox store only); (3) defines the dir storage `libvirt-images` on `/var/lib/libvirt/images` (`nocow: false`; no directory or attribute changes); (4) reserves the VMID and stores config and base XML with lock `adopt`; (5) writes the archmox `<metadata>` element with `virDomainSetMetadata` (persistent and live): **the only libvirt write**; (6) clears the lock and checks that the persistent XML differs from the original only by that element.

It does not restart the domain, change devices or disks, or change autostart. libvirt autostart stays on and `boot.onboot` mirrors it (DECISIONS #3): **do not pass `--handover-autostart`** unless the user asks. Adopting a network only registers it; no ufw rule is added. Docker, ufw, nftables, NetworkManager and Tailscale are never touched. Blockers: a transient domain, external snapshots, a disk on a block device outside any storage, a foreign archmox cluster id in the metadata.

## 1. Independent backup (before archmox does its own)

Root, one block, kept in one shell so `$PRE` survives:

```sh
PRE=/root/adopt-preflight-$(date -u +%Y%m%dT%H%M%SZ)
sudo install -d -m 700 "$PRE"
sudo sh -c "virsh -c qemu:///system dumpxml --inactive ubuntu2204 > $PRE/ubuntu2204.inactive.xml"
sudo sh -c "virsh -c qemu:///system dumpxml ubuntu2204            > $PRE/ubuntu2204.live.xml"
for n in default sportradar; do
  sudo sh -c "virsh -c qemu:///system net-dumpxml --inactive $n > $PRE/net-$n.inactive.xml"
  sudo sh -c "virsh -c qemu:///system net-dumpxml $n            > $PRE/net-$n.live.xml"
done
sudo sh -c "virsh -c qemu:///system list --all > $PRE/virsh-list.txt; virsh -c qemu:///system net-list --all > $PRE/net-list.txt"
sudo sh -c "virsh -c qemu:///system dominfo ubuntu2204 > $PRE/dominfo.txt; virsh -c qemu:///system domid ubuntu2204 > $PRE/domid.txt"
sudo sh -c 'PID=$(cat /run/libvirt/qemu/ubuntu2204.pid); echo $PID; ps -o pid=,lstart= -p $PID' | sudo tee "$PRE/qemu-pid.txt"
sudo sh -c "virsh -c qemu:///system domifaddr ubuntu2204 --source agent > $PRE/domifaddr.txt"   # needs the guest agent
sudo sh -c "nft list ruleset > $PRE/nft-ruleset.txt; ufw status verbose > $PRE/ufw-status.txt"
sudo sh -c "docker ps --format '{{.Names}} {{.Status}}' > $PRE/docker-ps.txt; tailscale serve status > $PRE/tailscale-serve.txt"
sudo sh -c "systemctl is-active docker ufw libvirtd > $PRE/units.txt"
sudo sh -c "cd $PRE && sha256sum * > SHA256SUMS"
```

Also run `scripts/verify.sh --save <dir>` (no root): it records domain id, state, autostart and QEMU pid for later comparison. If the guest has a QEMU guest agent, `sudo virsh -c qemu:///system qemu-agent-command ubuntu2204 '{"execute":"guest-ping"}'` should return `{"return":{}}` now and after.

## 2. Scan (read-only)

```sh
sudo archmox adopt scan
sudo archmox adopt scan -o json | sudo tee "$PRE/scan.json" >/dev/null
```

Expect each VM and network `not adopted, 0 blockers`; pools are informational. Host checks: `docker-forward`, `libvirt-docker-forward`, `ufw`, `network-backend`, `libvirt-guests` (a warning when `ON_SHUTDOWN=shutdown`, expected), `btrfs-nocow` (a warning, left unchanged). **Stop if anything reports a blocker.**

## 3. Dry-run plans (read-only; show them to the user)

```sh
sudo archmox adopt network default --dry-run
sudo archmox adopt vm ubuntu2204 --vmid 100 --dry-run
sudo archmox adopt vm ubuntu2204 --vmid 100 --dry-run -o json | sudo tee "$PRE/plan-ubuntu2204.json" >/dev/null
```

Read the plan: every disk maps to a storage volume (`libvirt-images:<file>`), every NIC to its libvirt network, `info` lines list preserved elements (virtiofs shares, watchdog, rng, TPM...). `registers network: default` appears only if the network is not adopted yet: adopt networks first so the VM adoption does not register them again. **Stop on any blocker or warning**: a disk that stays a `path:` volume, a NIC that is not on an adopted network, a VMID already in use, an interrupted earlier adoption. Through Ansible: `ansible/run.sh -K --check playbooks/adopt.yml` changes nothing.

## 4. Adopt (needs the user's yes for each object)

```sh
sudo archmox adopt network default
sudo archmox adopt network sportradar
sudo archmox adopt vm ubuntu2204 --vmid 100
```

Each command streams its task log and ends with `TASK OK`. The VM log must contain `backup: <n> files and SHA256SUMS written to /var/lib/archmox/backup/libvirt-xml/<ts>`, `rollback at any time: virsh define .../domain-ubuntu2204.inactive.xml`, one `disk ...`/`nic ...` line per device, `domain ubuntu2204 tagged with archmox metadata (persistent and live)`, `libvirt autostart unchanged (on)`, `verified: the persistent XML differs from the original only by the archmox metadata element`, `verified: domain state unchanged (running)`, `adopted ubuntu2204 as VMID 100`. Note the backup dir: `BK=$(sudo archmox adopt backups -o json | jq -r '.[0].dir')`. Use the CLI **or** Ansible, not both.

## 5. Verify

```sh
virsh -c qemu:///system domstate ubuntu2204                    # running
virsh -c qemu:///system domid ubuntu2204; sudo cat "$PRE/domid.txt"      # same id
sudo sh -c 'PID=$(cat /run/libvirt/qemu/ubuntu2204.pid); echo $PID; ps -o pid=,lstart= -p $PID'; sudo cat "$PRE/qemu-pid.txt"   # same PID and start time

strip() { sed '/<archmox:guest /,/<\/archmox:guest>/d'; }
sudo virsh -c qemu:///system dumpxml --inactive ubuntu2204 | strip | sudo cmp - "$PRE/ubuntu2204.inactive.xml" && echo inactive-OK
sudo virsh -c qemu:///system dumpxml ubuntu2204            | strip | sudo cmp - "$PRE/ubuntu2204.live.xml"     && echo live-OK
for n in default sportradar; do sudo virsh -c qemu:///system net-dumpxml --inactive $n | sudo cmp - "$PRE/net-$n.inactive.xml" && echo net-$n-OK; done
virsh -c qemu:///system dominfo ubuntu2204 | grep -i autostart # unchanged
tailscale serve status | sudo diff "$PRE/tailscale-serve.txt" -
sudo ufw status verbose | sudo diff "$PRE/ufw-status.txt" -
sudo archmox adopt scan                                        # adopted as vmid 100
sudo archmox api get /nodes/<node>/qemu/100/config             # libvirt.adopted true, lock unset
sudo archmox adopt backups
sudo sh -c "cd $BK && sha256sum -c --quiet SHA256SUMS" && echo backup-OK
scripts/verify.sh --baseline <dir>                             # domain id/state/autostart/PID, networks, serve, Docker unchanged
```

Both XML diffs must show only added lines inside `<metadata>`: an `<archmox:guest xmlns:archmox="https://archmox.dev/xmlns/guest/1">` element with vmid, node, cluster, onboot, adopted. nft counters and DHCP lease timers may differ; libvirt's own rule changes are acceptable, anything of ufw, Docker or Tailscale is not.

## 6. Rollback

**Level 1, archmox release** (undoes exactly what the adoption recorded; the domain keeps running; nothing is deleted, the storage definition goes and the images stay):

```sh
sudo archmox adopt release --vmid 100
sudo archmox adopt release --network sportradar
sudo archmox adopt release --network default
sudo virsh -c qemu:///system dumpxml --inactive ubuntu2204 | sudo cmp - "$PRE/ubuntu2204.inactive.xml" && echo byte-identical
```

The log ends with `verified: the persistent XML is identical to the backup in <BK>`.

**Level 2, full libvirt rollback** (daemon unusable, or anything other than the metadata changed):

```sh
sudo virsh -c qemu:///system define "$BK/domain-ubuntu2204.inactive.xml"      # or "$PRE/ubuntu2204.inactive.xml"
sudo virsh -c qemu:///system metadata ubuntu2204 --uri https://archmox.dev/xmlns/guest/1 --live --remove   # harmless if absent
sudo virsh -c qemu:///system autostart ubuntu2204                              # only if autostart was changed (it is not by default)
```

`virsh define` replaces only the persistent definition; the running guest is not restarted. Networks come back with `virsh net-define "$BK/net-<name>.inactive.xml"`. To drop the archmox side as well: stop the daemon and remove `/var/lib/archmox` (user's decision); libvirt does not depend on it.

## 7. Afterwards

Do not enable `archmox-guests` for adopted guests (libvirt autostart and `libvirt-guests` keep that job). Keep `$PRE` and `$BK` for a while. Declare the adopted image directory as `nocow: false` (adoption does) and do not `chattr +C` it. A guest created by archmox on btrfs gets nodatacow images automatically.
