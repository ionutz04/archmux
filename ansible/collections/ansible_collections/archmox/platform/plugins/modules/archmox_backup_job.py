#!/usr/bin/python
# -*- coding: utf-8 -*-
# SPDX-License-Identifier: AGPL-3.0-or-later
# Copyright (C) archmox contributors
from __future__ import absolute_import, division, print_function

__metaclass__ = type

DOCUMENTATION = r"""
module: archmox_backup_job
short_description: Define or remove scheduled archmox backup jobs
description:
  - Reconciles one backup job through C(POST /apply) (kind C(backup_job); idempotent, check mode = dry run).
  - archmoxd schedules the job itself (systemd calendar syntax); every node backs up its own guests.
  - Removing a job (O(state=absent)) keeps the archives it wrote.
  - O(run_now=true) starts the job once on the answering node after the job is in place (not in check mode).
options:
  id:
    description: Job id (letters, digits, C(_ . -); starts with a letter).
    type: str
    required: true
  state:
    description: V(present) creates or updates, V(absent) removes the job.
    type: str
    default: present
    choices: [present, absent]
  schedule:
    description: systemd calendar event, e.g. V(daily), V(Mon..Fri 02:00), V(*-*-* 03:30). Required when creating.
    type: str
  storage:
    description: Backup storage (content C(backup)). Required when creating.
    type: str
  enabled:
    description: Whether the scheduler runs the job.
    type: bool
  node:
    description: Run only on this node (default every node, each for its own guests).
    type: str
  all:
    description: Back up all guests (minus O(exclude)). Mutually exclusive with O(vmids).
    type: bool
  vmids:
    description: Guests to back up.
    type: list
    elements: int
  exclude:
    description: Guests to skip with O(all).
    type: list
    elements: int
  mode:
    description: V(snapshot) (live, no downtime), V(suspend) or V(stop).
    type: str
    choices: [snapshot, suspend, stop]
  compress:
    description: Archive compression.
    type: str
    choices: [zstd, gzip, lzo, none]
  retention:
    description: Keep options applied after each run (keep_last, keep_hourly, keep_daily, keep_weekly, keep_monthly, keep_yearly).
    type: dict
  notes_template:
    description: Archive notes; C({{guestname}}), C({{vmid}}), C({{node}}) are expanded.
    type: str
  protected:
    description: Protect the archives the job writes from prune and delete.
    type: bool
  repeat_missed:
    description: Run once after archmoxd was down over a scheduled time.
    type: bool
  run_now:
    description: Start the job once now (on the answering node) and wait for it.
    type: bool
    default: false
  owner:
    description: Value of C(managed_by).
    type: str
    default: ansible
extends_documentation_fragment:
  - archmox.platform.archmox
author: archmox (@archmox)
"""

EXAMPLES = r"""
- name: Nightly live backup of every guest, keep a week of dailies and a month of weeklies
  archmox.platform.archmox_backup_job:
    id: nightly
    schedule: "*-*-* 02:30"
    storage: local
    all: true
    exclude: [100]
    mode: snapshot
    retention: {keep_daily: 7, keep_weekly: 4}
    notes_template: "{{ '{{guestname}}' }} nightly"

- name: Remove a job (archives are kept)
  archmox.platform.archmox_backup_job:
    id: old-job
    state: absent
"""

RETURN = r"""
changes: {description: ApplyChange list from the server, returned: state=present, type: list, elements: dict}
upid: {description: task of the run when O(run_now=true), returned: when run, type: str}
"""

from ansible.module_utils.basic import AnsibleModule
from ansible_collections.archmox.platform.plugins.module_utils.archmox import (
    ARGSPEC, apply_diff, drop_none, q, run,
)

FIELDS = ["schedule", "storage", "enabled", "node", "all", "vmids", "exclude", "mode", "compress",
          "retention", "notes_template", "protected", "repeat_missed"]
KEEP = ("keep_last", "keep_hourly", "keep_daily", "keep_weekly", "keep_monthly", "keep_yearly")


def work(module, client):
    p = module.params
    jid = p["id"]
    if p["state"] == "absent":
        exists = client.get_or_none("/cluster/backup/%s" % q(jid)) is not None
        if exists and not module.check_mode:
            client.call("DELETE", "/cluster/backup/%s" % q(jid))
        diff = {"before": "backup_job/%s\n" % jid if exists else "", "after": ""}
        module.exit_json(changed=exists, diff=diff)
    if p["retention"] is not None:
        bad = [k for k in p["retention"] if k not in KEEP]
        if bad:
            module.fail_json(msg="unknown retention option(s): %s (valid: %s)" % (", ".join(sorted(bad)), ", ".join(KEEP)))
    if p["all"] and p["vmids"]:
        module.fail_json(msg="all and vmids are mutually exclusive")
    obj = drop_none(dict((k, p[k]) for k in FIELDS))
    obj["id"] = jid
    if client.get_or_none("/cluster/backup/%s" % q(jid)) is None:
        missing = [k for k in ("schedule", "storage") if not obj.get(k)]
        if missing:
            module.fail_json(msg="creating backup job %s needs %s" % (jid, " and ".join(missing)))
        obj.setdefault("enabled", True)
    res = client.apply({"backup_jobs": [obj]}, module.check_mode, owner=p["owner"])
    changes = [c for c in res.get("changes", []) if c.get("kind") == "backup_job"]
    real = [c for c in changes if c.get("action") != "noop"]
    out = dict(changed=bool(real), changes=changes, diff=apply_diff(real))
    if p["run_now"] and not module.check_mode:
        _, ref = client.call("POST", "/cluster/backup/%s/run" % q(jid))  # waits for the task
        out.update(changed=True, upid=(ref or {}).get("upid"))
    elif p["run_now"]:
        out["changed"] = True
    module.exit_json(**out)


def main():
    spec = dict(
        id=dict(type="str", required=True),
        state=dict(type="str", default="present", choices=["present", "absent"]),
        schedule=dict(type="str"), storage=dict(type="str"), enabled=dict(type="bool"), node=dict(type="str"),
        all=dict(type="bool"), vmids=dict(type="list", elements="int"), exclude=dict(type="list", elements="int"),
        mode=dict(type="str", choices=["snapshot", "suspend", "stop"]),
        compress=dict(type="str", choices=["zstd", "gzip", "lzo", "none"]),
        retention=dict(type="dict"), notes_template=dict(type="str"), protected=dict(type="bool"),
        repeat_missed=dict(type="bool"), run_now=dict(type="bool", default=False),
        owner=dict(type="str", default="ansible"),
    )
    spec.update(ARGSPEC)
    module = AnsibleModule(argument_spec=spec, supports_check_mode=True)
    run(module, lambda client: work(module, client))


if __name__ == "__main__":
    main()
