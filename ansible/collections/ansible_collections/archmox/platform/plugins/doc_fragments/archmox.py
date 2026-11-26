# -*- coding: utf-8 -*-
# SPDX-License-Identifier: AGPL-3.0-or-later
# Copyright (C) archmox contributors
from __future__ import absolute_import, division, print_function

__metaclass__ = type


class ModuleDocFragment(object):
    DOCUMENTATION = r"""
options:
  api_socket:
    description:
      - Path of the archmoxd unix socket. Used when O(api_url) is not set.
      - Run the task on the node with C(become) so the daemon sees root (no token needed).
    type: str
    default: /run/archmox/archmoxd.sock
  api_url:
    description:
      - Base URL of a node's API, for example C(https://node1.tailnet.ts.net:8006).
      - When set, the socket is not used and O(api_token) is required.
    type: str
  api_token:
    description: API token in the form C(user@realm!tokenid=secret).
    type: str
  validate_certs:
    description: Verify the TLS certificate of O(api_url).
    type: bool
    default: true
  timeout:
    description: Seconds to wait for tasks started by the module.
    type: int
    default: 600
notes:
  - All archmox modules support check mode (server side C(dry_run)) and diff mode.
"""
