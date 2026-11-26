<!-- SPDX-License-Identifier: AGPL-3.0-or-later -->
# Live end-to-end test on omarchyhq

**Run on 2026-11-26/27** against the installed package on omarchyhq, through
the real URL `https://omarchyhq.tailf118d9.ts.net:8006` (tailscale serve) as
the Tailscale admin `ionutz.jr@gmail.com`, with the API (curl) and a real
headless browser (Playwright, `/usr/bin/chromium`, scripts in `web/e2e-live/`).

- **Merged:** `worktree-agent-a28e0b37f1d7283db` (M7: backup/restore, updates,
  notifications, DNS PUT) as `becb8ad`, and `worktree-agent-a44ffeb2636766696`
  (archmox-deploy skill) as `037e23b`. Both `--no-ff`, no conflicts.
- **Deployed:** first `becb8ad`, finally **`73aaa83`** (`/api/v1/version`),
  upgraded 15 times with `makepkg -f` + `pacman -U` (INSTALL.md section 5).
  After every upgrade: tailscale serve unchanged, VM 100 still running with
  QEMU PID 1911. The commit adding this report changes only this file.
- **Gates at the deployed commit:** `make check` (Go + 99 web tests),
  `make route-drift` (203 implemented, 203 in spec, 0 errors, 0 not
  implemented), `make pkg-test`, `make ansible-test` (28 unit tests, sanity)
  all pass. `go test -count=20 ./...` found two flaky cluster tests; both
  fixed, then `-count=30` of `internal/cluster` passed.
- **Throwaway objects only:** VMIDs 9001-9007, 9010, 9101-9102, 9110, 9150;
  networks `amxtest1/amxtbr1`, `amxtbr2`, `amxtest3/amxtbr3`, `amxtbr4`;
  storages `amxtest`, `amxtestbtr`, `amxtest2` under
  `/var/lib/archmox-test/e2e-*` (that directory already held `ct/` and
  `images/` from the root tests; those were left untouched); users/tokens/
  groups `amxtest*`. VM 100, `default`/`sportradar`, enp86s0, Docker, foreign
  ufw rules, the other serve ports and the host DNS were only read. The
  datacenter firewall stayed **off** throughout.
- **Evidence:** `/home/ionutz/archmox-e2e-20261126-230943/` (`pre/` and
  `post/` host snapshots, `verify-baseline/`, `shots/`, `logs/`).

## Results

| Feature | Result | Evidence (under the evidence directory) |
|---|---|---|
| Merge + gates (check, route-drift, pkg-test, ansible-test) | PASS | `logs/final-*.log` |
| Deploy/upgrade path, serve unchanged, VM 100 PID 1911 kept | PASS | `logs/pacman-*.log`, `verify-baseline/`, `logs/verify-*.log` |
| `verify.sh --save` before, `--baseline` after cleanup | PASS (16 PASS, 0 WARN, 0 FAIL) | `logs/verify-save.log`, `logs/verify-baseline.log` |
| UI smoke: 42 pages, no console errors | PASS (after fixes) | `logs/ui-smoke-final.log`, `shots/smoke-final/` (first run: `shots/smoke/`) |
| Resource tree: node, VM 100 with adopted badge, storages, networks | PASS (badge added) | `shots/smoke-final/datacenter_summary.png` |
| Network: isolated libvirt network `amxtest1` in the UI | PASS | `shots/net/net-01..02` |
| Network: Linux bridge `amxtbr2`, pending diff, apply, auto-confirm | PASS | `shots/net/net-03..06`, `logs/net-create-2.log` |
| Network: auto-revert when not confirmed | PASS (seen when the first apply's answer was lost: rolled back after 60 s, change pending again) | `logs/net-create.log`, task log in daemon |
| ufw: `archmox:<bridge>` rule added on create, removed on delete | PASS (after fix) | `post/ufw.txt` = `pre/ufw.txt`; rules listed in the run |
| Guest DHCP on an archmox network (VM, CT, Ansible VM/CT) | PASS | `logs/vm-life.log`, `logs/ct.log` (leases with hostnames) |
| Storage: add dir storage in the UI | PASS | `shots/storage/storage-01..02` |
| Storage: download-url with sha512, wrong checksum refused and cleaned | PASS | `logs/storage.log` |
| Storage: ISO upload in the UI with sha256, content listing | PASS | `shots/storage/storage-05..06` |
| Storage: allocate and free a disk | PASS | `shots/storage/storage-07` |
| VM: create wizard from a Debian 12 cloud image | PASS (after 4 fixes) | `shots/vm/vm-01-wizard-confirm.png`, `logs/vm-create.log` |
| VM: cloud-init in the UI, guest boots with user, hostname, DHCP | PASS (after fixes) | `shots/vm/vm-02-cloudinit.png`, `logs/vm9005-serial-boot2.log` |
| VM: noVNC console in the browser | PASS | `shots/vm/vm-03-novnc.png` |
| VM: serial console (xterm.js) shows the login prompt | PASS | `shots/vm/vml-01-serial.png` |
| VM: hot-add disk (live), pending change (memory), resize +1G | PASS | `shots/vm/vml-02-hardware.png`, `vml-03-pending.png`, `logs/vm-life.log` |
| VM: snapshot, rollback, delete snapshot | PASS | `shots/vm/vml-04-snapshots.png` |
| VM: full clone, template, linked clone (boots) | PASS (after fix) | `shots/vm/vml-06-linked.png` |
| VM: backup in snapshot mode, restore to a new VMID, restored VM boots | PASS | `shots/vm/vml-05-backup.png`, `vml-07-restored.png` |
| VM: delete everything | PASS (one stale seed volume, see limitations) | `logs/vm-life.log` |
| CT: template download in the UI, create in the wizard, start | PASS (after fix) | `shots/ct/ct-02-wizard-confirm.png`, `logs/ct.log` |
| CT: console in the browser (xterm) | PASS (after fix) | `shots/ct/ct-03-console.png` |
| CT: config change, snapshot/rollback (btrfs storage), backup, restore, delete | PASS | `shots/ct/ct-04..06`, `logs/ct.log` |
| Firewall: datacenter rules, IP sets, security groups (firewall off) | PASS (after fix) | `logs/misc.log` |
| Firewall: guest-level enable/rules on a test VM, nothing loaded in nft | PASS | `logs/misc.log`; `post/nft.txt` = `pre/nft.txt` (counters ignored) |
| Access: user, ACL, API token, token works with curl, RBAC denials | PASS (17/17) | `logs/access.log`, `logs/access.sh` |
| Backup job: every-minute schedule ran 5 times, retention, prune, removal | PASS | `logs/misc.log` |
| Updates: list loads (6 pending, nothing installed) | PASS | `logs/misc.log`, `shots/smoke-final/node_omarchyhq_updates.png` |
| Cluster page: single node, empty pending list, join policy shown | PASS | `shots/smoke-final/datacenter_cluster.png`, `logs/misc.log` |
| Ansible from the Docker runner over SSH: storage, networks (with apply), cloud-init VM, CT, users/ACLs/token | PASS (after 5 fixes) | `logs/ansible-*-6.log` |
| Ansible idempotence: second run `changed=0` for all four playbooks | PASS | `logs/ansible-*-7.log` |
| Ansible cleanup playbook, and its rerun with `changed=0` | PASS | `logs/ansible-cleanup*.log` |
| `skills/archmox-ansible/SKILL.md` matches the module arguments | PASS (added `archmox_backup_job`) | commit `158f282` |
| Host equals the pre-test snapshot after cleanup | PASS (only `wlo1`'s randomized Wi-Fi MAC differs) | `pre/` vs `post/` |

## Bugs found and fixed (each with a regression test)

| Commit | Bug |
|---|---|
| `becb8ad` | ansible-test sanity failed on the merged `archmox_backup_job` (pylint `_`, missing ignore entry) |
| `081d13e` | `ProtectSystem=full` kept `/etc/ufw` read-only: `network.ufw_allow_bridges` never added a rule |
| `8f3b8d1` | node firewall log returned 500 when the journal had no matches |
| `bd54b1f` | Firewall tab fetched the ruleset/log on load; Cloud-Init tab 404s for VMs without cloud-init |
| `c76496a` | no adopted badge in the resource tree (`managed_by` added to `/cluster/resources`) |
| `ba6bad6`, `8b51256` | flaky cluster tests (ephemeral port reuse; re-import read before replication) |
| `d2e9c04` | a browser on the node aborts requests when a bridge appears: libvirt create skipped its ufw rule, the dialog stayed open, the apply answer was lost and the change auto-reverted. Mutations now finish without the client; the UI chooses the `apply_id` and confirms by it |
| `6e18c07` | deep links to storage content tabs fell back to Summary |
| `05fad51` | VM wizard "Import disk image" sent no disk: every create from a cloud image failed (422) |
| `4030334` | `ansible/run.sh`: SSH refused the bind-mounted `~/.ssh` ("Bad owner or permissions") |
| `5d3010e` | IO thread on a SCSI disk (the wizard default) made libvirt refuse the domain |
| `dd2a655` | cloud-init seed on `sata0` shared target `sda` with the `scsi0` boot disk and replaced it (VM booted iPXE) |
| `eea7b81` | a stale `vm-<id>-cloudinit.raw` made every start skip cloud-init; clones gained a stray empty CD-ROM |
| `061f552` | q35 seed CD-ROM on SATA is invisible to cloud kernels (no AHCI): cloud-init never ran. Seed now on virtio-scsi |
| `06753b0` | first container create failed: `/etc/subuid` rewritten via a temp file in read-only `/etc` |
| `71f5f99` | CT console: `ws_path` carried the ticket and the UI appended it again |
| `d336ce0` | anti-lockout refused every firewall edit while the datacenter firewall was off |
| `2bcd9a4` | `archmox_network apply: true` waited for the apply task before confirming (always reverted); `archmox_ct` create refused `managed_by` |
| `88f5556`, `c3c52c6` | re-applying a VM object re-allocated its disk ("size must be > 0") and regenerated its MAC: never `changed=0` |
| `ee71ed6` | `archmox_volume state=absent` failed when the storage was gone; example playbooks parameterised for throwaway runs |
| `8a3078d` | node Shell tab requested a ticket the Tailscale user can never get (403 in the console) |

## Ansible: what worked

`ansible/run.sh` (Docker runner, `--network host`) over SSH to
`192.168.88.55` with `become: true`. SSH was first blocked by permissions:
`~/.ssh` was bind-mounted as `/root/.ssh` with the user's uid and OpenSSH
refused it. `run.sh` now mounts it at `/host-ssh` and copies it with root
ownership before running (`4030334`). One multiplexed connection kept the ufw
SSH `LIMIT` happy. `-K` is not needed here (passwordless sudo). The example
playbooks were run with `-e @tests/e2e/throwaway.yml`; unmodified, their
defaults would redefine the existing `local` and `libvirt-images` storages.

## Known limitations and remaining issues

- **Unreferenced volumes on destroy.** Deleting a VM frees only the volumes
  its config references. Once, a `vm-9001-cloudinit.raw` remained after the
  wizard VM was deleted; an API reproduction of every lifecycle step freed it
  correctly, so the trigger is not known. The storage `Manager` has no
  per-VMID listing, so sweeping `vm-<id>-*` on destroy is not a small change.
  The stale file is now reused instead of breaking cloud-init (`eea7b81`).
- **Host shell needs a PAM login** (design): Tailscale and token principals
  get an explanation instead of a terminal.
- **A browser on the node itself** logs `net::ERR_NETWORK_CHANGED` when a
  bridge or tap device appears (network create, apply, VM start). The UI
  recovers; browsers on other machines are not affected.
- **Snapshots need btrfs, lvmthin or zfspool storage**; a `dir` storage
  refuses them (CT snapshots were tested on a `btrfs` storage).
- **Enabling the firewall** still requires `firewall.management_cidrs` with a
  DROP input policy (anti-lockout by design). Rules were tested with the
  datacenter firewall off, so guest rules were stored and compiled but not
  loaded into nftables.
- **ufw rules for libvirt networks created before `081d13e`** are added only
  when the network is recreated (host bridges get theirs on the next apply).
- **No group module** in the collection; the cleanup playbook deletes the
  group with `archmox api delete` on the node.
- **Cosmetic:** the adopted VM 100 shows "Bootdisk size: 0 B" on its summary;
  the CT `pending` endpoint lists every key, not only pending ones.
- `archmox-guests` is not enabled on omarchyhq (as decided in FIRST-RUN.md);
  6 package updates are pending and were not installed.

## Template UX re-check (2026-11-27)

After merging the template UX branch (CT wizard empty state, inline
download, `TemplateCatalogDialog`, `import` content migration), the package
was rebuilt and upgraded with `pacman -U` (FIRST-RUN upgrade path). Checks:
`/api/v1/version` reports `60bb34c`, `tailscale serve status` unchanged,
VM 100 still QEMU PID 1911, `verify.sh --baseline` PASS=16 FAIL=0.

Driven with headless Chromium by `web/e2e-live/ct-template.mjs` (VMID 9150,
throwaway isolated network `amxtest1`), screenshots and log in
`/home/ionutz/archmox-e2e-final/`:

| Check | Result | Evidence |
|---|---|---|
| `local` storage has the `import` content type (migration) | PASS | `tpl-01-local-storage.png` |
| Datacenter > Options loads; Save with no change is a no-op | PASS | `tpl-02-options.png` |
| Create CT with no templates: empty state, Next disabled, "Download template…" | PASS | `tpl-03-wizard-empty.png` |
| Inline catalogue download of `alpine-3.22-default` to `local`, auto-selected, Next enabled | PASS | `tpl-04..06-*.png` |
| Create unprivileged CT 9150 from it and start it | PASS (after 2 fixes below) | `tpl-07-wizard-confirm.png`, `tpl-08-ct-running.png` |
| Cleanup: CT, template and network deleted; host back to its prior state | PASS | `ct-template.log` |

Bugs found and fixed on the way: an unprivileged CT on storage `local` could
not be created or started, because the CT's mapped root cannot traverse the
0700 `/var/lib/archmox`.

| Commit | Fix |
|---|---|
| `64d02cf` | create: the daemon opens the template and userns `tar` reads it from stdin (decompressor named explicitly) |
| `3764d7e` | create/backup: userns `tar` gets the rootfs directory as an open file (`/proc/self/fd/3`) |
| `60bb34c` | start: parents of the rootfs and dir mount points that others can't search get an ACL `u:<uid>:x` for the CT's root before every start (`lxc-start` failed with `dir_mount: Permission denied`); package depends on `acl` |

The ACL the check left on `/var/lib/archmox` was removed afterwards to restore
the prior state; the next unprivileged CT start adds it again.
