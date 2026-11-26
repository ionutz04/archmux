// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

// Package qmp is the QEMU Machine Protocol side channel for features
// libvirt does not model (block-dirty-bitmap details, query-* stats,
// `qm monitor` equivalent). Owned by WP-vm.
//
// Rule: prefer libvirt APIs. Use virDomainQemuMonitorCommand through
// go-libvirt for read-only queries; any state-changing QMP command must be
// listed in docs/ARCHITECTURE.md §5.3 with a justification, because libvirt
// does not know about it and may conflict.
package qmp
