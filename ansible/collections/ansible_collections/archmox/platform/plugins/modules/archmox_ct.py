#!/usr/bin/python
# -*- coding: utf-8 -*-
# SPDX-License-Identifier: AGPL-3.0-or-later
# Copyright (C) archmox contributors
from __future__ import absolute_import, division, print_function

__metaclass__ = type

DOCUMENTATION = r"""
module: archmox_ct
short_description: Create, reconfigure, start, stop and delete archmox LXC containers
description:
  - Idempotent lifecycle of one container, same model as M(archmox.platform.archmox_vm). An existing container
    is reconciled through C(POST /apply); a missing one is created from O(ostemplate).
  - Containers are unprivileged by default. VMIDs are shared with VMs.
options:
  node:
    description: Node name. Defaults to the node the API belongs to.
    type: str
  vmid:
    description: Container id. Omit to match by hostname or allocate the next free id.
    type: int
  name:
    description: Container hostname; shortcut for C(config.hostname).
    type: str
  state:
    description: See M(archmox.platform.archmox_vm).
    type: str
    default: present
    choices: [present, absent, started, stopped, restarted]
  config:
    description:
      - CTConfig fields (JSON names of the API), for example C(hostname), C(cores), C(memory), C(swap), C(rootfs), C(nets), C(features), C(onboot).
      - C(rootfs.volume) C("<storage>:<GiB>") allocates the root filesystem.
    type: dict
  ostemplate:
    description:
      - Template volid, for example C(local:vztmpl/debian-13-default_amd64.tar.xz). Required to create.
      - C(config.ostemplate) (the CTConfig field) is accepted too. Ignored for an existing container.
    type: str
  password:
    description: Root password. Only applied at creation.
    type: str
  ssh_public_keys:
    description: Newline separated public keys for root. Only applied at creation.
    type: str
  owner:
    description: Value of C(managed_by) written to the container.
    type: str
    default: ansible
  restart_if_pending:
    description: With O(state=started), do a full restart when the container has pending changes.
    type: bool
    default: false
  force_restart:
    description: With O(state=restarted), restart even without pending changes.
    type: bool
    default: false
  purge:
    description: With O(state=absent), also remove from ACLs and backup jobs.
    type: bool
    default: false
  force:
    description: With O(state=absent), stop a running container first.
    type: bool
    default: true
extends_documentation_fragment:
  - archmox.platform.archmox
author: archmox (@archmox)
"""

EXAMPLES = r"""
- name: Debian container on the default network
  archmox.platform.archmox_ct:
    vmid: 301
    state: started
    ostemplate: "local:vztmpl/debian-13-default_amd64.tar.xz"
    ssh_public_keys: "{{ lookup('file', '~/.ssh/id_ed25519.pub') }}"
    config:
      hostname: ct01
      cores: 2
      memory: 1024
      swap: 512
      rootfs: {volume: "local:8"}
      nets:
        net0: {name: eth0, network: default, ip: dhcp}
      features: {nesting: true}
      onboot: true
"""

RETURN = r"""
vmid: {description: The container id, returned: always, type: int}
node: {description: Node name, returned: always, type: str}
config: {description: Current CTConfig, returned: when not in check mode and it exists, type: dict}
status: {description: running or stopped, returned: when not in check mode and it exists, type: str}
needs_restart: {description: Pending changes, returned: always, type: bool}
notes: {description: Human readable remarks, returned: always, type: list, elements: str}
"""

from ansible.module_utils.basic import AnsibleModule
from ansible_collections.archmox.platform.plugins.module_utils.archmox import ARGSPEC, run
from ansible_collections.archmox.platform.plugins.module_utils.guest import COMMON_SPEC, Guest


def main():
    spec = dict(COMMON_SPEC)
    spec.update(name=dict(type="str"), ostemplate=dict(type="str"),
                password=dict(type="str", no_log=True), ssh_public_keys=dict(type="str", no_log=False))
    spec.update(ARGSPEC)
    module = AnsibleModule(argument_spec=spec, supports_check_mode=True)
    run(module, lambda client: Guest(module, client, "lxc").run())


if __name__ == "__main__":
    main()
