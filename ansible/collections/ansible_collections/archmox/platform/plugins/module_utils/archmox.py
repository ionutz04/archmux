# -*- coding: utf-8 -*-
# Shared REST client for archmox modules. Owned by WP-ansible.
# Talks to the daemon unix socket (default, run on the node with become) or
# to https://<node>:8006 with an API token.
from __future__ import annotations

import http.client
import json
import socket
import ssl
import time
import urllib.parse

DEFAULT_SOCKET = "/run/archmox/archmoxd.sock"

ARGSPEC = dict(
    api_url=dict(type="str", required=False),
    api_token=dict(type="str", required=False, no_log=True),
    api_socket=dict(type="str", required=False, default=DEFAULT_SOCKET),
    validate_certs=dict(type="bool", default=True),
    timeout=dict(type="int", default=600),
)


class ArchmoxError(Exception):
    def __init__(self, status, code, detail, fields=None):
        super().__init__(f"{status} {code}: {detail}")
        self.status, self.code, self.detail, self.fields = status, code, detail, fields or {}


class _UnixHTTPConnection(http.client.HTTPConnection):
    def __init__(self, path, timeout):
        super().__init__("archmoxd", timeout=timeout)
        self._path = path

    def connect(self):
        s = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        s.settimeout(self.timeout)
        s.connect(self._path)
        self.sock = s


class Client:
    def __init__(self, params):
        self.url = params.get("api_url")
        self.token = params.get("api_token")
        self.socket = params.get("api_socket") or DEFAULT_SOCKET
        self.verify = params.get("validate_certs", True)
        self.timeout = params.get("timeout", 600)

    def _conn(self):
        if not self.url:
            return _UnixHTTPConnection(self.socket, 60), "/api/v1"
        u = urllib.parse.urlparse(self.url)
        ctx = ssl.create_default_context()
        if not self.verify:
            ctx.check_hostname = False
            ctx.verify_mode = ssl.CERT_NONE
        return http.client.HTTPSConnection(u.hostname, u.port or 8006, context=ctx, timeout=60), "/api/v1"

    def request(self, method, path, body=None):
        conn, prefix = self._conn()
        headers = {"Accept": "application/json"}
        data = None
        if body is not None:
            data = json.dumps(body)
            headers["Content-Type"] = "application/json"
        if self.token:
            headers["Authorization"] = "ArchmoxAPIToken=" + self.token
        conn.request(method, prefix + path, body=data, headers=headers)
        resp = conn.getresponse()
        raw = resp.read()
        conn.close()
        payload = json.loads(raw) if raw else None
        if resp.status >= 400:
            p = payload or {}
            raise ArchmoxError(resp.status, p.get("code", "error"), p.get("detail", raw.decode(errors="replace")), p.get("fields"))
        return resp.status, payload

    def get(self, path):
        return self.request("GET", path)[1]

    def wait_task(self, upid, node=None):
        """Wait for a task; raises ArchmoxError if it ends in error."""
        node = node or upid.split(":")[1]
        q = urllib.parse.quote(upid, safe="")
        deadline = time.time() + self.timeout
        while time.time() < deadline:
            t = self.get(f"/nodes/{node}/tasks/{q}/status")
            if t.get("status") != "running":
                if t.get("status") != "ok":
                    raise ArchmoxError(500, "task_failed", f"{upid}: {t.get('exitstatus')}")
                return t
            time.sleep(1)
        raise ArchmoxError(504, "timeout", f"task {upid} still running after {self.timeout}s")

    def call(self, method, path, body=None, wait=True):
        """Request; if the answer is 202 {upid}, wait for the task."""
        status, payload = self.request(method, path, body)
        if status == 202 and wait and payload and "upid" in payload:
            self.wait_task(payload["upid"])
        return status, payload
