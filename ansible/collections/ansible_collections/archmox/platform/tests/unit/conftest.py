# -*- coding: utf-8 -*-
# SPDX-License-Identifier: AGPL-3.0-or-later
# Copyright (C) archmox contributors
import json
import os
import sys
import tempfile

import pytest

sys.path.insert(0, os.path.dirname(__file__))

from fake_daemon import FakeDaemon  # noqa: E402

from ansible.module_utils import basic  # noqa: E402


class ModuleExit(Exception):
    def __init__(self, failed, result):
        Exception.__init__(self)
        self.failed, self.result = failed, result


@pytest.fixture
def daemon():
    # unix socket paths are limited to ~100 chars: use a short dir
    d = tempfile.mkdtemp(prefix="amx")
    with FakeDaemon(d) as fd:
        yield fd


@pytest.fixture
def run_module(daemon, monkeypatch):
    """run_module(module, check=False, diff=False, expect_fail=False, **params) -> result dict."""
    def _run(module, check=False, diff=False, expect_fail=False, **params):
        params.setdefault("api_socket", daemon.socket)
        args = dict(params)
        args["_ansible_check_mode"] = check
        args["_ansible_diff"] = diff

        def exit_json(self, **kw):
            kw.setdefault("changed", False)
            raise ModuleExit(False, kw)

        def fail_json(self, msg, **kw):
            kw["msg"] = msg
            raise ModuleExit(True, kw)

        monkeypatch.setattr(basic.AnsibleModule, "exit_json", exit_json)
        monkeypatch.setattr(basic.AnsibleModule, "fail_json", fail_json)
        try:
            from ansible.module_utils.testing import patch_module_args
        except ImportError:  # older ansible-core
            patch_module_args = None
        try:
            if patch_module_args is not None:
                with patch_module_args(args):
                    module.main()
            else:
                monkeypatch.setattr(basic, "_ANSIBLE_ARGS",
                                    json.dumps({"ANSIBLE_MODULE_ARGS": args}).encode(), raising=False)
                module.main()
        except ModuleExit as e:
            if expect_fail:
                assert e.failed, "expected failure, got %r" % e.result
            else:
                assert not e.failed, "module failed: %s" % e.result.get("msg")
            return e.result
        raise AssertionError("module did not exit")
    return _run
