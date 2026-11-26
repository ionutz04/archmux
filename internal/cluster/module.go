// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package cluster

import (
	"context"
	"net/http"
	"strconv"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/auth"
	"archmox.dev/archmox/internal/server"
	"archmox.dev/archmox/internal/tasks"
)

// Module serves /cluster/... (members, discovery, pending, invitations) and
// runs discovery and the peer listener on the cluster port.
//
// The Node itself is created by OpenStore (cmd/archmoxd) before the server
// exists; Init finds it behind Deps.Store. When the store is not a cluster
// Store (routes listing, tests with store.NewMemory), the routes are still
// registered and answer 503 unavailable.
type Module struct {
	server.NopModule
	svc  *serviceProxy
	deps *server.Deps
}

func NewModule() *Module {
	return &Module{NopModule: server.NopModule{ModName: "cluster"}, svc: &serviceProxy{}}
}

// Service returns the cluster service. It is usable from construction on
// (main.go reads it before Init) and delegates to the Node once Init ran.
func (m *Module) Service() Service { return m.svc }

// Node returns the cluster node (nil before Init or without a cluster store).
func (m *Module) Node() *Node { return m.svc.node() }

func (m *Module) Init(_ context.Context, d *server.Deps) error {
	m.deps = d
	st, ok := d.Store.(*Store)
	if !ok {
		server.Logger(d).Warn("cluster: store is not the raft store; cluster routes disabled")
		return nil
	}
	n := st.Node()
	n.attach(d)
	m.svc.set(n)
	return nil
}

func (m *Module) Start(ctx context.Context) error {
	if n := m.Node(); n != nil {
		return n.Start(ctx)
	}
	return nil
}

func (m *Module) Stop(context.Context) error {
	if n := m.Node(); n != nil {
		n.Close()
	}
	return nil
}

func (m *Module) node() (*Node, error) {
	n := m.Node()
	if n == nil {
		return nil, api.Unavailable("cluster service not available on this node")
	}
	return n, nil
}

func (m *Module) Routes(r server.Router) {
	audit := server.Perm{Path: "/cluster", Privs: []auth.Priv{auth.ClusterAudit}}
	modify := server.Perm{Path: "/cluster", Privs: []auth.Priv{auth.ClusterModify}}

	r.Add(server.Route{Method: "GET", Pattern: "/cluster/status", Summary: "cluster status (members, leader, quorum)",
		Handler: func(req *server.Request) (any, error) {
			n, err := m.node()
			if err != nil {
				return nil, err
			}
			return n.Status(req.Context())
		}})
	r.Add(server.Route{Method: "GET", Pattern: "/cluster/nodes", Summary: "cluster members",
		Handler: func(req *server.Request) (any, error) {
			n, err := m.node()
			if err != nil {
				return nil, err
			}
			return n.Members(req.Context())
		}})
	r.Add(server.Route{Method: "DELETE", Pattern: "/cluster/nodes/{node}", Perm: modify, Summary: "remove a member (task clusterremove)",
		Handler: func(req *server.Request) (any, error) {
			n, err := m.node()
			if err != nil {
				return nil, err
			}
			node := req.PathValue("node")
			force := boolQuery(req.HTTP, "force")
			if !n.IsMember(node) {
				return nil, api.NotFound("node %s is not a cluster member", node)
			}
			upid, err := m.deps.Tasks.Start(req.Context(), tasks.Spec{Type: "clusterremove", ID: node, User: req.Principal.ID()},
				func(ctx context.Context, log tasks.Logger) error {
					log.Printf("removing node %s from the cluster (force=%v)", node, force)
					if err := n.Remove(ctx, node, force); err != nil {
						return err
					}
					log.Printf("node %s removed", node)
					return nil
				})
			if err != nil {
				return nil, err
			}
			return api.TaskRef{UPID: upid}, nil
		}})
	r.Add(server.Route{Method: "GET", Pattern: "/cluster/pending", Perm: audit, Summary: "discovered candidate nodes",
		Handler: func(req *server.Request) (any, error) {
			n, err := m.node()
			if err != nil {
				return nil, err
			}
			list, err := n.Pending(req.Context(), boolQuery(req.HTTP, "all"))
			if list == nil {
				list = []api.PendingNode{}
			}
			return list, err
		}})
	r.Add(server.Route{Method: "POST", Pattern: "/cluster/pending/{id}/accept", Perm: modify, Summary: "accept a pending node (task clusterjoin)",
		Handler: func(req *server.Request) (any, error) {
			n, err := m.node()
			if err != nil {
				return nil, err
			}
			var body struct {
				Role string `json:"role"`
			}
			if req.HTTP.ContentLength != 0 && req.HTTP.Body != nil {
				if err := req.Decode(&body); err != nil {
					return nil, err
				}
			}
			upid, err := n.AcceptRole(req.Context(), req.PathValue("id"), req.Principal.ID(), body.Role)
			if err != nil {
				return nil, err
			}
			return api.TaskRef{UPID: upid}, nil
		}})
	r.Add(server.Route{Method: "POST", Pattern: "/cluster/pending/{id}/reject", Perm: modify, Summary: "reject a pending node",
		Handler: func(req *server.Request) (any, error) {
			n, err := m.node()
			if err != nil {
				return nil, err
			}
			return nil, n.Reject(req.Context(), req.PathValue("id"))
		}})
	r.Add(server.Route{Method: "DELETE", Pattern: "/cluster/pending/{id}/reject", Perm: modify, Summary: "remove a rejection",
		Handler: func(req *server.Request) (any, error) {
			n, err := m.node()
			if err != nil {
				return nil, err
			}
			return nil, n.Unreject(req.Context(), req.PathValue("id"))
		}})
	r.Add(server.Route{Method: "POST", Pattern: "/cluster/discovery/scan", Perm: audit, Summary: "run one discovery round now",
		Handler: func(req *server.Request) (any, error) {
			n, err := m.node()
			if err != nil {
				return nil, err
			}
			list, err := n.Scan(req.Context())
			if list == nil {
				list = []api.PendingNode{}
			}
			return list, err
		}})
	r.Add(server.Route{Method: "GET", Pattern: "/cluster/invitations", Perm: audit, Summary: "join offers received by this node awaiting consent",
		Handler: func(req *server.Request) (any, error) {
			n, err := m.node()
			if err != nil {
				return nil, err
			}
			return n.Invitations(req.Context())
		}})
	r.Add(server.Route{Method: "POST", Pattern: "/cluster/invitations/{id}/{decision}", Perm: modify, Summary: "accept (task clusterjoin) or decline an invitation",
		Handler: func(req *server.Request) (any, error) {
			n, err := m.node()
			if err != nil {
				return nil, err
			}
			switch req.PathValue("decision") {
			case "accept":
				upid, err := n.RespondInvitationTask(req.Context(), req.PathValue("id"), true, req.Principal.ID())
				if err != nil {
					return nil, err
				}
				return api.TaskRef{UPID: upid}, nil
			case "decline":
				_, err := n.RespondInvitationTask(req.Context(), req.PathValue("id"), false, req.Principal.ID())
				return nil, err
			default:
				return nil, api.BadRequest("decision must be accept or decline")
			}
		}})
	r.Add(server.Route{Method: "GET", Pattern: "/cluster/nextid", Perm: server.Perm{Path: "/vms", Privs: []auth.Priv{auth.VMAllocate}}, Summary: "next free VMID",
		Handler: func(req *server.Request) (any, error) {
			n, err := m.node()
			if err != nil {
				return nil, err
			}
			if q := req.HTTP.URL.Query().Get("vmid"); q != "" {
				vmid, err := api.ParseVMID(q)
				if err != nil {
					return nil, err
				}
				free, err := n.vmidFree(req.Context(), vmid)
				if err != nil {
					return nil, err
				}
				if !free {
					return nil, api.Conflict("vmid %d is already in use", vmid)
				}
				return map[string]api.VMID{"vmid": vmid}, nil
			}
			n.vmidMu.Lock()
			defer n.vmidMu.Unlock()
			vmid, err := n.nextFreeVMID(req.Context())
			if err != nil {
				return nil, err
			}
			return map[string]api.VMID{"vmid": vmid}, nil
		}})
	r.Add(server.Route{Method: "POST", Pattern: "/cluster/recover", Perm: server.Perm{RootOnly: true}, Summary: "recover this node as a standalone cluster (root only)",
		Handler: func(req *server.Request) (any, error) {
			n, err := m.node()
			if err != nil {
				return nil, err
			}
			var body struct {
				Standalone bool   `json:"standalone"`
				Confirm    string `json:"confirm"`
			}
			if err := req.Decode(&body); err != nil {
				return nil, err
			}
			if !body.Standalone {
				return nil, api.BadRequest("only standalone recovery is supported")
			}
			if body.Confirm != n.LocalName() {
				return nil, api.BadRequest("confirm must be the local node name %q", n.LocalName())
			}
			return nil, n.RecoverStandalone(req.Context())
		}})
}

func boolQuery(r *http.Request, name string) bool {
	v := r.URL.Query().Get(name)
	if v == "" {
		return false
	}
	b, err := strconv.ParseBool(v)
	return err == nil && b
}
