#!/usr/bin/python
# -*- coding: utf-8 -*-
# SPDX-License-Identifier: AGPL-3.0-or-later
# Copyright (C) archmox contributors
from __future__ import absolute_import, division, print_function

__metaclass__ = type

DOCUMENTATION = r"""
module: archmox_storage
short_description: Define or remove archmox storages
description:
  - Reconciles one storage definition through C(POST /apply) (idempotent, check mode = dry run).
  - Removing a definition (O(state=absent)) never deletes data.
  - For a C(dir) storage on btrfs, C(nocow) defaults to true (the C(images/) directory gets C(chattr +C)
    while empty). Set O(nocow=false) for directories that already hold copy-on-write images.
options:
  storage:
    description: Storage id.
    type: str
    required: true
  state:
    description: V(present) creates or updates, V(absent) removes the definition.
    type: str
    default: present
    choices: [present, absent]
  type:
    description: Storage type. Required when creating.
    type: str
    choices: [dir, btrfs, lvmthin, nfs, zfspool]
  content:
    description: Allowed content types.
    type: list
    elements: str
    choices: [images, rootdir, iso, vztmpl, backup, snippets, import]
  path:
    description: Directory (C(dir), C(btrfs)).
    type: str
  nodes:
    description: Restrict the storage to these nodes (default all).
    type: list
    elements: str
  shared:
    description: Mark the storage as shared between nodes.
    type: bool
  disabled:
    description: Disable the storage without removing it.
    type: bool
  nocow:
    description: Apply nodatacow on btrfs (C(dir) only). Default C(auto).
    type: bool
  vgname:
    description: LVM volume group (C(lvmthin)).
    type: str
  thinpool:
    description: LVM thin pool (C(lvmthin)).
    type: str
  server:
    description: NFS server (C(nfs)).
    type: str
  export:
    description: NFS export (C(nfs)).
    type: str
  options:
    description: NFS mount options.
    type: str
  pool:
    description: ZFS pool name (C(zfspool)).
    type: str
  format:
    description: Default image format.
    type: str
  owner:
    description: Value of C(managed_by).
    type: str
    default: ansible
extends_documentation_fragment:
  - archmox.platform.archmox
author: archmox (@archmox)
"""

EXAMPLES = r"""
- name: Directory storage for everything
  archmox.platform.archmox_storage:
    storage: local
    type: dir
    path: /var/lib/archmox/storage/local
    content: [images, rootdir, iso, vztmpl, backup, snippets, import]

- name: Existing libvirt image directory, keep copy-on-write files as they are
  archmox.platform.archmox_storage:
    storage: libvirt-images
    type: dir
    path: /var/lib/libvirt/images
    content: [images, iso]
    nocow: false

- name: NFS ISO library
  archmox.platform.archmox_storage:
    storage: nfs-iso
    type: nfs
    server: 192.168.88.10
    export: /srv/iso
    content: [iso, vztmpl]
"""

RETURN = r"""
changes: {description: ApplyChange list from the server, returned: state=present, type: list, elements: dict}
"""

from ansible.module_utils.basic import AnsibleModule
from ansible_collections.archmox.platform.plugins.module_utils.archmox import (
    ARGSPEC, apply_diff, drop_none, q, run,
)

FIELDS = ["type", "content", "path", "nodes", "shared", "disabled", "nocow", "vgname", "thinpool",
          "server", "export", "options", "pool", "format"]


def work(module, client):
    p = module.params
    sid = p["storage"]
    if p["state"] == "absent":
        exists = client.get_or_none("/storage/%s" % q(sid)) is not None
        if exists and not module.check_mode:
            client.call("DELETE", "/storage/%s" % q(sid))
        diff = {"before": "storage/%s\n" % sid if exists else "", "after": ""}
        module.exit_json(changed=exists, diff=diff)
    obj = drop_none(dict((k, p[k]) for k in FIELDS))
    obj["storage"] = sid
    res = client.apply({"storages": [obj]}, module.check_mode, owner=p["owner"])
    changes = [c for c in res.get("changes", []) if c.get("kind") == "storage"]
    real = [c for c in changes if c.get("action") != "noop"]
    module.exit_json(changed=bool(real), changes=changes, diff=apply_diff(real))


def main():
    spec = dict(
        storage=dict(type="str", required=True),
        state=dict(type="str", default="present", choices=["present", "absent"]),
        type=dict(type="str", choices=["dir", "btrfs", "lvmthin", "nfs", "zfspool"]),
        content=dict(type="list", elements="str",
                     choices=["images", "rootdir", "iso", "vztmpl", "backup", "snippets", "import"]),
        path=dict(type="str"), nodes=dict(type="list", elements="str"),
        shared=dict(type="bool"), disabled=dict(type="bool"), nocow=dict(type="bool"),
        vgname=dict(type="str"), thinpool=dict(type="str"), server=dict(type="str"),
        export=dict(type="str"), options=dict(type="str"), pool=dict(type="str"), format=dict(type="str"),
        owner=dict(type="str", default="ansible"),
    )
    spec.update(ARGSPEC)
    module = AnsibleModule(argument_spec=spec, supports_check_mode=True)
    run(module, lambda client: work(module, client))


if __name__ == "__main__":
    main()
