// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

// Package cluster: membership, Tailscale discovery, join handshake, the
// Raft-replicated store and API forwarding. Owned by WP-cluster.
// Design: docs/ARCHITECTURE.md §7.
package cluster

import (
	"context"
	"log/slog"
	"net/http"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/auth"
	"archmox.dev/archmox/internal/config"
	"archmox.dev/archmox/internal/store"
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

// OpenStore opens the replicated store under <state_dir>/cluster. On first
// start it bootstraps a single-voter Raft cluster with a fresh cluster ID.
//
// TODO(WP-cluster): hashicorp/raft + raft-boltdb; the skeleton returns an
// in-memory store so the daemon runs.
func OpenStore(ctx context.Context, cfg *config.Config, log *slog.Logger) (store.Store, error) {
	log.Warn("cluster store not implemented; using in-memory store (data is lost on restart)")
	return store.NewMemory(), nil
}
