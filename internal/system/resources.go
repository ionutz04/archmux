// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package system

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/auth"
	"archmox.dev/archmox/internal/server"
	"archmox.dev/archmox/internal/store"
	"archmox.dev/archmox/internal/tasks"
)

// ResourceSource contributes rows to GET /cluster/resources. Sources added
// later override rows with the same ID from earlier ones (a live source,
// e.g. the VM module's status, replaces the row derived from the store).
type ResourceSource func(ctx context.Context) ([]api.Resource, error)

// AddResourceSource registers a source (call before Start; main wires the
// host module and, once available, the cluster fan-out).
func (m *Module) AddResourceSource(src ResourceSource) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sources = append(m.sources, src)
}

// ClusterResourceSource contributes the rows of other cluster members to
// GET /cluster/resources (WP-cluster fan-out hook). It runs as the
// requesting principal; rows it returns replace store-derived rows with
// the same ID.
type ClusterResourceSource func(ctx context.Context, p auth.Principal) ([]api.Resource, error)

func (m *Module) SetClusterResourceSource(src ClusterResourceSource) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.clusterRes = src
}

// fanoutAllowed reports whether the cluster sources run for this request:
// not for requests that a member forwarded or fanned out to this node
// (Method cluster), so the fan-out never recurses.
func fanoutAllowed(p auth.Principal) bool { return p.Method != auth.MethodCluster }

// TaskSource contributes tasks of other nodes to GET /cluster/tasks
// (WP-cluster fan-out hook).
type TaskSource func(ctx context.Context, p auth.Principal) ([]api.Task, error)

func (m *Module) SetClusterTaskSource(src TaskSource) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.clusterTasks = src
}

// storeResources derives rows from the replicated store: guests, storages
// and networks. Status is "unknown" until a live source overrides it.
func (m *Module) storeResources(ctx context.Context) ([]api.Resource, error) {
	st := m.deps.Store
	if st == nil {
		return nil, nil
	}
	var out []api.Resource
	for _, gt := range []api.GuestType{api.GuestQEMU, api.GuestLXC} {
		ents, err := st.List(ctx, store.PrefixGuests+string(gt)+"/")
		if err != nil {
			return nil, err
		}
		for _, e := range ents {
			if !strings.HasSuffix(e.Key, "/config") {
				continue
			}
			var g struct {
				VMID      api.VMID `json:"vmid"`
				Name      string   `json:"name"`
				Hostname  string   `json:"hostname"`
				Node      string   `json:"node"`
				Tags      []string `json:"tags"`
				Template  bool     `json:"template"`
				Lock      string   `json:"lock"`
				ManagedBy string   `json:"managed_by"`
			}
			if json.Unmarshal(e.Value, &g) != nil || g.VMID == 0 {
				continue
			}
			name := g.Name
			if name == "" {
				name = g.Hostname
			}
			out = append(out, api.Resource{
				ID: fmt.Sprintf("%s/%d", gt, g.VMID), Type: string(gt), Node: g.Node, VMID: g.VMID,
				Name: name, Status: string(api.StatusUnknown), Tags: g.Tags, Template: g.Template, Lock: g.Lock, ManagedBy: g.ManagedBy,
			})
		}
	}
	ents, err := st.List(ctx, store.PrefixStorage)
	if err != nil {
		return nil, err
	}
	for _, e := range ents {
		var s struct {
			Storage string   `json:"storage"`
			Nodes   []string `json:"nodes"`
			Disable bool     `json:"disable"`
		}
		if json.Unmarshal(e.Value, &s) != nil || s.Storage == "" {
			continue
		}
		nodes := s.Nodes
		if len(nodes) == 0 {
			nodes = []string{m.deps.Node}
		}
		for _, n := range nodes {
			status := "unknown"
			if s.Disable {
				status = "disabled"
			}
			out = append(out, api.Resource{ID: "storage/" + n + "/" + s.Storage, Type: "storage", Node: n, Storage: s.Storage, Name: s.Storage, Status: status})
		}
	}
	ents, err = st.List(ctx, store.PrefixNetwork)
	if err != nil {
		return nil, err
	}
	for _, e := range ents {
		rest := strings.TrimPrefix(e.Key, store.PrefixNetwork)
		parts := strings.Split(rest, "/")
		if len(parts) != 2 {
			continue // basexml and other sub-documents
		}
		out = append(out, api.Resource{ID: "network/" + parts[0] + "/" + parts[1], Type: "network", Node: parts[0], Name: parts[1], Status: "unknown"})
	}
	return out, nil
}

// ResourcePerm is the Audit check for a resource row.
func ResourcePerm(r api.Resource) (string, auth.Priv) {
	switch r.Type {
	case "node":
		return "/nodes/" + r.Node, auth.SysAudit
	case "qemu", "lxc":
		return "/vms/" + r.VMID.String(), auth.VMAudit
	case "storage":
		return "/storage/" + r.Storage, auth.DatastoreAudit
	case "network":
		return "/network/" + r.Node + "/" + r.Name, auth.NetworkAudit
	}
	return "/", auth.SysAudit
}

func (m *Module) clusterResources(req *server.Request) (any, error) {
	ctx := req.Context()
	rows, err := m.storeResources(ctx)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	sources := append([]ResourceSource(nil), m.sources...)
	if cr := m.clusterRes; cr != nil && fanoutAllowed(req.Principal) {
		p := req.Principal
		sources = append(sources, func(ctx context.Context) ([]api.Resource, error) { return cr(ctx, p) })
	}
	m.mu.Unlock()
	byID := map[string]int{}
	for i, r := range rows {
		byID[r.ID] = i
	}
	for _, src := range sources {
		more, err := src(ctx)
		if err != nil {
			server.Logger(m.deps).Warn("resource source", "err", err)
			continue
		}
		for _, r := range more {
			if i, ok := byID[r.ID]; ok {
				// Live sources know status, not ownership: keep the stored one.
				if r.ManagedBy == "" {
					r.ManagedBy = rows[i].ManagedBy
				}
				rows[i] = r
				continue
			}
			byID[r.ID] = len(rows)
			rows = append(rows, r)
		}
	}
	typ := req.HTTP.URL.Query().Get("type")
	out := []api.Resource{}
	for _, r := range rows {
		switch typ {
		case "":
		case "vm":
			if r.Type != "qemu" && r.Type != "lxc" {
				continue
			}
		default:
			if r.Type != typ {
				continue
			}
		}
		path, priv := ResourcePerm(r)
		if !req.Principal.IsRoot() && req.Check(path, priv) != nil {
			continue
		}
		out = append(out, r)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (m *Module) clusterTasksHandler(req *server.Request) (any, error) {
	ctx := req.Context()
	f := tasks.ListFilter{Limit: 200, Since: time.Now().Add(-24 * time.Hour).Unix()}
	if req.Check("/nodes/"+req.Node, auth.SysAudit) != nil {
		f.User = req.Principal.ID()
	}
	list, _, err := m.deps.Tasks.List(ctx, f)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	src := m.clusterTasks
	m.mu.Unlock()
	if src != nil && fanoutAllowed(req.Principal) {
		more, err := src(ctx, req.Principal)
		if err != nil {
			server.Logger(m.deps).Warn("cluster task source", "err", err)
		}
		list = append(list, more...)
		sort.SliceStable(list, func(i, j int) bool { return list[i].StartTime.After(list[j].StartTime) })
	}
	if list == nil {
		list = []api.Task{}
	}
	return list, nil
}

// ---------------------------------------------------------------- options

func (m *Module) getOptions(req *server.Request) (any, error) {
	var o api.ClusterOptions
	if m.deps.Store == nil {
		return o, nil
	}
	e, err := m.deps.Store.Get(req.Context(), store.KeyClusterOptions)
	if err != nil {
		if api.IsCode(err, api.CodeNotFound) {
			return api.ClusterOptions{}, nil
		}
		return nil, err
	}
	if err := json.Unmarshal(e.Value, &o); err != nil {
		return nil, err
	}
	o.Digest = api.Digest(e.Revision)
	return o, nil
}

func (m *Module) setOptions(req *server.Request) (any, error) {
	if m.deps.Store == nil {
		return nil, api.Unavailable("store not configured")
	}
	var in api.ClusterOptions
	if err := req.Decode(&in); err != nil {
		return nil, err
	}
	fields := map[string]string{}
	if in.Console != "" && in.Console != "novnc" && in.Console != "xtermjs" {
		fields["console"] = "must be novnc or xtermjs"
	}
	if in.NextID != nil && (in.NextID.Lower < int(api.MinVMID) || in.NextID.Upper > int(api.MaxVMID) || in.NextID.Upper < in.NextID.Lower) {
		fields["next_id"] = "invalid range"
	}
	if len(fields) > 0 {
		return nil, api.Validation(fields)
	}
	ctx := req.Context()
	expect := store.MustNotExist
	var cur api.ClusterOptions
	if e, err := m.deps.Store.Get(ctx, store.KeyClusterOptions); err == nil {
		expect = e.Revision
		if err := json.Unmarshal(e.Value, &cur); err != nil {
			return nil, err
		}
		if in.Digest != "" && in.Digest != api.Digest(e.Revision) {
			return nil, api.Conflict("options were modified (digest mismatch)")
		}
	} else if !api.IsCode(err, api.CodeNotFound) {
		return nil, err
	}
	in.Digest = ""
	cur.Digest = ""
	next := cur
	if in.Keyboard != "" {
		next.Keyboard = in.Keyboard
	}
	if in.Console != "" {
		next.Console = in.Console
	}
	if in.MACPrefix != "" {
		next.MACPrefix = in.MACPrefix
	}
	if in.NextID != nil {
		next.NextID = in.NextID
	}
	if in.TagStyle != nil {
		next.TagStyle = in.TagStyle
	}
	if in.EmailFrom != "" {
		next.EmailFrom = in.EmailFrom
	}
	a, _ := json.Marshal(cur)
	b, _ := json.Marshal(next)
	if string(a) == string(b) && expect != store.MustNotExist {
		next.Digest = api.Digest(expect)
		return next, nil
	}
	rev, err := m.deps.Store.Put(ctx, store.KeyClusterOptions, b, expect)
	if err != nil {
		return nil, err
	}
	next.Digest = api.Digest(rev)
	return next, nil
}
