// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

// Package apply is the declarative reconciliation engine behind
// POST /api/v1/apply, `archmox apply -f`, the `resources:` section of
// archmox.yaml and the Ansible modules. Engine owned by WP-core; each
// resource kind is reconciled by the module that owns it.
//
// Rules every Reconciler must follow:
//   - Idempotent: applying the same desired state twice yields only "noop".
//   - Only fields present in the desired object are compared/changed
//     (zero values mean "unspecified" unless the kind documents otherwise).
//   - Never delete a resource unless prune is set AND its managed_by equals
//     the request owner.
//   - Plan must have no side effects.
package apply

import (
	"context"
	"encoding/json"
	"sort"
	"sync"

	"archmox.dev/archmox/internal/api"
)

// Kind order: lower Order is planned/applied first (storage and networks
// before guests that reference them; deletes run in reverse order).
type Reconciler interface {
	Kind() string // storage | network | user | group | role | acl | vm | ct | backup_job
	Order() int
	// Plan computes changes for desired (JSON objects of the kind's API type).
	Plan(ctx context.Context, desired []json.RawMessage, owner string, prune bool) ([]api.ApplyChange, error)
	// Apply executes the planned changes. Long-running work may block; the
	// engine runs Apply inside an "apply" task and passes its logger.
	Apply(ctx context.Context, changes []api.ApplyChange, desired []json.RawMessage, owner string, logf func(string, ...any)) error
}

// Order constants.
const (
	OrderAccess  = 10 // roles, groups, users, acl
	OrderStorage = 20
	OrderNetwork = 30
	OrderGuests  = 50
	OrderJobs    = 70
)

type Registry struct {
	mu sync.RWMutex
	rs map[string]Reconciler
}

func NewRegistry() *Registry { return &Registry{rs: map[string]Reconciler{}} }

// Register is called by modules in Init.
func (r *Registry) Register(rc Reconciler) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.rs[rc.Kind()] = rc
}

func (r *Registry) Get(kind string) (Reconciler, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	rc, ok := r.rs[kind]
	return rc, ok
}

// Ordered returns reconcilers sorted by Order.
func (r *Registry) Ordered() []Reconciler {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]Reconciler, 0, len(r.rs))
	for _, rc := range r.rs {
		out = append(out, rc)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Order() < out[j].Order() })
	return out
}
