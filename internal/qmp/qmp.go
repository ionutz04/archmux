// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

// Package qmp is the QEMU Machine Protocol side channel for features
// libvirt does not model (block-dirty-bitmap details, query-* stats,
// `qm monitor` equivalent). Owned by WP-vm.
//
// Rule: prefer libvirt APIs. Use virDomainQemuMonitorCommand through
// go-libvirt for read-only queries; any state-changing QMP command must be
// listed in docs/ARCHITECTURE.md §5.3 with a justification, because libvirt
// does not know about it and may conflict. As of M1-M8 no state-changing
// command is allowed: Query refuses anything outside the allow-list, and
// HMP accepts only "info ..." commands.
package qmp

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/digitalocean/go-libvirt"

	"archmox.dev/archmox/internal/api"
)

// Monitor is the slice of go-libvirt the client needs (tests fake it).
type Monitor interface {
	QEMUDomainMonitorCommand(dom libvirt.Domain, cmd string, flags uint32) (string, error)
}

// Allowed lists the read-only QMP commands archmox may issue
// (docs/ARCHITECTURE.md §5.3).
var Allowed = map[string]bool{
	"query-status":               true,
	"query-version":              true,
	"query-block":                true,
	"query-blockstats":           true,
	"query-block-jobs":           true,
	"query-named-block-nodes":    true,
	"query-cpus-fast":            true,
	"query-balloon":              true,
	"query-kvm":                  true,
	"query-machines":             true,
	"query-uuid":                 true,
	"query-name":                 true,
	"query-pci":                  true,
	"query-chardev":              true,
	"query-vnc":                  true,
	"query-memory-size-summary":  true,
	"query-command-line-options": true,
	"query-dirty-rate":           true,
	"query-migrate":              true,
}

const hmpFlag = 1 // VIR_DOMAIN_QEMU_MONITOR_COMMAND_HMP

type Client struct {
	mon Monitor
	dom libvirt.Domain
}

func New(mon Monitor, dom libvirt.Domain) *Client { return &Client{mon: mon, dom: dom} }

// Query runs an allow-listed QMP command and returns its "return" value.
func (c *Client) Query(ctx context.Context, command string, args map[string]any) (json.RawMessage, error) {
	if !Allowed[command] {
		return nil, api.Forbidden("QMP command %q is not allowed (read-only allow-list, see ARCHITECTURE §5.3)", command)
	}
	req := map[string]any{"execute": command}
	if len(args) > 0 {
		req["arguments"] = args
	}
	b, _ := json.Marshal(req)
	res, err := c.mon.QEMUDomainMonitorCommand(c.dom, string(b), 0)
	if err != nil {
		return nil, api.Errorf(500, api.CodeInternal, "qmp %s: %v", command, err)
	}
	var out struct {
		Return json.RawMessage `json:"return"`
		Error  *struct {
			Class string `json:"class"`
			Desc  string `json:"desc"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(res), &out); err != nil {
		return nil, api.Errorf(500, api.CodeInternal, "qmp %s: bad reply: %v", command, err)
	}
	if out.Error != nil {
		return nil, api.Errorf(500, api.CodeInternal, "qmp %s: %s: %s", command, out.Error.Class, out.Error.Desc)
	}
	if out.Return == nil {
		return json.RawMessage(`{}`), nil
	}
	return out.Return, nil
}

// HMP runs a human monitor "info ..." command (the `qm monitor` equivalent).
func (c *Client) HMP(ctx context.Context, command string) (string, error) {
	cmd := strings.TrimSpace(command)
	if cmd != "info" && !strings.HasPrefix(cmd, "info ") {
		return "", api.Forbidden("only \"info ...\" HMP commands are allowed (see ARCHITECTURE §5.3)")
	}
	res, err := c.mon.QEMUDomainMonitorCommand(c.dom, cmd, hmpFlag)
	if err != nil {
		return "", api.Errorf(500, api.CodeInternal, "hmp %s: %v", cmd, err)
	}
	return res, nil
}
