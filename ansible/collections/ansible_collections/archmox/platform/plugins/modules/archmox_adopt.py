#!/usr/bin/python
# -*- coding: utf-8 -*-
# SPDX-License-Identifier: AGPL-3.0-or-later
# Copyright (C) archmox contributors
from __future__ import absolute_import, division, print_function

__metaclass__ = type

DOCUMENTATION = r"""
module: archmox_adopt
short_description: Adopt (or release) existing libvirt VMs and networks in place
description:
  - Adoption gives an existing libvirt domain a VMID or an existing libvirt network an archmox id without
    redefining or restarting anything. The libvirt XML is backed up first
    (C(/var/lib/archmox/backup/libvirt-xml/<timestamp>/)).
  - The only libvirt write is the archmox C(<metadata>) element of a domain (networks are only registered).
    Adopting a VM also registers the libvirt networks its NICs use and defines the storage C(libvirt-images)
    for disks in C(/var/lib/libvirt/images). V(state=absent) undoes exactly what the adoption did, so the
    domain XML is byte-identical again; full rollback is C(virsh define <backup>/domain-<name>.inactive.xml).
  - Idempotent. An object that is already adopted reports no change. An interrupted adoption is resumed.
  - B(Check mode returns the adoption plan) (disks, NICs, what is created, issues) without changing anything.
    Always run with C(--check) first and read RV(plan). Adopt networks before the VMs that use them.
  - Without check mode the module still asks for the plan first and fails on any blocker in it.
options:
  node:
    description: Node name. Defaults to the node the API belongs to.
    type: str
  kind:
    description: What to adopt.
    type: str
    required: true
    choices: [vm, network]
  name:
    description: libvirt domain or network name.
    type: str
    required: true
  state:
    description: V(present) adopts. V(absent) releases (forgets) it; the libvirt object stays untouched.
    type: str
    default: present
    choices: [present, absent]
  vmid:
    description: VMID to assign (VMs). Omit for the next free id. Pin it for repeatable results.
    type: int
  create_storage:
    description:
      - Create a dir storage for disk directories outside every storage (else such disks stay C(path:) volumes).
      - C(/var/lib/libvirt/images) always maps to the storage C(libvirt-images).
    type: bool
    default: false
  handover_autostart:
    description: Clear libvirt autostart and let archmox start the guest on boot. Default false keeps libvirt autostart.
    type: bool
    default: false
extends_documentation_fragment:
  - archmox.platform.archmox
author: archmox (@archmox)
"""

EXAMPLES = r"""
- name: Plan
  archmox.platform.archmox_adopt:
    kind: vm
    name: ubuntu2204
    vmid: 100
  check_mode: true
  register: plan

- ansible.builtin.debug: {var: plan.plan}

- name: Adopt
  archmox.platform.archmox_adopt:
    kind: vm
    name: ubuntu2204
    vmid: 100
"""

RETURN = r"""
plan: {description: Adoption plan (AdoptCandidate of the dry run), returned: when not yet adopted, type: dict}
candidate: {description: Scan record of the object, returned: always, type: dict}
blockers: {description: Blocker issues of the plan, returned: check mode, type: list, elements: dict}
"""

from ansible.module_utils.basic import AnsibleModule
from ansible_collections.archmox.platform.plugins.module_utils.archmox import ARGSPEC, ArchmoxError, q, run


def work(module, client):
    p = module.params
    node = p["node"] or client.local_node()
    scan = client.get("/nodes/%s/adopt/scan" % q(node)) or {}
    cand = next((c for c in scan.get("candidates", []) if c.get("kind") == p["kind"] and c.get("name") == p["name"]), None)
    if cand is None:
        raise ArchmoxError(404, "not_found", "no libvirt %s named %r on %s" % (p["kind"], p["name"], node))
    managed = bool(cand.get("managed"))
    if p["state"] == "absent":
        if not managed:
            module.exit_json(changed=False, candidate=cand)
        if not module.check_mode:
            body = {"vmid": cand.get("vmid")} if p["kind"] == "vm" else {"network": p["name"]}
            client.call("POST", "/nodes/%s/adopt/release" % q(node), body)
        module.exit_json(changed=True, candidate=cand, diff={"before": "adopted %s/%s\n" % (p["kind"], p["name"]), "after": ""})
    if managed:
        if p["kind"] == "vm" and p["vmid"] and cand.get("vmid") and cand["vmid"] != p["vmid"]:
            raise ArchmoxError(409, "conflict", "%s is already adopted as VMID %s, not %s" % (p["name"], cand["vmid"], p["vmid"]))
        module.exit_json(changed=False, candidate=cand)
    body = dict(kind=p["kind"], name=p["name"], create_storage=p["create_storage"],
                handover_autostart=p["handover_autostart"])
    if p["vmid"]:
        body["vmid"] = p["vmid"]
    # The dry run (200, AdoptCandidate) is the authoritative plan: it checks
    # the requested VMID and storage options, which the scan does not know.
    __, plan = client.request("POST", "/nodes/%s/adopt" % q(node), dict(body, dry_run=True))
    plan = plan or {}
    blockers = [i for i in plan.get("issues", []) if i.get("severity") == "blocker"]
    diff = {"before": "", "after": "adopt %s/%s%s\n" % (p["kind"], p["name"], " as VMID %s" % plan["vmid"] if plan.get("vmid") else "")}
    if module.check_mode:
        module.exit_json(changed=True, plan=plan, candidate=cand, blockers=blockers, diff=diff)
    if blockers:
        raise ArchmoxError(409, "conflict", "adoption blocked: " + "; ".join(b.get("message", "") for b in blockers))
    if p["kind"] == "vm" and not p["vmid"] and plan.get("vmid"):
        body["vmid"] = plan["vmid"]  # adopt exactly what was planned
    client.call("POST", "/nodes/%s/adopt" % q(node), body)
    module.exit_json(changed=True, plan=plan, candidate=cand, diff=diff)


def main():
    spec = dict(
        node=dict(type="str"), kind=dict(type="str", required=True, choices=["vm", "network"]),
        name=dict(type="str", required=True),
        state=dict(type="str", default="present", choices=["present", "absent"]),
        vmid=dict(type="int"), create_storage=dict(type="bool", default=False),
        handover_autostart=dict(type="bool", default=False),
    )
    spec.update(ARGSPEC)
    module = AnsibleModule(argument_spec=spec, supports_check_mode=True)
    run(module, lambda client: work(module, client))


if __name__ == "__main__":
    main()
