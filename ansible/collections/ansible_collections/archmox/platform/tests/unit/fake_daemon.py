# -*- coding: utf-8 -*-
# SPDX-License-Identifier: AGPL-3.0-or-later
# Copyright (C) archmox contributors
"""An in-memory archmoxd for module tests.

It speaks the real wire protocol (HTTP/1.1 over a unix socket, /api/v1,
problem+json errors, 202 {upid} tasks) and implements just enough of the API
for the collection's modules, with the documented /apply semantics: fields
omitted from a desired object are left alone, ``dry_run`` has no side effects.
"""
from __future__ import absolute_import, division, print_function

import json
import os
import re
import socketserver
import threading
from http.server import BaseHTTPRequestHandler
from urllib.parse import parse_qs, unquote, urlparse

NODE = "n1"
UPID = "UPID:n1:00000001:00000001:task:1:root@pam:"
NET_UPID = "UPID:n1:00000002:00000002:netapply:network:root@pam:"


def _eq(a, b):
    if a in (None, "", [], {}, False, 0) and b in (None, "", [], {}, False, 0):
        return True
    if isinstance(a, list) and isinstance(b, list):
        return sorted(map(str, a)) == sorted(map(str, b))
    return str(a) == str(b) if not isinstance(a, (dict, list)) else a == b


def _diff(desired, current, prefix=""):
    out = {}
    for k, v in desired.items():
        cur = (current or {}).get(k)
        path = prefix + k
        if isinstance(v, dict):
            out.update(_diff(v, cur if isinstance(cur, dict) else {}, path + "."))
        elif not _eq(v, cur):
            out[path] = "%s => %s" % (cur, v)
    return out


def _merge(dst, src):
    for k, v in src.items():
        if isinstance(v, dict) and isinstance(dst.get(k), dict):
            _merge(dst[k], v)
        else:
            dst[k] = json.loads(json.dumps(v))


class State(object):
    def __init__(self):
        self.lock = threading.Lock()
        self.calls = []          # (method, path) log, for assertions
        self.storages = {}
        self.backup_jobs = {}
        self.networks = {}
        self.users = {}
        self.groups = {}
        self.roles = {}
        self.acl = []
        self.tokens = {}
        self.vms = {}            # vmid -> config
        self.cts = {}
        self.status = {}         # vmid -> running|stopped
        self.pending = {}        # vmid -> [keys]
        self.volumes = []        # volid strings
        self.members = [{"node": NODE, "id": "id-n1", "role": "voter", "leader": True, "online": True}]
        self.pending_nodes = []  # PendingNode dicts
        self.candidates = []     # adopt candidates
        self.adopt_requests = []  # POST /adopt bodies
        self.released = []       # POST /adopt/release bodies that matched
        self.next_vmid = 100
        self.net_pending = False
        self.task_status = "ok"  # set to "error" to make tasks fail
        self.net_apply = None    # apply_id awaiting confirmation
        self.net_confirmed = 0


class Handler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.0"
    state = None

    def log_message(self, *a):  # quiet
        pass

    def address_string(self):
        return "unix"

    # -- plumbing ------------------------------------------------------
    def _reply(self, status, payload=None):
        body = b"" if payload is None else json.dumps(payload).encode()
        self.send_response(status)
        if status >= 400:
            self.send_header("Content-Type", "application/problem+json")
        else:
            self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def _err(self, status, code, detail, fields=None):
        self._reply(status, {"status": status, "code": code, "detail": detail, "fields": fields or {}})

    def _body(self):
        n = int(self.headers.get("Content-Length") or 0)
        raw = self.rfile.read(n) if n else b""
        if raw and "json" in (self.headers.get("Content-Type") or ""):
            return json.loads(raw.decode())
        return {"_raw": raw} if raw else {}

    def _dispatch(self, method):
        u = urlparse(self.path)
        assert u.path.startswith("/api/v1"), u.path
        path = unquote(u.path[len("/api/v1"):])
        q = dict((k, v[0]) for k, v in parse_qs(u.query).items())
        body = self._body()
        st = self.state
        with st.lock:
            st.calls.append((method, path + ("?" + u.query if u.query else "")))
            for m, rx, fn in ROUTES:
                mo = re.match("^" + rx + "$", path)
                if m == method and mo:
                    try:
                        res = fn(st, mo, q, body)
                    except ApiError as e:
                        return self._err(e.status, e.code, e.detail)
                    if isinstance(res, tuple):
                        return self._reply(*res)
                    return self._reply(200, res)
        self._err(404, "not_found", "no route %s %s" % (method, path))

    def do_GET(self):
        self._dispatch("GET")

    def do_POST(self):
        self._dispatch("POST")

    def do_PUT(self):
        self._dispatch("PUT")

    def do_DELETE(self):
        self._dispatch("DELETE")


class ApiError(Exception):
    def __init__(self, status, code, detail):
        self.status, self.code, self.detail = status, code, detail


def nf(what):
    return ApiError(404, "not_found", "%s not found" % what)


ROUTES = []


def route(method, rx):
    def deco(fn):
        ROUTES.append((method, rx, fn))
        return fn
    return deco


TASK = (202, {"upid": UPID})


@route("GET", "/version")
def _version(st, m, q, b):
    return {"version": "0.1.0", "api": "v1"}


@route("GET", "/nodes")
def _nodes(st, m, q, b):
    return [{"node": NODE, "local": True, "status": "online"}]


@route("GET", r"/nodes/[^/]+/tasks/.+/status")
def _task_status(st, m, q, b):
    if "netapply" in m.group(0):
        # Like archmoxd: the netapply task runs until the apply is confirmed.
        done = st.net_apply is None
        return {"upid": NET_UPID, "status": "ok" if done else "running", "exitstatus": "OK" if done else ""}
    s = st.task_status
    return {"upid": UPID, "status": s, "exitstatus": "OK" if s == "ok" else "boom"}


@route("GET", "/cluster/resources")
def _resources(st, m, q, b):
    out = []
    src = {"qemu": st.vms, "lxc": st.cts}
    for typ, d in src.items():
        if q.get("type") in (None, typ):
            for vmid, c in d.items():
                out.append({"id": "%s/%s" % (typ, vmid), "type": typ, "node": NODE, "vmid": vmid,
                            "name": c.get("name") or c.get("hostname"), "status": st.status.get(vmid, "stopped")})
    return out


@route("GET", "/cluster/nodes")
def _members(st, m, q, b):
    return st.members


@route("GET", "/cluster/status")
def _cstatus(st, m, q, b):
    return {"mode": "single" if len(st.members) == 1 else "cluster", "nodes": st.members}


@route("GET", "/cluster/pending")
def _pending(st, m, q, b):
    if q.get("all"):
        return st.pending_nodes
    return [p for p in st.pending_nodes if p["state"] != "rejected"]


@route("POST", "/cluster/discovery/scan")
def _scan(st, m, q, b):
    return st.pending_nodes


@route("POST", "/cluster/pending/([^/]+)/accept")
def _accept(st, m, q, b):
    for p in st.pending_nodes:
        if p["id"] == m.group(1):
            st.pending_nodes.remove(p)
            st.members.append({"node": p["node"], "id": p["id"], "role": b.get("role", "auto"), "online": True})
            return TASK
    raise nf("pending node")


@route("POST", "/cluster/pending/([^/]+)/reject")
def _reject(st, m, q, b):
    for p in st.pending_nodes:
        if p["id"] == m.group(1):
            p["state"] = "rejected"
            return (204,)
    raise nf("pending node")


@route("DELETE", "/cluster/pending/([^/]+)/reject")
def _unreject(st, m, q, b):
    for p in st.pending_nodes:
        if p["id"] == m.group(1):
            p["state"] = "pending"
            return (204,)
    raise nf("pending node")


@route("DELETE", "/cluster/nodes/([^/]+)")
def _rmnode(st, m, q, b):
    st.members = [x for x in st.members if x["node"] != m.group(1)]
    return TASK


# ---- apply -----------------------------------------------------------
KEYS = {"storages": ("storage", "storage"), "users": ("userid", "user"), "groups": ("groupid", "group"),
        "roles": ("roleid", "role"), "vms": ("vmid", "vm"), "cts": ("vmid", "ct"),
        "networks": ("id", "network"), "backup_jobs": ("id", "backup_job")}


def _store_for(st, listname):
    return {"storages": st.storages, "users": st.users, "groups": st.groups, "roles": st.roles,
            "vms": st.vms, "cts": st.cts, "networks": st.networks, "backup_jobs": st.backup_jobs}[listname]


@route("GET", "/cluster/backup/([^/]+)")
def _get_job(st, m, q, b):
    if m.group(1) not in st.backup_jobs:
        raise nf("backup job")
    return st.backup_jobs[m.group(1)]


@route("DELETE", "/cluster/backup/([^/]+)")
def _del_job(st, m, q, b):
    st.backup_jobs.pop(m.group(1), None)
    return (204,)


@route("POST", "/cluster/backup/([^/]+)/run")
def _run_job(st, m, q, b):
    if m.group(1) not in st.backup_jobs:
        raise nf("backup job")
    return TASK


@route("POST", "/apply")
def _apply(st, m, q, b):
    changes = []
    dry = bool(b.get("dry_run"))
    owner = b.get("owner", "config")
    for listname, (idk, kind) in KEYS.items():
        store = _store_for(st, listname)
        for obj in b.get(listname, []):
            key = obj[idk]
            if listname == "networks":
                key = (obj.get("node", NODE), obj["id"])
            cur = store.get(key)
            if cur is None:
                changes.append({"kind": kind, "id": str(key), "action": "create",
                                "fields": dict((k, "=> %s" % v) for k, v in obj.items() if k != "password")})
                if not dry:
                    new = json.loads(json.dumps(obj))
                    new["managed_by"] = owner
                    store[key] = new
                    if listname in ("vms", "cts"):
                        st.status[key] = "stopped"
                    if listname == "networks" and obj.get("type") != "libvirt":
                        st.net_pending = True
            else:
                f = _diff(dict((k, v) for k, v in obj.items() if k != "password"), cur)
                if f:
                    pend = listname in ("vms", "cts") and st.status.get(key) == "running" and any(
                        k.startswith(("memory", "cpu", "cores")) for k in f)
                    changes.append({"kind": kind, "id": str(key), "action": "update", "fields": f, "pending": pend})
                    if not dry:
                        _merge(cur, obj)
                        if pend:
                            st.pending.setdefault(key, []).extend(f.keys())
                        if listname == "networks":
                            st.net_pending = True
                else:
                    changes.append({"kind": kind, "id": str(key), "action": "noop"})
    changed = any(c["action"] != "noop" for c in changes)
    res = {"changed": changed, "changes": changes}
    if changed and not dry:
        res["upid"] = UPID
    return res


# ---- guests ----------------------------------------------------------
def guest_routes(typ, attr, namef):
    base = "/nodes/[^/]+/" + typ

    @route("POST", base)
    def create(st, m, q, b):
        store = getattr(st, attr)
        vmid = b.get("vmid") or st.next_vmid
        if vmid in store:
            raise ApiError(409, "conflict", "vmid exists")
        st.next_vmid = max(st.next_vmid, vmid) + 1
        cfg = dict((k, v) for k, v in b.items() if k not in ("start", "password", "ssh_public_keys"))
        cfg["vmid"] = vmid
        store[vmid] = cfg
        st.status[vmid] = "running" if b.get("start") else "stopped"
        return TASK

    @route("GET", base + r"/(\d+)/config")
    def get_cfg(st, m, q, b):
        c = getattr(st, attr).get(int(m.group(1)))
        if c is None:
            raise nf("guest")
        return c

    @route("GET", base + r"/(\d+)/status/current")
    def get_status(st, m, q, b):
        v = int(m.group(1))
        if v not in getattr(st, attr):
            raise nf("guest")
        return {"vmid": v, "status": st.status.get(v, "stopped"), "needs_restart": bool(st.pending.get(v))}

    @route("GET", base + r"/(\d+)/pending")
    def get_pending(st, m, q, b):
        return [{"key": k} for k in st.pending.get(int(m.group(1)), [])]

    @route("POST", base + r"/(\d+)/status/(\w+)")
    def power(st, m, q, b):
        v, act = int(m.group(1)), m.group(2)
        if v not in getattr(st, attr):
            raise nf("guest")
        if act == "start":
            st.status[v] = "running"
            st.pending.pop(v, None)
        elif act in ("stop", "shutdown"):
            st.status[v] = "stopped"
        return TASK

    @route("DELETE", base + r"/(\d+)")
    def delete(st, m, q, b):
        v = int(m.group(1))
        if st.status.get(v) == "running":
            raise ApiError(409, "conflict", "guest is running")
        getattr(st, attr).pop(v, None)
        return TASK


guest_routes("qemu", "vms", "name")
guest_routes("lxc", "cts", "hostname")


# ---- storage / volumes ----------------------------------------------
@route("GET", "/storage/([^/]+)")
def _get_storage(st, m, q, b):
    if m.group(1) not in st.storages:
        raise nf("storage")
    return st.storages[m.group(1)]


@route("DELETE", "/storage/([^/]+)")
def _del_storage(st, m, q, b):
    st.storages.pop(m.group(1), None)
    return (204,)


@route("GET", "/nodes/[^/]+/storage/([^/]+)/content")
def _content(st, m, q, b):
    if m.group(1) == "nosuchstore":  # like archmoxd for an unknown storage
        raise nf("storage")
    pre = m.group(1) + ":" + q.get("content", "")
    return [{"volid": v, "content": q.get("content")} for v in st.volumes if v.startswith(pre)]


@route("POST", "/nodes/[^/]+/storage/([^/]+)/download-url")
def _download(st, m, q, b):
    st.volumes.append("%s:%s/%s" % (m.group(1), b["content"], b["filename"]))
    st.calls.append(("BODY", json.dumps(b, sort_keys=True)))
    return TASK


@route("DELETE", "/nodes/[^/]+/storage/([^/]+)/content/(.+)")
def _del_vol(st, m, q, b):
    st.volumes.remove(m.group(2))
    return TASK


# ---- network ---------------------------------------------------------
@route("GET", "/nodes/[^/]+/network")
def _nets(st, m, q, b):
    return [dict(v, pending=st.net_pending and v.get("type") != "libvirt") for v in st.networks.values()]


@route("GET", "/nodes/[^/]+/network/([^/]+)")
def _net(st, m, q, b):
    for (node, nid), v in st.networks.items():
        if nid == m.group(1):
            return dict(v, pending=st.net_pending and v.get("type") != "libvirt")
    raise nf("network")


@route("DELETE", "/nodes/[^/]+/network/([^/]+)")
def _del_net(st, m, q, b):
    for k in list(st.networks):
        if k[1] == m.group(1):
            del st.networks[k]
            st.net_pending = True
    return (204,)


@route("POST", "/nodes/[^/]+/network/apply")
def _net_apply(st, m, q, b):
    st.net_pending = False
    st.net_apply = (b or {}).get("apply_id") or "ap1"
    return {"apply_id": st.net_apply, "upid": NET_UPID}


@route("POST", "/nodes/[^/]+/network/confirm")
def _net_confirm(st, m, q, b):
    if st.net_apply is None or (b or {}).get("apply_id") != st.net_apply:
        return (410, {"status": 410, "code": "not_found", "detail": "apply is not awaiting confirmation"})
    st.net_apply = None
    st.net_confirmed += 1
    return (204,)


# ---- access ----------------------------------------------------------
@route("GET", "/access/users/([^/]+)")
def _user(st, m, q, b):
    if m.group(1) not in st.users:
        raise nf("user")
    return st.users[m.group(1)]


@route("DELETE", "/access/users/([^/]+)")
def _del_user(st, m, q, b):
    st.users.pop(m.group(1), None)
    return (204,)


@route("GET", "/access/groups")
def _groups(st, m, q, b):
    return list(st.groups.values())


@route("GET", "/access/acl")
def _acl(st, m, q, b):
    return st.acl


@route("PUT", "/access/acl")
def _put_acl(st, m, q, b):
    delete = b.pop("delete", False)

    def key(e):
        return (e["path"], e["type"], e["ugid"], e["roleid"])

    st.acl = [e for e in st.acl if key(e) != key(b)]
    if not delete:
        st.acl.append(b)
    return {"changed": True}


@route("GET", r"/access/users/([^/]+)/tokens/([^/]+)")
def _get_token(st, m, q, b):
    t = st.tokens.get((m.group(1), m.group(2)))
    if t is None:
        raise nf("token")
    return t


@route("POST", r"/access/users/([^/]+)/tokens/([^/]+)")
def _new_token(st, m, q, b):
    k = (m.group(1), m.group(2))
    if k in st.tokens:
        raise ApiError(409, "conflict", "exists")
    st.tokens[k] = dict(b, tokenid=m.group(2), userid=m.group(1))
    return {"full_tokenid": "%s!%s" % k, "value": "s3cr3t-%d" % len(st.tokens)}


@route("PUT", r"/access/users/([^/]+)/tokens/([^/]+)")
def _upd_token(st, m, q, b):
    st.tokens[(m.group(1), m.group(2))].update(b)
    return {"changed": True}


@route("DELETE", r"/access/users/([^/]+)/tokens/([^/]+)")
def _del_token(st, m, q, b):
    st.tokens.pop((m.group(1), m.group(2)), None)
    return (204,)


# ---- adopt -----------------------------------------------------------
@route("GET", "/nodes/[^/]+/adopt/scan")
def _scan_adopt(st, m, q, b):
    return {"candidates": st.candidates, "host_checks": []}


@route("POST", "/nodes/[^/]+/adopt")
def _adopt(st, m, q, b):
    st.adopt_requests.append(b)
    for c in st.candidates:
        if c["kind"] == b["kind"] and c["name"] == b["name"]:
            if b.get("dry_run"):
                return dict(c, plan=True)
            c["managed"] = True
            c["vmid"] = b.get("vmid", c.get("vmid"))
            return TASK
    raise nf("candidate")


@route("POST", "/nodes/[^/]+/adopt/release")
def _release(st, m, q, b):
    for c in st.candidates:
        if (c["kind"] == "vm" and b.get("vmid") and c.get("vmid") == b["vmid"]) or \
                (c["kind"] == "network" and c["name"] == b.get("network")):
            c["managed"] = False
            st.released.append(b)
    return TASK


class _Server(socketserver.ThreadingMixIn, socketserver.UnixStreamServer):
    daemon_threads = True


class FakeDaemon(object):
    """Context manager: ``with FakeDaemon(tmpdir) as d:`` -> d.socket, d.state."""

    def __init__(self, directory):
        self.socket = os.path.join(str(directory), "archmoxd.sock")
        self.state = State()

    def __enter__(self):
        handler = type("H", (Handler,), {"state": self.state})
        self.server = _Server(self.socket, handler)
        self.thread = threading.Thread(target=self.server.serve_forever, daemon=True)
        self.thread.start()
        return self

    def __exit__(self, *a):
        self.server.shutdown()
        self.server.server_close()
