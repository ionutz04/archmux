#!/usr/bin/python
# -*- coding: utf-8 -*-
# SPDX-License-Identifier: AGPL-3.0-or-later
# Copyright (C) archmox contributors
from __future__ import absolute_import, division, print_function

__metaclass__ = type

DOCUMENTATION = r"""
module: archmox_cluster_node
short_description: Accept, reject or remove cluster nodes discovered on the tailnet
description:
  - Run it on a node that is already a cluster member (a single node counts as a cluster of one). Candidate
    nodes appear in the pending list once they run C(archmoxd) and carry a discovery tag (default C(tag:archmox)).
  - V(accepted) is idempotent. A node that is already a member is unchanged. A pending node is accepted
    (a join task is started and awaited). Use O(wait_for_pending) to give discovery time to find a node that was
    just installed (discovery runs every 30 s; the module also triggers a scan).
  - Auto-accept can make this unnecessary (C(archmox_auto_accept) in the role).
options:
  name:
    description: Node name of the candidate or member.
    type: str
  id:
    description: Node id of the candidate (alternative to O(name)).
    type: str
  state:
    description:
      - V(accepted) joins a pending node. V(rejected) hides a pending node (reversible with V(unrejected)).
      - V(absent) removes a member from the cluster (refused while it still holds guests unless O(force)).
    type: str
    default: accepted
    choices: [accepted, rejected, unrejected, absent]
  role:
    description: Raft role for a new member.
    type: str
    default: auto
    choices: [auto, voter, nonvoter]
  force:
    description: With O(state=absent), remove even if guests remain.
    type: bool
    default: false
  wait_for_pending:
    description: Seconds to wait (rescanning every 5 s) for the candidate to show up as pending.
    type: int
    default: 0
extends_documentation_fragment:
  - archmox.platform.archmox
author: archmox (@archmox)
"""

EXAMPLES = r"""
- name: Accept the node that was just installed
  archmox.platform.archmox_cluster_node:
    name: node2
    wait_for_pending: 180
    timeout: 300

- name: Remove a decommissioned member
  archmox.platform.archmox_cluster_node:
    name: node3
    state: absent
"""

RETURN = r"""
node: {description: The member or pending record, returned: when found, type: dict}
"""

import time

from ansible.module_utils.basic import AnsibleModule
from ansible_collections.archmox.platform.plugins.module_utils.archmox import ARGSPEC, ArchmoxError, q, run


def match(rec, p):
    if p["id"]:
        return rec.get("id") == p["id"]
    return rec.get("node") == p["name"]


def find_pending(client, p, include_rejected):
    qs = "?all=1" if include_rejected else ""
    for rec in client.get("/cluster/pending%s" % qs) or []:
        if match(rec, p):
            return rec
    return None


def work(module, client):
    p = module.params
    if not p["id"] and not p["name"]:
        raise ArchmoxError(400, "bad_request", "give name or id")
    members = client.get("/cluster/nodes") or []
    member = next((m for m in members if match(m, p)), None)
    state = p["state"]

    if state == "absent":
        if member is None:
            module.exit_json(changed=False)
        if not module.check_mode:
            client.call("DELETE", "/cluster/nodes/%s%s" % (q(member["node"]), "?force=true" if p["force"] else ""))
        module.exit_json(changed=True, node=member, diff={"before": "member %s\n" % member["node"], "after": ""})

    if state == "accepted" and member is not None:
        module.exit_json(changed=False, node=member)

    deadline = time.time() + p["wait_for_pending"]
    pend = find_pending(client, p, state == "unrejected")
    while pend is None and time.time() < deadline and not module.check_mode:
        client.request("POST", "/cluster/discovery/scan")
        pend = find_pending(client, p, state == "unrejected")
        if pend is None:
            time.sleep(5)
    if pend is None:
        if module.check_mode and state == "accepted" and p["wait_for_pending"]:
            module.exit_json(changed=True, msg="node not pending yet; would wait up to %ss" % p["wait_for_pending"])
        raise ArchmoxError(404, "not_found", "node %s is neither a member nor pending (is archmoxd running there, "
                           "tagged with a discovery tag, and reachable on tcp/8007?)" % (p["name"] or p["id"]))

    if state == "accepted":
        if pend.get("state") not in ("pending", "await_consent", None):
            raise ArchmoxError(409, "conflict", "node %s cannot be accepted: state=%s reason=%s" %
                               (pend.get("node"), pend.get("state"), pend.get("reason")))
        if not module.check_mode:
            client.call("POST", "/cluster/pending/%s/accept" % q(pend["id"]), {"role": p["role"]})
        module.exit_json(changed=True, node=pend, diff={"before": "", "after": "accept %s\n" % pend["node"]})
    if state == "rejected":
        if pend.get("state") == "rejected":
            module.exit_json(changed=False, node=pend)
        if not module.check_mode:
            client.request("POST", "/cluster/pending/%s/reject" % q(pend["id"]))
        module.exit_json(changed=True, node=pend)
    # unrejected
    if pend.get("state") != "rejected":
        module.exit_json(changed=False, node=pend)
    if not module.check_mode:
        client.request("DELETE", "/cluster/pending/%s/reject" % q(pend["id"]))
    module.exit_json(changed=True, node=pend)


def main():
    spec = dict(
        name=dict(type="str"), id=dict(type="str"),
        state=dict(type="str", default="accepted", choices=["accepted", "rejected", "unrejected", "absent"]),
        role=dict(type="str", default="auto", choices=["auto", "voter", "nonvoter"]),
        force=dict(type="bool", default=False), wait_for_pending=dict(type="int", default=0),
    )
    spec.update(ARGSPEC)
    module = AnsibleModule(argument_spec=spec, supports_check_mode=True,
                           mutually_exclusive=[("name", "id")], required_one_of=[("name", "id")])
    run(module, lambda client: work(module, client))


if __name__ == "__main__":
    main()
