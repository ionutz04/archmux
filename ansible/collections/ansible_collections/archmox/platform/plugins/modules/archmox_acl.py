#!/usr/bin/python
# -*- coding: utf-8 -*-
# SPDX-License-Identifier: AGPL-3.0-or-later
# Copyright (C) archmox contributors
from __future__ import absolute_import, division, print_function

__metaclass__ = type

DOCUMENTATION = r"""
module: archmox_acl
short_description: Grant or revoke a role for a user, group or token on an ACL path
description:
  - One ACL entry is C(path + type + ugid + roleid). Idempotent, an identical entry is not rewritten, a
    different C(propagate) value updates it.
  - ACL paths are C(/), C(/vms), C(/vms/<vmid>), C(/storage/<id>), C(/network/<node>), C(/nodes/<node>),
    C(/access), C(/cluster) and C(/pool/<id>).
  - Built-in roles are Administrator, NoAccess, Auditor, VMAdmin, VMPowerUser, VMUser, DatastoreAdmin, DatastoreUser,
    NetworkAdmin, NetworkUser, NodeAdmin, ClusterAdmin and UserAdmin. Custom roles go through M(archmox.platform.archmox_apply).
options:
  path:
    description: ACL path.
    type: str
    required: true
  type:
    description: Kind of subject.
    type: str
    required: true
    choices: [user, group, token]
  ugid:
    description: User id, group id, or C(user@realm!tokenid).
    type: str
    required: true
  roleid:
    description: Role name.
    type: str
    required: true
  propagate:
    description: Apply the role to sub-paths too.
    type: bool
    default: true
  state:
    description: V(present) adds the entry, V(absent) removes it.
    type: str
    default: present
    choices: [present, absent]
extends_documentation_fragment:
  - archmox.platform.archmox
author: archmox (@archmox)
"""

EXAMPLES = r"""
- name: Operators may use every VM
  archmox.platform.archmox_acl:
    path: /vms
    type: group
    ugid: operators
    roleid: VMUser

- name: Revoke
  archmox.platform.archmox_acl:
    path: /vms
    type: group
    ugid: operators
    roleid: VMUser
    state: absent
"""

RETURN = r"""
entry: {description: The ACL entry, returned: always, type: dict}
"""

from ansible.module_utils.basic import AnsibleModule
from ansible_collections.archmox.platform.plugins.module_utils.archmox import ARGSPEC, run


def work(module, client):
    p = module.params
    want = dict(path=p["path"], type=p["type"], ugid=p["ugid"], roleid=p["roleid"], propagate=p["propagate"])
    cur = None
    for e in client.get("/access/acl") or []:
        if all(e.get(k) == want[k] for k in ("path", "type", "ugid", "roleid")):
            cur = e
            break
    line = "%s %s %s %s propagate=%s\n" % (want["path"], want["type"], want["ugid"], want["roleid"],
                                           str(want["propagate"]).lower())
    if p["state"] == "absent":
        if cur is not None and not module.check_mode:
            body = dict(want)
            body["delete"] = True
            client.request("PUT", "/access/acl", body)
        module.exit_json(changed=cur is not None, entry=want,
                         diff={"before": line if cur is not None else "", "after": ""})
    if cur is not None and bool(cur.get("propagate")) == bool(want["propagate"]):
        module.exit_json(changed=False, entry=want)
    if not module.check_mode:
        client.request("PUT", "/access/acl", want)
    before = ""
    if cur is not None:
        before = "%s %s %s %s propagate=%s\n" % (
            cur["path"], cur["type"], cur["ugid"], cur["roleid"], str(bool(cur.get("propagate"))).lower())
    module.exit_json(changed=True, entry=want, diff={"before": before, "after": line})


def main():
    spec = dict(
        path=dict(type="str", required=True),
        type=dict(type="str", required=True, choices=["user", "group", "token"]),
        ugid=dict(type="str", required=True), roleid=dict(type="str", required=True),
        propagate=dict(type="bool", default=True),
        state=dict(type="str", default="present", choices=["present", "absent"]),
    )
    spec.update(ARGSPEC)
    module = AnsibleModule(argument_spec=spec, supports_check_mode=True)
    run(module, lambda client: work(module, client))


if __name__ == "__main__":
    main()
