#!/usr/bin/python
# -*- coding: utf-8 -*-
# SPDX-License-Identifier: AGPL-3.0-or-later
# Copyright (C) archmox contributors
from __future__ import absolute_import, division, print_function

__metaclass__ = type

DOCUMENTATION = r"""
module: archmox_user
short_description: Manage archmox users (and the groups they belong to)
description:
  - Reconciles one user through C(POST /apply). Realms are C(pam) (host account, password from PAM),
    C(local) (password stored by archmox) and C(tailscale) (tailnet login, no password).
  - Passwords are write-only, so they cannot be compared. By default a password is only sent when the user
    is created (O(update_password=on_create)).
  - Groups listed in O(groups) are created if they do not exist (empty comment).
  - Grant rights with M(archmox.platform.archmox_acl).
options:
  userid:
    description: User id C(name@realm), for example C(alice@pam) or C(bob@gmail.com@tailscale).
    type: str
    required: true
  state:
    description: V(present) creates or updates, V(absent) deletes the user (its tokens and ACL entries go too).
    type: str
    default: present
    choices: [present, absent]
  enable:
    description: Whether the user may log in.
    type: bool
  groups:
    description: Complete list of group ids the user belongs to.
    type: list
    elements: str
  firstname: {description: First name., type: str}
  lastname: {description: Last name., type: str}
  email: {description: E-mail address., type: str}
  comment: {description: Free text., type: str}
  expire:
    description: Expiry as RFC 3339 timestamp (for example C(2027-01-01T00:00:00Z)).
    type: str
  password:
    description: Password for C(local) realm users.
    type: str
  update_password:
    description: V(always) sends O(password) on every run (always reports a change); V(on_create) only when the user is new.
    type: str
    default: on_create
    choices: [always, on_create]
  owner:
    description: Value of C(managed_by).
    type: str
    default: ansible
extends_documentation_fragment:
  - archmox.platform.archmox
author: archmox (@archmox)
"""

EXAMPLES = r"""
- name: Operator in a group
  archmox.platform.archmox_user:
    userid: alice@pam
    enable: true
    groups: [operators]

- name: Tailnet user (no password)
  archmox.platform.archmox_user:
    userid: bob@example.com@tailscale
    groups: [operators]
"""

RETURN = r"""
changes: {description: ApplyChange list from the server, returned: state=present, type: list, elements: dict}
"""

from ansible.module_utils.basic import AnsibleModule
from ansible_collections.archmox.platform.plugins.module_utils.archmox import (
    ARGSPEC, apply_diff, drop_none, q, run,
)

FIELDS = ["enable", "groups", "firstname", "lastname", "email", "comment", "expire", "password"]


def work(module, client):
    p = module.params
    uid = p["userid"]
    cur = client.get_or_none("/access/users/%s" % q(uid))
    if p["state"] == "absent":
        if cur is not None and not module.check_mode:
            client.call("DELETE", "/access/users/%s" % q(uid))
        module.exit_json(changed=cur is not None,
                         diff={"before": "user/%s\n" % uid if cur is not None else "", "after": ""})
    obj = drop_none(dict((k, p[k]) for k in FIELDS))
    if cur is not None and p["update_password"] == "on_create":
        obj.pop("password", None)
    obj["userid"] = uid
    resources = {"users": [obj]}
    if p["groups"]:
        have = set(g.get("groupid") for g in (client.get("/access/groups") or []))
        resources["groups"] = [{"groupid": g} for g in p["groups"] if g not in have]
    res = client.apply(resources, module.check_mode, owner=p["owner"])
    real = [c for c in res.get("changes", []) if c.get("action") != "noop"]
    module.exit_json(changed=bool(real), changes=res.get("changes", []), diff=apply_diff(real))


def main():
    spec = dict(
        userid=dict(type="str", required=True),
        state=dict(type="str", default="present", choices=["present", "absent"]),
        enable=dict(type="bool"), groups=dict(type="list", elements="str"),
        firstname=dict(type="str"), lastname=dict(type="str"), email=dict(type="str"),
        comment=dict(type="str"), expire=dict(type="str"),
        password=dict(type="str", no_log=True),
        update_password=dict(type="str", default="on_create", choices=["always", "on_create"]),
        owner=dict(type="str", default="ansible"),
    )
    spec.update(ARGSPEC)
    module = AnsibleModule(argument_spec=spec, supports_check_mode=True)
    run(module, lambda client: work(module, client))


if __name__ == "__main__":
    main()
