// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package system

import (
	"net/url"
	"strconv"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/auth"
	"archmox.dev/archmox/internal/server"
	"archmox.dev/archmox/internal/tasks"
)

// taskRoutes serves the node-local task API (OpenAPI tag "nodes").
// Callers see their own tasks; Sys.Audit on /nodes/{node} shows all tasks
// and Sys.Modify there allows stopping other users' tasks.
func (m *Module) taskRoutes(r server.Router) {
	if m.deps == nil || m.deps.Tasks == nil {
		server.Logger(m.deps).Warn("task manager not configured; task routes disabled")
		return
	}
	r.Add(server.Route{
		Method: "GET", Pattern: "/nodes/{node}/tasks", NodeLocal: true,
		Summary: "list tasks of the node (newest first)",
		Handler: m.listTasks,
	})
	r.Add(server.Route{
		Method: "GET", Pattern: "/nodes/{node}/tasks/{upid}/status", NodeLocal: true,
		Summary: "task status",
		Handler: func(req *server.Request) (any, error) { return m.ownedTask(req, auth.SysAudit) },
	})
	r.Add(server.Route{
		Method: "GET", Pattern: "/nodes/{node}/tasks/{upid}/log", NodeLocal: true,
		Summary: "task log lines",
		Handler: m.taskLog,
	})
	r.Add(server.Route{
		Method: "DELETE", Pattern: "/nodes/{node}/tasks/{upid}", NodeLocal: true,
		Summary: "abort a running task",
		Handler: func(req *server.Request) (any, error) {
			t, err := m.ownedTask(req, auth.SysModify)
			if err != nil {
				return nil, err
			}
			return nil, m.deps.Tasks.Stop(req.Context(), t.UPID)
		},
	})
}

// ownedTask loads {upid} and checks that the caller owns it or has priv on
// /nodes/{node}.
func (m *Module) ownedTask(req *server.Request, priv auth.Priv) (api.Task, error) {
	t, err := m.deps.Tasks.Get(req.Context(), api.UPID(req.PathValue("upid")))
	if err != nil {
		return api.Task{}, err
	}
	if t.User != req.Principal.ID() {
		if err := req.Check("/nodes/"+req.Node, priv); err != nil {
			return api.Task{}, err
		}
	}
	return t, nil
}

func (m *Module) taskLog(req *server.Request) (any, error) {
	t, err := m.ownedTask(req, auth.SysAudit)
	if err != nil {
		return nil, err
	}
	q := req.HTTP.URL.Query()
	start, err := intParam(q, "start", 0)
	if err != nil {
		return nil, err
	}
	limit, err := intParam(q, "limit", 500)
	if err != nil {
		return nil, err
	}
	lines, total, err := m.deps.Tasks.Log(req.Context(), t.UPID, start, limit)
	if err != nil {
		return nil, err
	}
	return api.TaskLog{Total: total, Lines: lines}, nil
}

func (m *Module) listTasks(req *server.Request) (any, error) {
	q := req.HTTP.URL.Query()
	f := tasks.ListFilter{Type: q.Get("typefilter"), VMID: q.Get("vmid"), User: q.Get("userfilter")}
	var err error
	if f.Start, err = intParam(q, "start", 0); err != nil {
		return nil, err
	}
	if f.Limit, err = intParam(q, "limit", 50); err != nil {
		return nil, err
	}
	if v := q.Get("running"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return nil, api.BadRequest("invalid running=%q", v)
		}
		f.Running = &b
	}
	if v := q.Get("since"); v != "" {
		if f.Since, err = strconv.ParseInt(v, 10, 64); err != nil {
			return nil, api.BadRequest("invalid since=%q", v)
		}
	}
	if req.Check("/nodes/"+req.Node, auth.SysAudit) != nil {
		if f.User != "" && f.User != req.Principal.ID() {
			return []api.Task{}, nil
		}
		f.User = req.Principal.ID()
	}
	list, _, err := m.deps.Tasks.List(req.Context(), f)
	if err != nil {
		return nil, err
	}
	if list == nil {
		list = []api.Task{}
	}
	return list, nil
}

func intParam(q url.Values, name string, def int) (int, error) {
	v := q.Get(name)
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		return 0, api.BadRequest("invalid %s=%q", name, v)
	}
	return n, nil
}
