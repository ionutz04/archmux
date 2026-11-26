// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

// Package server hosts the privileged daemon's HTTP API on the unix socket
// and the cluster port. Owned by WP-core.
//
// CONTRACT for feature modules: implement Module, declare routes with a
// Perm, return values or *api.Error from handlers. Routing, authentication,
// RBAC, node forwarding, JSON encoding, problem+json errors and 202 task
// responses are done here, not in modules.
package server

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/apply"
	"archmox.dev/archmox/internal/auth"
	"archmox.dev/archmox/internal/config"
	"archmox.dev/archmox/internal/events"
	"archmox.dev/archmox/internal/store"
	"archmox.dev/archmox/internal/tasks"
)

// Deps are the shared services handed to every module's Init.
type Deps struct {
	Config *config.Config
	Node   string // local node name
	Store  store.Store
	Tasks  tasks.Manager
	Events events.Bus
	RBAC   auth.Checker
	Apply  *apply.Registry
	Log    *slog.Logger
	// API is the complete API handler (routes under Prefix). The server
	// sets it before any module Init runs, so a module that owns another
	// listener (the cluster peer port, WP-cluster) can serve forwarded
	// API requests in-process with the same auth, RBAC and encoding.
	API http.Handler
}

// Module is a feature area (vm, ct, storage, network, cluster, access, ...).
type Module interface {
	Name() string
	// Init wires dependencies and validates host prerequisites. It must not
	// block; failing Init on a missing optional dependency (lxc not
	// installed) should log and disable the module's routes instead.
	Init(ctx context.Context, d *Deps) error
	Routes(r Router)
	// Start launches background loops (event watchers, collectors). Returns quickly.
	Start(ctx context.Context) error
	Stop(ctx context.Context) error
}

// Handler returns a JSON-encodable value (200), an api.TaskRef (202), nil (204)
// or an error (*api.Error rendered as problem+json; other errors as 500).
type Handler func(r *Request) (any, error)

// Perm declares the permission a route needs. Path is an ACL path template
// whose {placeholders} are filled from the route's path values, e.g.
// "/vms/{vmid}". Empty Privs = any authenticated principal.
// Handlers needing finer checks (e.g. NIC network -> Network.Use on
// /network/{node}/{id}) call r.Check themselves.
type Perm struct {
	Path  string
	Privs []auth.Priv
	Any   bool
	// RootOnly restricts to root@pam (e.g. adoption of host resources, host shell).
	RootOnly bool
}

type Route struct {
	Method  string // GET POST PUT DELETE
	Pattern string // relative to /api/v1, ServeMux syntax: "/nodes/{node}/qemu/{vmid}/status/start"
	Perm    Perm
	Handler Handler
	// NodeLocal: when the {node} path value names another member, the server
	// forwards the request there (cluster port, mTLS) before Perm/Handler run.
	NodeLocal bool
	// Raw: the handler writes the response itself (WebSocket upgrade, SSE, file download).
	Raw bool
	// Summary is used for the generated route list / docs drift check.
	Summary string
	// Public routes run without a valid credential (login, realm list).
	// Authentication is still attempted; on failure the handler sees an
	// empty Principal (UserID == "").
	Public bool
}

// Reloader is implemented by modules that react to a configuration reload
// (SIGHUP / `systemctl reload archmoxd`). cfg is the newly loaded and
// validated config. Deps.Config is NOT swapped (other goroutines read it
// without locks); a module that supports reload keeps its own copy of the
// settings it re-reads. Node-local keys (paths, listen, node) need a restart.
type Reloader interface {
	Reload(ctx context.Context, cfg *config.Config) error
}

type Router interface {
	Add(rt Route)
}

// Request is passed to handlers.
type Request struct {
	HTTP      *http.Request
	W         http.ResponseWriter // always set; only Raw handlers may write to it
	Principal auth.Principal
	Node      string // local node name
	rbac      auth.Checker
}

func NewRequest(w http.ResponseWriter, r *http.Request, p auth.Principal, node string, rbac auth.Checker) *Request {
	return &Request{HTTP: r, W: w, Principal: p, Node: node, rbac: rbac}
}

func (r *Request) Context() context.Context { return r.HTTP.Context() }

func (r *Request) PathValue(name string) string { return r.HTTP.PathValue(name) }

// VMID parses the {vmid} path value.
func (r *Request) VMID() (api.VMID, error) { return api.ParseVMID(r.HTTP.PathValue("vmid")) }

// Decode reads a JSON body, rejecting unknown fields.
func (r *Request) Decode(v any) error {
	dec := json.NewDecoder(http.MaxBytesReader(r.W, r.HTTP.Body, 8<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return api.BadRequest("invalid JSON body: %v", err)
	}
	return nil
}

// Check performs an extra permission check inside a handler.
func (r *Request) Check(path string, privs ...auth.Priv) error {
	if r.rbac == nil {
		return api.Forbidden("no RBAC checker")
	}
	return r.rbac.Check(r.Context(), r.Principal, path, privs, false)
}
