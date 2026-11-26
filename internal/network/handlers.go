// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package network

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/auth"
	"archmox.dev/archmox/internal/server"
)

func (m *Module) Routes(r server.Router) {
	audit := server.Perm{Path: "/network/{node}", Privs: []auth.Priv{auth.NetworkAudit}}
	modify := server.Perm{Path: "/network/{node}", Privs: []auth.Priv{auth.NetworkModify}}
	auditIf := server.Perm{Path: "/network/{node}/{iface}", Privs: []auth.Priv{auth.NetworkAudit}}
	modifyIf := server.Perm{Path: "/network/{node}/{iface}", Privs: []auth.Priv{auth.NetworkModify}}
	add := func(method, pattern string, perm server.Perm, summary string, h server.Handler) {
		r.Add(server.Route{Method: method, Pattern: pattern, Perm: perm, NodeLocal: true, Summary: summary, Handler: h})
	}
	add("GET", "/nodes/{node}/network", audit, "list networks", m.hList)
	add("POST", "/nodes/{node}/network", modify, "create a network", m.hCreate)
	add("DELETE", "/nodes/{node}/network", modify, "discard pending network changes", m.hRevert)
	add("GET", "/nodes/{node}/network/{iface}", auditIf, "get a network", m.hGet)
	add("PUT", "/nodes/{node}/network/{iface}", modifyIf, "update a network", m.hUpdate)
	add("DELETE", "/nodes/{node}/network/{iface}", modifyIf, "delete a network", m.hDelete)
	add("POST", "/nodes/{node}/network/apply", modify, "apply pending changes with auto-revert", m.hApply)
	add("POST", "/nodes/{node}/network/confirm", modify, "confirm an applied change", m.hConfirm)
	add("GET", "/nodes/{node}/network/{iface}/leases", auditIf, "DHCP leases of a libvirt network", m.hLeases)
	r.Add(server.Route{Method: "GET", Pattern: "/nodes/{node}/network/diff", Perm: audit, NodeLocal: true, Raw: true,
		Summary: "pending changes as text", Handler: m.hDiff})
}

func (m *Module) hList(r *server.Request) (any, error) {
	if err := m.ready(); err != nil {
		return nil, err
	}
	all, err := m.view(r.Context())
	if err != nil {
		return nil, err
	}
	if t := r.HTTP.URL.Query().Get("type"); t != "" {
		var out []api.NetworkConfig
		for _, c := range all {
			if string(c.Type) == t {
				out = append(out, c)
			}
		}
		all = out
	}
	if all == nil {
		all = []api.NetworkConfig{}
	}
	return all, nil
}

func (m *Module) hGet(r *server.Request) (any, error) {
	if err := m.ready(); err != nil {
		return nil, err
	}
	return m.get(r.Context(), r.PathValue("iface"))
}

// decodePatch reads a NetworkConfig body plus its present keys.
func decodePatch(r *server.Request) (api.NetworkConfig, map[string]json.RawMessage, []string, bool, error) {
	body, err := io.ReadAll(http.MaxBytesReader(r.W, r.HTTP.Body, 1<<20))
	if err != nil {
		return api.NetworkConfig{}, nil, nil, false, api.BadRequest("read body: %v", err)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		return api.NetworkConfig{}, nil, nil, false, api.BadRequest("invalid JSON body: %v", err)
	}
	var del []string
	var takeover bool
	if v, ok := raw["delete"]; ok {
		if err := json.Unmarshal(v, &del); err != nil {
			return api.NetworkConfig{}, nil, nil, false, api.BadRequest("delete: %v", err)
		}
		delete(raw, "delete")
	}
	if v, ok := raw["takeover"]; ok {
		if err := json.Unmarshal(v, &takeover); err != nil {
			return api.NetworkConfig{}, nil, nil, false, api.BadRequest("takeover: %v", err)
		}
		delete(raw, "takeover")
	}
	c, err := overlay(api.NetworkConfig{}, raw, nil)
	if err != nil {
		return api.NetworkConfig{}, nil, nil, false, err
	}
	return c, raw, del, takeover, nil
}

func (m *Module) hCreate(r *server.Request) (any, error) {
	if err := m.ready(); err != nil {
		return nil, err
	}
	c, raw, _, takeover, err := decodePatch(r)
	if err != nil {
		return nil, err
	}
	if _, ok := raw["autostart"]; !ok {
		c.Autostart = true
	}
	// A started change runs to the end even if the client goes away (a
	// browser on this host drops in-flight requests when the new bridge
	// appears); otherwise later steps such as the ufw rule are skipped.
	if err := m.create(context.WithoutCancel(r.Context()), c, takeover, ""); err != nil {
		return nil, err
	}
	return m.get(r.Context(), c.ID)
}

// create dispatches on type (shared by the API and the reconciler).
func (m *Module) create(ctx context.Context, c api.NetworkConfig, takeover bool, owner string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.busy(); err != nil {
		return err
	}
	c.ManagedBy = owner
	switch c.Type {
	case api.NetLibvirt:
		return m.createLibvirt(ctx, c)
	case api.NetBridge, api.NetBond, api.NetVLAN:
		return m.createHost(ctx, c, takeover)
	case api.NetPhysical:
		return api.BadRequest("physical interfaces are discovered, not created")
	default:
		return api.Validation(map[string]string{"type": "must be bridge, bond, vlan or libvirt"})
	}
}

func (m *Module) hUpdate(r *server.Request) (any, error) {
	if err := m.ready(); err != nil {
		return nil, err
	}
	_, raw, del, takeover, err := decodePatch(r)
	if err != nil {
		return nil, err
	}
	var dg string
	if v, ok := raw["digest"]; ok {
		_ = json.Unmarshal(v, &dg)
	}
	changed, err := m.update(context.WithoutCancel(r.Context()), r.PathValue("iface"), raw, del, takeover, dg)
	if err != nil {
		return nil, err
	}
	c, err := m.get(r.Context(), r.PathValue("iface"))
	if err != nil {
		return nil, err
	}
	return map[string]any{"changed": changed, "digest": c.Digest}, nil
}

func (m *Module) update(ctx context.Context, id string, raw map[string]json.RawMessage, del []string, takeover bool, dg string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.busy(); err != nil {
		return false, err
	}
	st, err := m.load(ctx)
	if err != nil {
		return false, err
	}
	if cur, exists, _ := st.effective(id); exists && isHostType(cur.Type) {
		return m.updateHost(ctx, st, id, raw, del, takeover, dg)
	}
	return m.updateLibvirt(ctx, st, id, raw, del, dg)
}

func (m *Module) hDelete(r *server.Request) (any, error) {
	if err := m.ready(); err != nil {
		return nil, err
	}
	return nil, m.remove(context.WithoutCancel(r.Context()), r.PathValue("iface"))
}

func (m *Module) remove(ctx context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.busy(); err != nil {
		return err
	}
	st, err := m.load(ctx)
	if err != nil {
		return err
	}
	if cur, exists, pending := st.effective(id); (exists || pending) && isHostType(cur.Type) {
		if !exists {
			return api.Conflict("network %s is already marked for deletion", id)
		}
		return m.deleteHost(ctx, st, id)
	}
	return m.deleteLibvirt(ctx, st, id)
}

func (m *Module) hRevert(r *server.Request) (any, error) {
	if err := m.ready(); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.busy(); err != nil {
		return nil, err
	}
	return nil, m.revertPending(r.Context())
}

func (m *Module) hDiff(r *server.Request) (any, error) {
	write := func(status int, ctype, body string) {
		r.W.Header().Set("Content-Type", ctype)
		r.W.WriteHeader(status)
		_, _ = io.WriteString(r.W, body)
	}
	fail := func(err error) (any, error) {
		e := api.AsError(err)
		b, _ := json.Marshal(e)
		write(e.Status, "application/problem+json", string(b))
		return nil, err
	}
	if err := m.ready(); err != nil {
		return fail(err)
	}
	st, err := m.load(r.Context())
	if err != nil {
		return fail(err)
	}
	diff := pendingDiff(st)
	if len(st.pending) > 0 {
		if be, err := m.hostBackend(r.Context()); err == nil {
			if bd, err := be.Diff(r.Context(), configs(st.desiredHost())); err == nil && bd != "" {
				diff += "\n" + bd
			}
		}
	}
	// JSON clients (the CLI sends Accept: application/json) get a JSON string.
	if strings.Contains(r.HTTP.Header.Get("Accept"), "application/json") {
		b, _ := json.Marshal(diff)
		write(http.StatusOK, "application/json", string(b))
		return nil, nil
	}
	write(http.StatusOK, "text/plain; charset=utf-8", diff)
	return nil, nil
}

func (m *Module) hApply(r *server.Request) (any, error) {
	if err := m.ready(); err != nil {
		return nil, err
	}
	if err := r.Check("/nodes/"+r.Node, auth.SysModify); err != nil {
		return nil, err
	}
	var body struct {
		Timeout *int   `json:"timeout"`
		ApplyID string `json:"apply_id"`
	}
	if r.HTTP.ContentLength != 0 {
		if err := r.Decode(&body); err != nil && r.HTTP.ContentLength > 0 {
			return nil, err
		}
	}
	timeout := m.applyTimeout
	if body.Timeout != nil {
		switch {
		case *body.Timeout == 0:
			if !r.Principal.IsRoot() {
				return nil, api.Forbidden("timeout 0 (no auto-revert) is root@pam only")
			}
			timeout = 0
		case *body.Timeout < 5:
			return nil, api.Validation(map[string]string{"timeout": "must be 0 or at least 5 seconds"})
		default:
			timeout = time.Duration(*body.Timeout) * time.Second
		}
	}
	if body.ApplyID != "" && !validApplyID(body.ApplyID) {
		return nil, api.Validation(map[string]string{"apply_id": "must be 16 lowercase hex digits"})
	}
	return m.startApply(r.Context(), r.Principal, timeout, body.ApplyID)
}

func (m *Module) hConfirm(r *server.Request) (any, error) {
	if err := m.ready(); err != nil {
		return nil, err
	}
	var body struct {
		ApplyID string `json:"apply_id"`
	}
	if err := r.Decode(&body); err != nil {
		return nil, err
	}
	if body.ApplyID == "" {
		return nil, api.Validation(map[string]string{"apply_id": "required"})
	}
	return nil, m.confirm(r.Context(), body.ApplyID)
}

func (m *Module) hLeases(r *server.Request) (any, error) {
	if err := m.ready(); err != nil {
		return nil, err
	}
	id := r.PathValue("iface")
	name := id
	st, err := m.load(r.Context())
	if err != nil {
		return nil, err
	}
	if a, ok := st.applied[id]; ok {
		if a.cfg.Type != api.NetLibvirt {
			return nil, api.NotSupported("leases are only available for libvirt networks")
		}
		name = lvName(a.cfg)
	}
	ls, err := m.lv.Leases(r.Context(), name)
	if err != nil {
		return nil, err
	}
	if ls == nil {
		ls = []Lease{}
	}
	return ls, nil
}
