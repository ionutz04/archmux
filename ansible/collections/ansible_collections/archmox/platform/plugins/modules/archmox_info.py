#!/usr/bin/python
# -*- coding: utf-8 -*-
# SPDX-License-Identifier: AGPL-3.0-or-later
# Copyright (C) archmox contributors
from __future__ import absolute_import, division, print_function

__metaclass__ = type

DOCUMENTATION = r"""
module: archmox_info
short_description: Read-only facts about an archmox node and cluster
description:
  - Gathers the requested parts of the platform state. Never changes anything (also runs in check mode).
options:
  gather:
    description:
      - Parts to collect. V(version), V(nodes) (cluster-wide node list), V(members) (Raft members), V(cluster)
        (status), V(pending) (discovered nodes awaiting acceptance), V(vms), V(cts) (cluster resources),
        V(storages), V(networks) (of O(node)), V(users), V(groups), V(roles), V(acl), V(tasks) (recent).
    type: list
    elements: str
    default: [version, nodes]
    choices: [version, nodes, members, cluster, pending, vms, cts, storages, networks, users, groups, roles, acl, tasks]
  node:
    description: Node for per-node parts such as V(networks). Defaults to the node the API belongs to.
    type: str
extends_documentation_fragment:
  - archmox.platform.archmox
author: archmox (@archmox)
"""

EXAMPLES = r"""
- archmox.platform.archmox_info:
    gather: [vms, pending]
  register: info

- ansible.builtin.debug:
    msg: "{{ info.vms | map(attribute='name') | list }}"
"""

RETURN = r"""
version: {description: Daemon version info, returned: when requested, type: dict}
nodes: {description: Node list, returned: when requested, type: list, elements: dict}
members: {description: Cluster members, returned: when requested, type: list, elements: dict}
cluster: {description: Cluster status, returned: when requested, type: dict}
pending: {description: Discovered nodes (PendingNode), returned: when requested, type: list, elements: dict}
vms: {description: "VM resources (vmid, name, node, status)", returned: when requested, type: list, elements: dict}
cts: {description: Container resources, returned: when requested, type: list, elements: dict}
storages: {description: Storage definitions, returned: when requested, type: list, elements: dict}
networks: {description: Networks of the node, returned: when requested, type: list, elements: dict}
users: {description: Users, returned: when requested, type: list, elements: dict}
groups: {description: Groups, returned: when requested, type: list, elements: dict}
roles: {description: Roles, returned: when requested, type: list, elements: dict}
acl: {description: ACL entries, returned: when requested, type: list, elements: dict}
tasks: {description: Recent tasks, returned: when requested, type: list, elements: dict}
"""

from ansible.module_utils.basic import AnsibleModule
from ansible_collections.archmox.platform.plugins.module_utils.archmox import ARGSPEC, q, run

PATHS = {
    "version": "/version", "nodes": "/nodes", "members": "/cluster/nodes", "cluster": "/cluster/status",
    "pending": "/cluster/pending", "vms": "/cluster/resources?type=qemu", "cts": "/cluster/resources?type=lxc",
    "storages": "/storage", "users": "/access/users", "groups": "/access/groups", "roles": "/access/roles",
    "acl": "/access/acl", "tasks": "/cluster/tasks",
}


def work(module, client):
    out = {}
    for part in module.params["gather"]:
        if part == "networks":
            node = module.params["node"] or client.local_node()
            out[part] = client.get("/nodes/%s/network" % q(node))
        else:
            out[part] = client.get(PATHS[part])
    module.exit_json(changed=False, **out)


def main():
    spec = dict(
        gather=dict(type="list", elements="str", default=["version", "nodes"],
                    choices=["version", "nodes", "members", "cluster", "pending", "vms", "cts", "storages",
                             "networks", "users", "groups", "roles", "acl", "tasks"]),
        node=dict(type="str"),
    )
    spec.update(ARGSPEC)
    module = AnsibleModule(argument_spec=spec, supports_check_mode=True)
    run(module, lambda client: work(module, client))


if __name__ == "__main__":
    main()
