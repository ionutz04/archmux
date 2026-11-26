#!/usr/bin/python
# -*- coding: utf-8 -*-
# SPDX-License-Identifier: AGPL-3.0-or-later
# Copyright (C) archmox contributors
from __future__ import absolute_import, division, print_function

__metaclass__ = type

DOCUMENTATION = r"""
module: archmox_network
short_description: Define archmox networks (bridges, bonds, VLANs, libvirt networks)
description:
  - Reconciles one network of a node through C(POST /apply). Bridge, bond and VLAN changes stay I(pending)
    until applied; libvirt networks take effect immediately.
  - With O(apply=true) the module applies pending changes (C(POST /nodes/{node}/network/apply), which
    auto-reverts unless confirmed) and confirms them itself when the API is still reachable. A lost
    connection means the node reverts on its own after the timeout.
  - archmox never touches NetworkManager connections it does not own and never changes routes.
    Do not enslave the uplink (for example C(enp86s0)) of a live workstation.
options:
  node:
    description: Node name. Defaults to the node the API belongs to.
    type: str
  id:
    description: Interface name (bridge, bond, vlan) or libvirt network name.
    type: str
    required: true
  state:
    description: V(present) creates or updates, V(absent) marks it for deletion (refused while guests use it).
    type: str
    default: present
    choices: [present, absent]
  type:
    description: Network type. Required when creating.
    type: str
    choices: [bridge, bond, vlan, libvirt]
  autostart:
    description: Bring the network up at boot.
    type: bool
  comments:
    description: Free text.
    type: str
  bridge_ports:
    description: Bridge member interfaces. Leave empty for a bridge with no physical port.
    type: list
    elements: str
  vlan_aware:
    description: VLAN aware bridge.
    type: bool
  stp:
    description: Spanning tree on a bridge.
    type: bool
  slaves:
    description: Bond member interfaces.
    type: list
    elements: str
  bond_mode:
    description: Bond mode, for example C(active-backup) or C(802.3ad).
    type: str
  bond_xmit_hash_policy:
    description: Bond hash policy.
    type: str
  vlan_raw_device:
    description: Parent device of a VLAN interface.
    type: str
  vlan_id:
    description: VLAN id.
    type: int
  method:
    description: Address method of the host interface.
    type: str
    choices: [static, dhcp, manual]
  cidr:
    description: IPv4 address with prefix.
    type: str
  gateway:
    description: IPv4 gateway.
    type: str
  cidr6:
    description: IPv6 address with prefix.
    type: str
  gateway6:
    description: IPv6 gateway.
    type: str
  mtu:
    description: MTU.
    type: int
  libvirt:
    description:
      - Settings of a libvirt network, with the keys C(forward), C(bridge), C(cidr) and C(dhcp_range) (a two item list).
      - Forward modes are C(nat), C(route), C(isolated) and C(open).
    type: dict
  apply:
    description: Apply pending bridge/bond/VLAN changes of the node after reconciling.
    type: bool
    default: false
  confirm_timeout:
    description: Seconds before an unconfirmed apply reverts.
    type: int
    default: 60
  owner:
    description: Value of C(managed_by).
    type: str
    default: ansible
extends_documentation_fragment:
  - archmox.platform.archmox
author: archmox (@archmox)
"""

EXAMPLES = r"""
- name: Isolated NAT-less libvirt network for lab VMs
  archmox.platform.archmox_network:
    id: lab
    type: libvirt
    autostart: true
    libvirt:
      forward: isolated
      bridge: virbr-lab
      cidr: 192.168.150.1/24
      dhcp_range: [192.168.150.10, 192.168.150.200]

- name: Host-only bridge without physical ports (safe on a workstation)
  archmox.platform.archmox_network:
    id: vmbr1
    type: bridge
    autostart: true
    cidr: 10.10.10.1/24
    method: static
    apply: true
"""

RETURN = r"""
changes: {description: ApplyChange list from the server, returned: state=present, type: list, elements: dict}
applied: {description: True when pending changes were applied and confirmed, returned: always, type: bool}
"""

import time
import uuid

from ansible.module_utils.basic import AnsibleModule
from ansible_collections.archmox.platform.plugins.module_utils.archmox import (
    ARGSPEC, ArchmoxError, apply_diff, drop_none, q, run,
)

FIELDS = ["type", "autostart", "comments", "bridge_ports", "vlan_aware", "stp", "slaves", "bond_mode",
          "bond_xmit_hash_policy", "vlan_raw_device", "vlan_id", "method", "cidr", "gateway", "cidr6",
          "gateway6", "mtu", "libvirt"]


def apply_pending(module, client, node, current):
    """Apply + confirm bridge/bond/vlan changes. Returns True when something was applied."""
    if module.check_mode:
        return bool(current and current.get("pending"))
    nets = client.get("/nodes/%s/network" % q(node)) or []
    if not any(n.get("pending") for n in nets):
        return False
    # The netapply task runs until the change is confirmed (or reverted at
    # the deadline), so confirm first and wait for the task afterwards. The
    # apply id is chosen here so a lost answer can still be confirmed.
    apply_id = uuid.uuid4().hex[:16]
    timeout = module.params["confirm_timeout"]
    res = {}
    try:
        res = client.request("POST", "/nodes/%s/network/apply" % q(node),
                             {"timeout": timeout, "apply_id": apply_id})[1] or {}
    except ArchmoxError as e:
        if e.status not in (0, 502, 503, 504):
            raise
    deadline = time.time() + max(5, timeout - 5)
    while True:
        try:
            client.request("POST", "/nodes/%s/network/confirm" % q(node), {"apply_id": res.get("apply_id") or apply_id})
            break
        except ArchmoxError as e:
            if e.status in (0, 502, 503, 504) and time.time() < deadline:
                time.sleep(2)
                continue
            raise
    if res.get("upid"):
        client.wait_task(res["upid"])
    return True


def work(module, client):
    p = module.params
    node = p["node"] or client.local_node()
    nid = p["id"]
    cur = client.get_or_none("/nodes/%s/network/%s" % (q(node), q(nid)))
    changed, changes, diff = False, [], {"before": "", "after": ""}
    if p["state"] == "absent":
        if cur is not None:
            changed = True
            diff = {"before": "network/%s\n" % nid, "after": ""}
            if not module.check_mode:
                client.request("DELETE", "/nodes/%s/network/%s" % (q(node), q(nid)))
    else:
        obj = drop_none(dict((k, p[k]) for k in FIELDS))
        obj.update(id=nid, node=node)
        res = client.apply({"networks": [obj]}, module.check_mode, owner=p["owner"])
        changes = [c for c in res.get("changes", []) if c.get("kind") == "network"]
        real = [c for c in changes if c.get("action") != "noop"]
        changed = bool(real)
        diff = apply_diff(real)
        if not module.check_mode:
            cur = client.get_or_none("/nodes/%s/network/%s" % (q(node), q(nid)))
    applied = False
    is_bridge_like = (p["type"] or (cur or {}).get("type")) != "libvirt"
    if p["apply"] and is_bridge_like:
        applied = apply_pending(module, client, node, cur)
        changed = changed or applied
    module.exit_json(changed=changed, changes=changes, applied=applied, diff=diff)


def main():
    spec = dict(
        node=dict(type="str"), id=dict(type="str", required=True),
        state=dict(type="str", default="present", choices=["present", "absent"]),
        type=dict(type="str", choices=["bridge", "bond", "vlan", "libvirt"]),
        autostart=dict(type="bool"), comments=dict(type="str"),
        bridge_ports=dict(type="list", elements="str"), vlan_aware=dict(type="bool"), stp=dict(type="bool"),
        slaves=dict(type="list", elements="str"), bond_mode=dict(type="str"),
        bond_xmit_hash_policy=dict(type="str"), vlan_raw_device=dict(type="str"), vlan_id=dict(type="int"),
        method=dict(type="str", choices=["static", "dhcp", "manual"]),
        cidr=dict(type="str"), gateway=dict(type="str"), cidr6=dict(type="str"), gateway6=dict(type="str"),
        mtu=dict(type="int"), libvirt=dict(type="dict"),
        apply=dict(type="bool", default=False), confirm_timeout=dict(type="int", default=60),
        owner=dict(type="str", default="ansible"),
    )
    spec.update(ARGSPEC)
    module = AnsibleModule(argument_spec=spec, supports_check_mode=True)
    run(module, lambda client: work(module, client))


if __name__ == "__main__":
    main()
