// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package vm

import (
	"context"
	"encoding/json"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/auth"
	"archmox.dev/archmox/internal/qmp"
	"archmox.dev/archmox/internal/server"
)

// agentCommands maps the API command names to guest agent commands and
// whether VM.Audit is enough (read-only).
var agentCommands = map[string]struct {
	qga      string
	readOnly bool
}{
	"ping":                   {"guest-ping", true},
	"info":                   {"guest-info", true},
	"get-osinfo":             {"guest-get-osinfo", true},
	"network-get-interfaces": {"guest-network-get-interfaces", true},
	"get-fsinfo":             {"guest-get-fsinfo", true},
	"fsfreeze-status":        {"guest-fsfreeze-status", true},
	"get-hostname":           {"guest-get-host-name", true},
	"get-time":               {"guest-get-time", true},
	"fsfreeze-freeze":        {"guest-fsfreeze-freeze", false},
	"fsfreeze-thaw":          {"guest-fsfreeze-thaw", false},
	"fstrim":                 {"guest-fstrim", false},
	"shutdown":               {"guest-shutdown", false},
}

func (m *Module) hAgent(r *server.Request) (any, error) {
	cfg, _, err := m.vmFromRequest(r)
	if err != nil {
		return nil, err
	}
	cmd, ok := agentCommands[r.PathValue("command")]
	if !ok {
		return nil, api.BadRequest("unknown agent command %q", r.PathValue("command"))
	}
	if !cmd.readOnly {
		if err := r.Check("/vms/"+cfg.VMID.String(), auth.VMGuestAgent); err != nil {
			return nil, err
		}
	}
	var args map[string]any
	if r.HTTP.ContentLength != 0 {
		if err := r.Decode(&args); err != nil {
			return nil, err
		}
	}
	return m.agent(r.Context(), cfg, cmd.qga, args)
}

// agent runs a guest agent command and returns its JSON result.
func (m *Module) agent(ctx context.Context, cfg *api.VMConfig, command string, args map[string]any) (json.RawMessage, error) {
	if !cfg.Agent.Enabled {
		return nil, api.Conflict("the guest agent is not enabled for VM %d", cfg.VMID)
	}
	l, d, err := m.lv.domain(ctx, cfg.Libvirt.DomainName)
	if err != nil {
		return nil, err
	}
	req := map[string]any{"execute": command}
	if len(args) > 0 {
		req["arguments"] = args
	}
	b, _ := json.Marshal(req)
	res, err := l.QEMUDomainAgentCommand(d, string(b), 30, 0)
	if err != nil {
		return nil, lvErr(err)
	}
	if len(res) == 0 || res[0] == "" {
		return json.RawMessage(`{}`), nil
	}
	var out struct {
		Return json.RawMessage `json:"return"`
		Error  *struct {
			Class string `json:"class"`
			Desc  string `json:"desc"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(res[0]), &out); err != nil {
		return json.RawMessage(res[0]), nil
	}
	if out.Error != nil {
		return nil, api.Errorf(500, api.CodeInternal, "guest agent: %s: %s", out.Error.Class, out.Error.Desc)
	}
	if out.Return == nil {
		return json.RawMessage(`{}`), nil
	}
	return out.Return, nil
}

// ---------------------------------------------------------------- monitor (QMP side channel)

type monitorReq struct {
	Command   string         `json:"command"`
	Arguments map[string]any `json:"arguments,omitempty"`
	HMP       bool           `json:"hmp,omitempty"`
}

func (m *Module) hMonitor(r *server.Request) (any, error) {
	cfg, _, err := m.vmFromRequest(r)
	if err != nil {
		return nil, err
	}
	var req monitorReq
	if err := r.Decode(&req); err != nil {
		return nil, err
	}
	l, d, err := m.lv.domain(r.Context(), cfg.Libvirt.DomainName)
	if err != nil {
		return nil, err
	}
	c := qmp.New(l, d)
	if req.HMP {
		out, err := c.HMP(r.Context(), req.Command)
		if err != nil {
			return nil, err
		}
		return map[string]any{"output": out}, nil
	}
	return c.Query(r.Context(), req.Command, req.Arguments)
}
