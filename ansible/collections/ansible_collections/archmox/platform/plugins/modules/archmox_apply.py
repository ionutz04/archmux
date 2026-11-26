#!/usr/bin/python
# -*- coding: utf-8 -*-
# SPDX-License-Identifier: AGPL-3.0-or-later
# Copyright (C) archmox contributors
from __future__ import absolute_import, division, print_function

__metaclass__ = type

DOCUMENTATION = r"""
module: archmox_apply
short_description: Declaratively reconcile archmox resources
description:
  - Sends an ApplyRequest to C(POST /api/v1/apply), the same schema as the C(resources:) section of
    C(/etc/archmox/archmox.yaml). The server compares desired and current state, so the module is idempotent.
  - Check mode sends C(dry_run=true) and reports the planned changes (RV(changes)) without applying them.
  - Objects are matched by id (storage id, network node+id, userid, groupid, roleid, ACL path+type+ugid+roleid,
    vmid). Only fields you give are compared; omitted fields stay as they are.
  - With O(prune=true) every object whose C(managed_by) equals O(owner) and that is not listed is deleted.
    Objects created by hand or by the config file are never pruned.
options:
  resources:
    description:
      - ApplyRequest body with the lists C(storages), C(networks), C(users), C(groups), C(roles), C(acl), C(vms),
        C(cts) and C(backup_jobs).
      - A C(cts) entry for a container that does not exist yet is created when it carries C(ostemplate)
        (unprivileged, no host bind mounts; root password and SSH keys need M(archmox.platform.archmox_ct)).
    type: dict
    required: true
  prune:
    description: Delete objects owned by O(owner) that are not listed.
    type: bool
    default: false
  owner:
    description: Value of C(managed_by) for created and updated resources.
    type: str
    default: ansible
extends_documentation_fragment:
  - archmox.platform.archmox
author: archmox (@archmox)
"""

EXAMPLES = r"""
- name: Storages, a group and its rights
  archmox.platform.archmox_apply:
    resources:
      storages:
        - {storage: local, type: dir, path: /var/lib/archmox/storage/local,
           content: [images, iso, vztmpl, backup, snippets, rootdir, import]}
      groups: [{groupid: operators}]
      acl:
        - {path: /vms, type: group, ugid: operators, roleid: VMUser, propagate: true}
"""

RETURN = r"""
changes:
  description: ApplyChange list (kind, id, action create/update/delete/noop, fields, pending).
  returned: always
  type: list
  elements: dict
"""

from ansible.module_utils.basic import AnsibleModule
from ansible_collections.archmox.platform.plugins.module_utils.archmox import ARGSPEC, apply_diff, run

LISTS = ("storages", "networks", "users", "groups", "roles", "acl", "vms", "cts", "backup_jobs")


def work(module, client):
    res = module.params["resources"]
    unknown = [k for k in res if k not in LISTS]
    if unknown:
        module.fail_json(msg="unknown resource list(s): %s (valid: %s)" % (", ".join(sorted(unknown)), ", ".join(LISTS)))
    result = client.apply(res, module.check_mode, owner=module.params["owner"], prune=module.params["prune"])
    changes = result.get("changes", [])
    real = [c for c in changes if c.get("action") != "noop"]
    module.exit_json(changed=bool(result.get("changed", bool(real))), changes=changes, diff=apply_diff(real))


def main():
    spec = dict(resources=dict(type="dict", required=True), prune=dict(type="bool", default=False),
                owner=dict(type="str", default="ansible"))
    spec.update(ARGSPEC)
    module = AnsibleModule(argument_spec=spec, supports_check_mode=True)
    run(module, lambda client: work(module, client))


if __name__ == "__main__":
    main()
