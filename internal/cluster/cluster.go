// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

// Package cluster: membership, Tailscale discovery, join handshake, the
// Raft-replicated store and API forwarding. Owned by WP-cluster.
// Design: docs/ARCHITECTURE.md §7.
//
// Layout:
//
//	fsm.go        raft FSM: map[key]Entry with a store-wide revision, JSON-lines snapshots
//	store.go      store.Store over raft (leader apply, follower write forwarding, read barrier)
//	pki.go        node identity (node.json), cluster CA, node certificates, CSRs
//	transport.go  the cluster port: one TLS listener, ALPN mux (raft stream / peer HTTP), clients
//	node.go       Node: Open/Close, raft lifecycle, member records, Status/Members
//	discovery.go  LocalAPI status + whois + hello, the pending list, reject/unreject, auto-accept
//	join.go       join offer / secret / CSR handshake, invitations, switching raft to a new cluster
//	members.go    liveness probes, voter rebalancing, removal, standalone recovery
//	forward.go    API forwarding to other members, fan-out, forwarded-principal trust
//	vmid.go       cluster-wide VMID allocation
//	peerapi.go    the /peer/v1 HTTP endpoints
//	module.go     the server.Module (/cluster routes)
package cluster

import (
	"context"
	"net/http"
	"sync/atomic"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/auth"
)

// Service is the consumer contract used by the server (forwarding), vm/ct
// (VMID allocation) and the UI endpoints.
type Service interface {
	LocalName() string
	LocalID() string
	Status(ctx context.Context) (api.ClusterStatus, error)
	Members(ctx context.Context) ([]api.ClusterNode, error)
	IsMember(node string) bool
	Pending(ctx context.Context, includeRejected bool) ([]api.PendingNode, error)
	// Accept starts the join of a pending node (task "clusterjoin").
	Accept(ctx context.Context, id string, user string) (api.UPID, error)
	Reject(ctx context.Context, id string) error
	Remove(ctx context.Context, node string, force bool) error
	// Invitations received by this node (candidate side).
	Invitations(ctx context.Context) ([]api.Invitation, error)
	RespondInvitation(ctx context.Context, id string, accept bool) error
	// AllocVMID reserves a VMID cluster-wide. want == 0 picks the next free
	// ID in the node's vmid_range. Fails with CodeConflict if taken.
	AllocVMID(ctx context.Context, want api.VMID, typ api.GuestType, name, node string) (api.VMID, error)
	ReleaseVMID(ctx context.Context, vmid api.VMID) error
	// Forward proxies an authenticated API request to another member over
	// the cluster port (mTLS) with the principal attached (server.Forward hook).
	Forward(w http.ResponseWriter, r *http.Request, node string, p auth.Principal)
}

var _ Service = (*Node)(nil)

// serviceProxy is the Service handed out before the Node exists (main.go
// reads Module.Service() before Init). Calls before Init fail with 503.
type serviceProxy struct {
	n atomic.Pointer[Node]
}

var _ Service = (*serviceProxy)(nil)

func (p *serviceProxy) set(n *Node) { p.n.Store(n) }
func (p *serviceProxy) node() *Node { return p.n.Load() }

var errNoNode = api.Unavailable("cluster service not available on this node")

func (p *serviceProxy) LocalName() string {
	if n := p.node(); n != nil {
		return n.LocalName()
	}
	return ""
}

func (p *serviceProxy) LocalID() string {
	if n := p.node(); n != nil {
		return n.LocalID()
	}
	return ""
}

func (p *serviceProxy) Status(ctx context.Context) (api.ClusterStatus, error) {
	if n := p.node(); n != nil {
		return n.Status(ctx)
	}
	return api.ClusterStatus{}, errNoNode
}

func (p *serviceProxy) Members(ctx context.Context) ([]api.ClusterNode, error) {
	if n := p.node(); n != nil {
		return n.Members(ctx)
	}
	return nil, errNoNode
}

func (p *serviceProxy) IsMember(node string) bool {
	if n := p.node(); n != nil {
		return n.IsMember(node)
	}
	return false
}

func (p *serviceProxy) Pending(ctx context.Context, all bool) ([]api.PendingNode, error) {
	if n := p.node(); n != nil {
		return n.Pending(ctx, all)
	}
	return nil, errNoNode
}

func (p *serviceProxy) Accept(ctx context.Context, id, user string) (api.UPID, error) {
	if n := p.node(); n != nil {
		return n.Accept(ctx, id, user)
	}
	return "", errNoNode
}

func (p *serviceProxy) Reject(ctx context.Context, id string) error {
	if n := p.node(); n != nil {
		return n.Reject(ctx, id)
	}
	return errNoNode
}

func (p *serviceProxy) Remove(ctx context.Context, node string, force bool) error {
	if n := p.node(); n != nil {
		return n.Remove(ctx, node, force)
	}
	return errNoNode
}

func (p *serviceProxy) Invitations(ctx context.Context) ([]api.Invitation, error) {
	if n := p.node(); n != nil {
		return n.Invitations(ctx)
	}
	return nil, errNoNode
}

func (p *serviceProxy) RespondInvitation(ctx context.Context, id string, accept bool) error {
	if n := p.node(); n != nil {
		return n.RespondInvitation(ctx, id, accept)
	}
	return errNoNode
}

func (p *serviceProxy) AllocVMID(ctx context.Context, want api.VMID, typ api.GuestType, name, node string) (api.VMID, error) {
	if n := p.node(); n != nil {
		return n.AllocVMID(ctx, want, typ, name, node)
	}
	return 0, errNoNode
}

func (p *serviceProxy) ReleaseVMID(ctx context.Context, vmid api.VMID) error {
	if n := p.node(); n != nil {
		return n.ReleaseVMID(ctx, vmid)
	}
	return errNoNode
}

func (p *serviceProxy) Forward(w http.ResponseWriter, r *http.Request, node string, pr auth.Principal) {
	if n := p.node(); n != nil {
		n.Forward(w, r, node, pr)
		return
	}
	writeProblem(w, errNoNode)
}
