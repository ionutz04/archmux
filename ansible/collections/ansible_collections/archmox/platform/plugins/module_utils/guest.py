# -*- coding: utf-8 -*-
# SPDX-License-Identifier: AGPL-3.0-or-later
# Copyright (C) archmox contributors
"""Shared lifecycle logic of archmox_vm (qemu) and archmox_ct (lxc)."""
from __future__ import absolute_import, division, print_function

__metaclass__ = type

from ansible_collections.archmox.platform.plugins.module_utils.archmox import (
    ArchmoxError, apply_diff, drop_none, q,
)

KINDS = {
    "qemu": dict(apply_key="vms", kind="vm", name_field="name"),
    "lxc": dict(apply_key="cts", kind="ct", name_field="hostname"),
}


class Guest(object):
    def __init__(self, module, client, gtype):
        self.m = module
        self.c = client
        self.t = gtype
        self.k = KINDS[gtype]
        self.p = module.params
        self.node = self.p.get("node") or client.local_node()
        self.vmid = self.p.get("vmid")
        self.changed = False
        self.diff = {"before": "", "after": ""}
        self.notes = []

    # -- lookups ---------------------------------------------------------
    def path(self, suffix=""):
        return "/nodes/%s/%s/%s%s" % (q(self.node), self.t, self.vmid, suffix)

    def find_vmid_by_name(self, name):
        rtype = "qemu" if self.t == "qemu" else "lxc"
        for r in self.c.get("/cluster/resources?type=%s" % rtype) or []:
            if r.get("name") == name and r.get("node") == self.node:
                return r.get("vmid")
        return None

    def current_config(self):
        return self.c.get_or_none(self.path("/config"))

    def status(self):
        s = self.c.get_or_none(self.path("/status/current"))
        return (s or {}).get("status", "unknown"), (s or {})

    def pending(self):
        return self.c.get_or_none(self.path("/pending")) or []

    # -- actions ---------------------------------------------------------
    def power(self, action, body=None):
        if self.m.check_mode:
            return
        self.c.call("POST", self.path("/status/" + action), body or {})

    def desired_config(self):
        cfg = dict(self.p.get("config") or {})
        nf = self.k["name_field"]
        if self.p.get("name") and nf not in cfg:
            cfg[nf] = self.p["name"]
        if self.vmid:
            cfg["vmid"] = int(self.vmid)
        cfg["node"] = self.node
        return cfg

    def create(self, cfg):
        """POST create (needed for import_from / ostemplate / start)."""
        body = dict(cfg)
        body["managed_by"] = self.p.get("owner") or "ansible"
        body["vmid"] = int(self.vmid) if self.vmid else 0
        if self.t == "qemu":
            if self.p.get("import_from"):
                body["import_from"] = self.p["import_from"]
        else:
            body["ostemplate"] = self.ostemplate()
            for k in ("password", "ssh_public_keys"):
                if self.p.get(k):
                    body[k] = self.p[k]
        if self.p["state"] == "started":
            body["start"] = True
        self.diff["after"] = "create %s/%s\n" % (self.k["kind"], self.vmid or "<next free>")
        self.changed = True
        if self.m.check_mode:
            return
        __, res = self.c.request("POST", "/nodes/%s/%s" % (q(self.node), self.t), body)
        if res and res.get("upid"):
            self.c.wait_task(res["upid"])
        if not self.vmid:
            # resolve the allocated id by name for the result
            nm = cfg.get(self.k["name_field"])
            self.vmid = self.find_vmid_by_name(nm) if nm else None

    def ostemplate(self):
        """Template of a container to create: the ostemplate option or config.ostemplate."""
        return self.p.get("ostemplate") or (self.p.get("config") or {}).get("ostemplate")

    def reconcile(self, cfg):
        """Existing guest: server-side diff through /apply. Returns the ApplyChange or None."""
        cfg = dict(cfg)
        cfg.pop("ostemplate", None)  # create only; the server ignores it for existing containers
        owner = self.p.get("owner") or "ansible"
        res = self.c.apply({self.k["apply_key"]: [cfg]}, self.m.check_mode, owner=owner)
        changes = [c for c in res.get("changes", []) if c.get("kind") == self.k["kind"]]
        real = [c for c in changes if c.get("action") != "noop"]
        if real:
            self.changed = True
            d = apply_diff(real)
            self.diff = d
            if any(c.get("pending") for c in real):
                self.notes.append("some changes are pending until the guest is restarted")
        return real

    def remove(self):
        status = self.status()[0]
        if status in ("running", "paused"):
            self.diff["before"] = "running\n"
            if not self.m.check_mode:
                if self.p.get("force") is False:
                    raise ArchmoxError(409, "conflict", "guest %s is running; set force: true or stop it first" % self.vmid)
                self.power("stop")
        qs = "?purge=%s" % ("true" if self.p.get("purge") else "false")
        if self.t == "qemu":
            qs += "&destroy_unreferenced_disks=%s" % ("true" if self.p.get("destroy_disks", True) else "false")
        self.diff["after"] = "delete %s/%s\n" % (self.k["kind"], self.vmid)
        self.changed = True
        if not self.m.check_mode:
            self.c.call("DELETE", self.path(qs))

    def restart_for_pending(self):
        """Full stop + start (a guest-internal reboot does not apply new hardware config)."""
        self.diff["after"] += "restart %s/%s\n" % (self.k["kind"], self.vmid)
        self.changed = True
        if self.m.check_mode:
            return
        self.power("shutdown", {"timeout": 120, "force_stop": True})
        self.power("start")

    # -- state machine ---------------------------------------------------
    def run(self):
        state = self.p["state"]
        name = self.p.get("name") or (self.p.get("config") or {}).get(self.k["name_field"])
        if not self.vmid and name:
            self.vmid = self.find_vmid_by_name(name)
        if not self.vmid and state == "absent":
            return self.exit()
        if not self.vmid and state != "present" and state != "started":
            raise ArchmoxError(404, "not_found", "no %s named %r on node %s" % (self.k["kind"], name, self.node))

        cfg = self.desired_config()
        existing = self.current_config() if self.vmid else None

        if state == "absent":
            if existing is not None:
                self.remove()
            return self.exit()

        if existing is None:
            if state in ("stopped", "restarted"):
                raise ArchmoxError(404, "not_found", "%s %s does not exist" % (self.k["kind"], self.vmid))
            if self.t == "lxc" and not self.ostemplate():
                raise ArchmoxError(400, "bad_request", "ostemplate is required to create a container")
            self.create(cfg)
            return self.exit()

        # existing guest: reconcile the config, then the power state
        if len([k for k in cfg if k != "ostemplate"]) > 2:  # more than vmid+node
            self.reconcile(cfg)
        status, st = self.status()
        pend = self.pending() if status in ("running", "paused") else []
        needs_restart = bool(pend) or bool(st.get("needs_restart"))
        if state == "started":
            if status != "running":
                self.diff["after"] += "start %s/%s\n" % (self.k["kind"], self.vmid)
                self.changed = True
                self.power("start")
            elif needs_restart and self.p.get("restart_if_pending"):
                self.restart_for_pending()
        elif state == "stopped":
            if status in ("running", "paused"):
                self.diff["after"] += "stop %s/%s\n" % (self.k["kind"], self.vmid)
                self.changed = True
                self.power("shutdown", {"timeout": 120, "force_stop": True})
        elif state == "restarted":
            if status in ("running", "paused"):
                if self.p.get("force_restart") or needs_restart:
                    self.restart_for_pending()
            else:
                self.diff["after"] += "start %s/%s\n" % (self.k["kind"], self.vmid)
                self.changed = True
                self.power("start")
        return self.exit(needs_restart=needs_restart)

    def exit(self, needs_restart=False):
        result = dict(changed=self.changed, vmid=self.vmid, node=self.node, notes=self.notes,
                      needs_restart=needs_restart)
        if self.vmid and not self.m.check_mode:
            cfg = self.current_config()
            if cfg is not None:
                result["config"] = cfg
                result["status"] = self.status()[0]
        if self.m._diff:
            result["diff"] = self.diff
        self.m.exit_json(**result)


COMMON_SPEC = dict(
    node=dict(type="str"),
    vmid=dict(type="int"),
    state=dict(type="str", default="present", choices=["present", "absent", "started", "stopped", "restarted"]),
    config=dict(type="dict"),
    owner=dict(type="str", default="ansible"),
    restart_if_pending=dict(type="bool", default=False),
    force_restart=dict(type="bool", default=False),
    purge=dict(type="bool", default=False),
    force=dict(type="bool", default=True),
)

__all__ = ["Guest", "COMMON_SPEC", "drop_none"]
