#!/usr/bin/python
# -*- coding: utf-8 -*-
# SPDX-License-Identifier: AGPL-3.0-or-later
# Copyright (C) archmox contributors
from __future__ import absolute_import, division, print_function

__metaclass__ = type

DOCUMENTATION = r"""
module: archmox_volume
short_description: Fetch, upload or delete ISO, template, cloud-image and snippet volumes
description:
  - Idempotent by filename. If a volume with O(filename) already exists in the storage for that O(content)
    type, nothing is downloaded or uploaded again.
  - O(url) makes the node download the file (task is awaited). O(src) uploads a file that exists on the node.
options:
  node:
    description: Node name. Defaults to the node the API belongs to.
    type: str
  storage:
    description: Storage id.
    type: str
    required: true
  content:
    description: Volume kind. C(import) holds cloud images used with C(import_from).
    type: str
    required: true
    choices: [iso, vztmpl, import, snippets]
  filename:
    description: Target file name inside the storage.
    type: str
    required: true
  state:
    description: V(present) ensures the volume exists, V(absent) deletes it (refused while a guest uses it).
    type: str
    default: present
    choices: [present, absent]
  url:
    description: Source URL downloaded by the node.
    type: str
  src:
    description: Path of a file on the node to upload (alternative to O(url)).
    type: path
  checksum:
    description: Expected checksum of the file.
    type: str
  checksum_algorithm:
    description: Algorithm of O(checksum).
    type: str
    default: sha256
    choices: [sha256, sha512]
  checksum_url:
    description:
      - URL of a C(SHA256SUMS)-style file. The line for O(checksum_name) gives the checksum.
      - Ignored when O(checksum) is set.
    type: str
  checksum_name:
    description: Name to look up in O(checksum_url). Defaults to the basename of O(url).
    type: str
extends_documentation_fragment:
  - archmox.platform.archmox
author: archmox (@archmox)
"""

EXAMPLES = r"""
- name: Ubuntu cloud image, downloaded once
  archmox.platform.archmox_volume:
    storage: local
    content: import
    filename: noble.img
    url: https://cloud-images.ubuntu.com/noble/current/noble-server-cloudimg-amd64.img
    checksum_url: https://cloud-images.ubuntu.com/noble/current/SHA256SUMS

- name: Debian LXC template
  archmox.platform.archmox_volume:
    storage: local
    content: vztmpl
    filename: debian-13-default_amd64.tar.xz
    url: https://images.linuxcontainers.org/images/debian/trixie/amd64/default/20261101_05:24/rootfs.tar.xz
"""

RETURN = r"""
volid: {description: Volume id, returned: when present, type: str}
"""

import re

from ansible.module_utils.basic import AnsibleModule
from ansible.module_utils.urls import fetch_url
from ansible_collections.archmox.platform.plugins.module_utils.archmox import ARGSPEC, ArchmoxError, q, run


def find(client, node, storage, content, filename):
    vols = client.get("/nodes/%s/storage/%s/content?content=%s" % (q(node), q(storage), content)) or []
    for v in vols:
        volid = v.get("volid", "")
        if volid.endswith("/" + filename) or volid.split(":", 1)[-1] == filename:
            return v
    return None


def lookup_checksum(module, url, name):
    resp, info = fetch_url(module, url, timeout=60)
    if resp is None or info.get("status", 0) >= 400:
        raise ArchmoxError(0, "checksum_url", "cannot fetch %s: %s" % (url, info.get("msg")))
    text = resp.read().decode("utf-8", "replace")
    for line in text.splitlines():
        m = re.match(r"^([0-9a-fA-F]{32,128})\s+\*?(\S+)\s*$", line.strip())
        if m and m.group(2) == name:
            return m.group(1).lower()
    raise ArchmoxError(0, "checksum_url", "%s has no entry for %s" % (url, name))


def work(module, client):
    p = module.params
    node = p["node"] or client.local_node()
    base = "/nodes/%s/storage/%s" % (q(node), q(p["storage"]))
    try:
        existing = find(client, node, p["storage"], p["content"], p["filename"])
    except ArchmoxError as e:
        # A volume on a storage that no longer exists is absent.
        if p["state"] == "absent" and e.status == 404:
            module.exit_json(changed=False)
        raise
    if p["state"] == "absent":
        if existing and not module.check_mode:
            client.call("DELETE", "%s/content/%s" % (base, q(existing["volid"])))
        module.exit_json(changed=bool(existing),
                         diff={"before": "%s\n" % existing["volid"] if existing else "", "after": ""})
    if existing:
        module.exit_json(changed=False, volid=existing["volid"])
    if not p["url"] and not p["src"]:
        raise ArchmoxError(400, "bad_request", "volume %s is missing: give url or src to create it" % p["filename"])
    volid = "%s:%s/%s" % (p["storage"], p["content"], p["filename"])
    if module.check_mode:
        module.exit_json(changed=True, volid=volid, diff={"before": "", "after": "create %s\n" % volid})
    checksum = p["checksum"]
    if p["url"]:
        if not checksum and p["checksum_url"]:
            name = p["checksum_name"] or p["url"].rstrip("/").split("/")[-1]
            checksum = lookup_checksum(module, p["checksum_url"], name)
        body = dict(url=p["url"], filename=p["filename"], content=p["content"])
        if checksum:
            body.update(checksum=checksum, checksum_algorithm=p["checksum_algorithm"])
        client.call("POST", "%s/download-url" % base, body)
    else:
        fields = dict(content=p["content"])
        if checksum:
            fields.update(checksum=checksum, checksum_algorithm=p["checksum_algorithm"])
        status, res = client.upload("%s/upload" % base, fields, p["src"])
        if status == 202 and isinstance(res, dict) and res.get("upid"):
            client.wait_task(res["upid"])
    module.exit_json(changed=True, volid=volid, diff={"before": "", "after": "create %s\n" % volid})


def main():
    spec = dict(
        node=dict(type="str"), storage=dict(type="str", required=True),
        content=dict(type="str", required=True, choices=["iso", "vztmpl", "import", "snippets"]),
        filename=dict(type="str", required=True),
        state=dict(type="str", default="present", choices=["present", "absent"]),
        url=dict(type="str"), src=dict(type="path"),
        checksum=dict(type="str"),
        checksum_algorithm=dict(type="str", default="sha256", choices=["sha256", "sha512"]),
        checksum_url=dict(type="str"), checksum_name=dict(type="str"),
    )
    spec.update(ARGSPEC)
    module = AnsibleModule(argument_spec=spec, supports_check_mode=True,
                           mutually_exclusive=[("url", "src")])
    run(module, lambda client: work(module, client))


if __name__ == "__main__":
    main()
