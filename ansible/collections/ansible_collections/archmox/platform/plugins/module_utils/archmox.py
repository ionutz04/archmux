# -*- coding: utf-8 -*-
# SPDX-License-Identifier: AGPL-3.0-or-later
# Copyright (C) archmox contributors
"""Shared REST client and helpers for the archmox.platform modules.

Transport:
  * default: the daemon unix socket (/run/archmox/archmoxd.sock). Run the task
    on the node with ``become: true``; the daemon identifies the caller by
    SO_PEERCRED (root = root@pam), so no token is needed;
  * ``api_url: https://<node>:8006`` + ``api_token`` (user@realm!id=secret).

Conventions: 202 ``{upid}`` answers are awaited; ``application/problem+json``
errors become ArchmoxError; ``Client.apply`` wraps POST /apply (the server
diffs, so idempotence and check mode come from ``dry_run``).
"""
from __future__ import absolute_import, division, print_function

__metaclass__ = type

import http.client
import json
import mimetypes
import os
import socket
import ssl
import time
import uuid

try:  # python 3
    from urllib.parse import quote, urlparse
except ImportError:  # pragma: no cover
    from urllib import quote
    from urlparse import urlparse

DEFAULT_SOCKET = "/run/archmox/archmoxd.sock"

# Connection options shared by every module (documented in the doc fragment).
ARGSPEC = dict(
    api_url=dict(type="str", required=False),
    api_token=dict(type="str", required=False, no_log=True),
    api_socket=dict(type="str", required=False, default=DEFAULT_SOCKET),
    validate_certs=dict(type="bool", default=True),
    timeout=dict(type="int", default=600),
)


class ArchmoxError(Exception):
    """An error answer (problem+json) or a transport problem."""

    def __init__(self, status, code, detail, fields=None):
        super(ArchmoxError, self).__init__("%s %s: %s" % (status, code, detail))
        self.status, self.code, self.detail, self.fields = status, code, detail, fields or {}


class _UnixHTTPConnection(http.client.HTTPConnection):
    def __init__(self, path, timeout):
        http.client.HTTPConnection.__init__(self, "archmoxd", timeout=timeout)
        self._path = path

    def connect(self):
        s = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        s.settimeout(self.timeout)
        s.connect(self._path)
        self.sock = s


def q(value):
    """URL-quote a path segment (volids contain ':' and '/')."""
    return quote(str(value), safe="@")


class Client(object):
    def __init__(self, params):
        self.url = params.get("api_url")
        self.token = params.get("api_token")
        self.socket = params.get("api_socket") or DEFAULT_SOCKET
        self.verify = params.get("validate_certs", True)
        self.timeout = params.get("timeout", 600)
        self._node = None

    # -- transport -----------------------------------------------------
    def _conn(self):
        if not self.url:
            return _UnixHTTPConnection(self.socket, 60)
        u = urlparse(self.url)
        ctx = ssl.create_default_context()
        if not self.verify:
            ctx.check_hostname = False
            ctx.verify_mode = ssl.CERT_NONE
        return http.client.HTTPSConnection(u.hostname, u.port or 8006, context=ctx, timeout=60)

    def _send(self, method, path, data, headers):
        headers = dict(headers)
        headers.setdefault("Accept", "application/json")
        headers.setdefault("X-Requested-With", "archmox")
        if self.token:
            headers["Authorization"] = "ArchmoxAPIToken=" + self.token
        conn = self._conn()
        try:
            conn.request(method, "/api/v1" + path, body=data, headers=headers)
            resp = conn.getresponse()
            raw = resp.read()
        except (socket.error, OSError, http.client.HTTPException) as e:
            where = self.url or self.socket
            raise ArchmoxError(
                0, "unreachable",
                "cannot reach archmoxd at %s: %s (is archmoxd running, and is the task run with become: true on the node?)"
                % (where, e))
        finally:
            conn.close()
        ctype = resp.getheader("Content-Type") or ""
        payload = None
        if raw:
            if "json" in ctype:
                payload = json.loads(raw.decode("utf-8"))
            else:
                payload = raw.decode("utf-8", "replace")
        if resp.status >= 400:
            p = payload if isinstance(payload, dict) else {}
            raise ArchmoxError(resp.status, p.get("code", "error"),
                               p.get("detail", raw.decode("utf-8", "replace")), p.get("fields"))
        return resp.status, payload

    def request(self, method, path, body=None):
        data, headers = None, {}
        if body is not None:
            data = json.dumps(body)
            headers["Content-Type"] = "application/json"
        return self._send(method, path, data, headers)

    def get(self, path):
        return self.request("GET", path)[1]

    def get_or_none(self, path):
        """GET; None on 404."""
        try:
            return self.get(path)
        except ArchmoxError as e:
            if e.status == 404:
                return None
            raise

    def upload(self, path, fields, filepath):
        """multipart/form-data upload of one file (field name ``filename``)."""
        boundary = uuid.uuid4().hex
        parts = []
        for k, v in fields.items():
            parts.append(("--%s\r\nContent-Disposition: form-data; name=\"%s\"\r\n\r\n%s\r\n" % (boundary, k, v)).encode())
        name = os.path.basename(filepath)
        ctype = mimetypes.guess_type(name)[0] or "application/octet-stream"
        parts.append(("--%s\r\nContent-Disposition: form-data; name=\"filename\"; filename=\"%s\"\r\n"
                      "Content-Type: %s\r\n\r\n" % (boundary, name, ctype)).encode())
        with open(filepath, "rb") as f:
            parts.append(f.read())
        parts.append(("\r\n--%s--\r\n" % boundary).encode())
        return self._send("POST", path, b"".join(parts),
                          {"Content-Type": "multipart/form-data; boundary=" + boundary})

    # -- tasks ---------------------------------------------------------
    def wait_task(self, upid, node=None):
        """Wait for a task; raise ArchmoxError if it does not end ok."""
        node = node or upid.split(":")[1]
        deadline = time.time() + self.timeout
        while True:
            t = self.get("/nodes/%s/tasks/%s/status" % (q(node), q(upid)))
            if t.get("status") != "running":
                if t.get("status") != "ok":
                    raise ArchmoxError(500, "task_failed", "%s: %s" % (upid, t.get("exitstatus") or t.get("status")))
                return t
            if time.time() > deadline:
                raise ArchmoxError(504, "timeout", "task %s still running after %ss" % (upid, self.timeout))
            time.sleep(1)

    def call(self, method, path, body=None, wait=True):
        """Request; a 202 {upid} answer is awaited. Returns (status, payload)."""
        status, payload = self.request(method, path, body)
        if status == 202 and wait and isinstance(payload, dict) and payload.get("upid"):
            self.wait_task(payload["upid"])
        return status, payload

    # -- helpers -------------------------------------------------------
    def local_node(self):
        """Name of the node this client talks to (GET /nodes, local=true)."""
        if self._node is None:
            nodes = self.get("/nodes") or []
            for n in nodes:
                if n.get("local"):
                    self._node = n["node"]
                    break
            else:
                if len(nodes) == 1:
                    self._node = nodes[0]["node"]
                else:
                    raise ArchmoxError(0, "no_node", "cannot determine the local node; pass node=")
        return self._node

    def apply(self, resources, check_mode, owner="ansible", prune=False):
        """POST /apply. Returns ApplyResult (dict). Waits for the task unless dry run."""
        body = dict(resources)
        body.update(dry_run=bool(check_mode), prune=bool(prune), owner=owner)
        result = self.request("POST", "/apply", body)[1]
        result = result or {}
        if result.get("upid") and not check_mode:
            self.wait_task(result["upid"])
        return result


def apply_diff(changes):
    """Render ApplyChanges as an Ansible ``diff`` dict (non-noop changes only)."""
    lines = []
    for c in changes or []:
        if c.get("action") == "noop":
            continue
        head = "%s %s/%s" % (c.get("action"), c.get("kind"), c.get("id"))
        if c.get("pending"):
            head += " (pending: applies after restart/apply)"
        lines.append(head)
        for k in sorted((c.get("fields") or {}).keys()):
            lines.append("    %s: %s" % (k, c["fields"][k]))
    return {"before": "", "after": "\n".join(lines) + ("\n" if lines else "")}


def drop_none(d):
    """Copy of a dict without None values (unset module params)."""
    return dict((k, v) for k, v in d.items() if v is not None)


def connect(module):
    return Client(module.params)


def run(module, fn):
    """Run fn(client) and turn client errors into fail_json."""
    client = connect(module)
    try:
        fn(client)
    except ArchmoxError as e:
        module.fail_json(msg=str(e), code=e.code, status=e.status, fields=e.fields)
