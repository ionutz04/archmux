#!/usr/bin/python
# -*- coding: utf-8 -*-
# Owned by WP-ansible.
from __future__ import annotations

DOCUMENTATION = r"""
module: archmox_apply
short_description: Declaratively reconcile archmox resources
description:
  - Sends an ApplyRequest to C(POST /api/v1/apply). Check mode sends C(dry_run=true).
  - Same schema as the C(resources) section of /etc/archmox/archmox.yaml.
options:
  resources:
    description: ApplyRequest body (storages, networks, users, groups, roles, acl, vms, cts, backup_jobs).
    type: dict
    required: true
  prune:
    description: Delete resources owned by I(owner) that are not listed.
    type: bool
    default: false
  owner:
    description: Value of managed_by for created/updated resources.
    type: str
    default: ansible
  api_url: {type: str, description: "https://<node>:8006; default is the local daemon socket"}
  api_token: {type: str, description: "user@realm!tokenid=secret"}
  api_socket: {type: str, default: /run/archmox/archmoxd.sock, description: daemon socket}
  validate_certs: {type: bool, default: true, description: verify TLS}
  timeout: {type: int, default: 600, description: task wait timeout (s)}
"""

EXAMPLES = r"""
- name: Storages and admin group
  archmox.platform.archmox_apply:
    resources:
      storages:
        - {storage: local, type: dir, path: /var/lib/archmox/storage/local, content: [images, iso, vztmpl, backup, snippets, rootdir]}
      groups: [{groupid: admins}]
      acl: [{path: /, type: group, ugid: admins, roleid: Administrator, propagate: true}]
"""

RETURN = r"""
changes: {description: list of ApplyChange, returned: always, type: list}
"""

from ansible.module_utils.basic import AnsibleModule
from ansible_collections.archmox.platform.plugins.module_utils.archmox import ARGSPEC, ArchmoxError, Client


def main():
    spec = dict(resources=dict(type="dict", required=True), prune=dict(type="bool", default=False),
                owner=dict(type="str", default="ansible"))
    spec.update(ARGSPEC)
    module = AnsibleModule(argument_spec=spec, supports_check_mode=True)
    body = dict(module.params["resources"])
    body.update(dry_run=module.check_mode, prune=module.params["prune"], owner=module.params["owner"])
    client = Client(module.params)
    try:
        _, result = client.request("POST", "/apply", body)
        if result and result.get("upid") and not module.check_mode:
            client.wait_task(result["upid"])
    except ArchmoxError as e:
        module.fail_json(msg=str(e), code=e.code, fields=e.fields)
    changes = (result or {}).get("changes", [])
    diff = {"before": "", "after": "\n".join(
        f"{c['action']} {c['kind']}/{c['id']} {c.get('fields', '')}" for c in changes if c["action"] != "noop")}
    module.exit_json(changed=bool((result or {}).get("changed")), changes=changes, diff=diff)


if __name__ == "__main__":
    main()
