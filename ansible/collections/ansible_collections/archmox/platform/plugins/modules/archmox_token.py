#!/usr/bin/python
# -*- coding: utf-8 -*-
# SPDX-License-Identifier: AGPL-3.0-or-later
# Copyright (C) archmox contributors
from __future__ import absolute_import, division, print_function

__metaclass__ = type

DOCUMENTATION = r"""
module: archmox_token
short_description: Manage API tokens of an archmox user
description:
  - Creates (or deletes) the token C(userid!tokenid). The secret is returned only when the token is created;
    store it immediately (Ansible Vault, a secrets file) and use the C(no_log) keyword on the task and on tasks that
    use the registered result.
  - An existing token is never recreated, so the secret is never available again. Use O(rotate=true) to delete and
    recreate it.
  - Give a token rights with M(archmox.platform.archmox_acl) (C(type=token), C(ugid=userid!tokenid)).
options:
  userid:
    description: Owner, C(name@realm).
    type: str
    required: true
  tokenid:
    description: Short token id (unique per user).
    type: str
    required: true
  state:
    description: V(present) or V(absent).
    type: str
    default: present
    choices: [present, absent]
  comment:
    description: Free text.
    type: str
  expire:
    description: Expiry as RFC 3339 timestamp.
    type: str
  privsep:
    description: If true the token's rights are the intersection of its own ACL entries and the user's.
    type: bool
    default: true
  rotate:
    description: Delete and recreate an existing token (changes the secret).
    type: bool
    default: false
extends_documentation_fragment:
  - archmox.platform.archmox
author: archmox (@archmox)
"""

EXAMPLES = r"""
- name: Token for CI
  archmox.platform.archmox_token:
    userid: ci@pam
    tokenid: deploy
    comment: CI deployments
  register: tok
  no_log: true

- ansible.builtin.copy:
    content: "{{ tok.secret.full_tokenid }}={{ tok.secret.value }}"
    dest: /root/.archmox-token
    mode: "0600"
  when: tok.secret is defined
  no_log: true
"""

RETURN = r"""
secret:
  description: C(full_tokenid) and C(value). Only present when the token was just created.
  returned: when created
  type: dict
token:
  description: The token record (without the secret).
  returned: when it exists
  type: dict
"""

from ansible.module_utils.basic import AnsibleModule
from ansible_collections.archmox.platform.plugins.module_utils.archmox import ARGSPEC, drop_none, q, run


def work(module, client):
    p = module.params
    path = "/access/users/%s/tokens/%s" % (q(p["userid"]), q(p["tokenid"]))
    cur = client.get_or_none(path)
    ident = "%s!%s" % (p["userid"], p["tokenid"])
    if p["state"] == "absent":
        if cur is not None and not module.check_mode:
            client.call("DELETE", path)
        module.exit_json(changed=cur is not None,
                         diff={"before": "token/%s\n" % ident if cur is not None else "", "after": ""})
    body = drop_none(dict(comment=p["comment"], expire=p["expire"], privsep=p["privsep"]))
    if cur is not None and not p["rotate"]:
        want = dict((k, v) for k, v in body.items() if cur.get(k) != v and not (k == "expire" and v is None))
        if want and not module.check_mode:
            client.request("PUT", path, body)
        module.exit_json(changed=bool(want), token=cur,
                         diff={"before": "", "after": "update token/%s %s\n" % (ident, sorted(want))} if want else {})
    if cur is not None and not module.check_mode:
        client.call("DELETE", path)
    if module.check_mode:
        module.exit_json(changed=True, diff={"before": "", "after": "create token/%s\n" % ident})
    __, secret = client.request("POST", path, body)
    module.exit_json(changed=True, secret=secret, token=client.get_or_none(path),
                     diff={"before": "", "after": "create token/%s\n" % ident})


def main():
    spec = dict(
        userid=dict(type="str", required=True), tokenid=dict(type="str", required=True, no_log=False),
        state=dict(type="str", default="present", choices=["present", "absent"]),
        comment=dict(type="str"), expire=dict(type="str"), privsep=dict(type="bool", default=True),
        rotate=dict(type="bool", default=False),
    )
    spec.update(ARGSPEC)
    module = AnsibleModule(argument_spec=spec, supports_check_mode=True)
    run(module, lambda client: work(module, client))


if __name__ == "__main__":
    main()
