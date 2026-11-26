#!/usr/bin/python
# -*- coding: utf-8 -*-
# SPDX-License-Identifier: AGPL-3.0-or-later
# Copyright (C) archmox contributors
from __future__ import absolute_import, division, print_function

__metaclass__ = type

DOCUMENTATION = r"""
module: archmox_vm
short_description: Create, reconfigure, start, stop and delete archmox VMs (QEMU/libvirt)
description:
  - Idempotent lifecycle of one VM. An existing VM is reconciled through C(POST /apply) (the server diffs, so a
    second run reports no change and check mode shows the planned change). A missing VM is created with
    C(POST /nodes/{node}/qemu) so that O(import_from) and start-after-create work.
  - The VM is found by O(vmid), or by O(name) (or C(config.name)) on O(node). Pin O(vmid) for stable ids.
  - Changes that cannot be hot-plugged become I(pending) (see RV(needs_restart)). Use O(state=restarted)
    with O(restart_if_pending=true), or a handler, to apply them.
options:
  node:
    description: Node name. Defaults to the node the API belongs to.
    type: str
  vmid:
    description: VM id (100 to 999999999, shared with containers). Omit to match by name or allocate the next free id.
    type: int
  name:
    description: VM name; shortcut for C(config.name).
    type: str
  state:
    description:
      - V(present) creates or reconciles without touching the power state.
      - V(started) is V(present) and running. V(stopped) shuts down (hard stop after 120 s).
      - V(restarted) does a full stop and start, only if pending changes exist unless O(force_restart=true).
      - V(absent) stops (when running) and deletes the VM.
    type: str
    default: present
    choices: [present, absent, started, stopped, restarted]
  config:
    description:
      - VMConfig fields (JSON names of the API), for example C(cpu), C(memory), C(disks), C(nets), C(cloudinit), C(boot), C(tags).
      - A disk volume C("<storage>:<GiB>") allocates a new disk when the slot is new.
    type: dict
  import_from:
    description: Volid or absolute path of a cloud image imported as the first disk. Only used when the VM is created.
    type: str
  owner:
    description: Value of C(managed_by) written to the VM.
    type: str
    default: ansible
  restart_if_pending:
    description: With O(state=started), do a full restart when the VM has pending changes.
    type: bool
    default: false
  force_restart:
    description: With O(state=restarted), restart even without pending changes.
    type: bool
    default: false
  purge:
    description: With O(state=absent), also remove the VM from ACLs, backup jobs and firewall.
    type: bool
    default: false
  destroy_disks:
    description: With O(state=absent), delete disks that nothing else references.
    type: bool
    default: true
  force:
    description: With O(state=absent), stop a running VM first. If false, a running VM is an error.
    type: bool
    default: true
extends_documentation_fragment:
  - archmox.platform.archmox
author: archmox (@archmox)
"""

EXAMPLES = r"""
- name: A VM from a cloud image with cloud-init on the default NAT network
  archmox.platform.archmox_vm:
    vmid: 201
    state: started
    import_from: "local:import/noble.img"
    config:
      name: app01
      cpu: {cores: 2, type: host}
      memory: {size: 2048}
      disks:
        virtio0: {volume: "local:0", discard: true}
      nets:
        net0: {model: virtio, network: default}
      agent: {enabled: true}
      cloudinit:
        user: ubuntu
        sshkeys: ["ssh-ed25519 AAAA... me@laptop"]
        ipconfig: {net0: {ip: dhcp}}

- name: Give it more memory and restart if the change is pending
  archmox.platform.archmox_vm:
    vmid: 201
    state: started
    restart_if_pending: true
    config:
      memory: {size: 4096}

- name: Remove it
  archmox.platform.archmox_vm:
    vmid: 201
    state: absent
    purge: true
"""

RETURN = r"""
vmid: {description: The VM id (allocated when not given), returned: always, type: int}
node: {description: Node name, returned: always, type: str}
config: {description: Current VMConfig, returned: when not in check mode and the VM exists, type: dict}
status: {description: "running, stopped, paused or unknown", returned: when not in check mode and the VM exists, type: str}
needs_restart: {description: Pending changes or a replaced QEMU binary, returned: always, type: bool}
notes: {description: Human readable remarks, returned: always, type: list, elements: str}
"""

from ansible.module_utils.basic import AnsibleModule
from ansible_collections.archmox.platform.plugins.module_utils.archmox import ARGSPEC, run
from ansible_collections.archmox.platform.plugins.module_utils.guest import COMMON_SPEC, Guest


def main():
    spec = dict(COMMON_SPEC)
    spec.update(name=dict(type="str"), import_from=dict(type="str"),
                destroy_disks=dict(type="bool", default=True))
    spec.update(ARGSPEC)
    module = AnsibleModule(argument_spec=spec, supports_check_mode=True)
    run(module, lambda client: Guest(module, client, "qemu").run())


if __name__ == "__main__":
    main()
