// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package apply

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/auth"
)

// listKinds maps the list keys of api.ApplyRequest to reconciler kinds.
var listKinds = map[string]string{
	"storages":    "storage",
	"networks":    "network",
	"users":       "user",
	"groups":      "group",
	"roles":       "role",
	"acl":         "acl",
	"vms":         "vm",
	"cts":         "ct",
	"backup_jobs": "backup_job",
	"pools":       "pool",
}

// Request is a parsed apply request. Desired objects are kept as the raw
// JSON the caller sent, so reconcilers can tell an omitted field
// ("leave unchanged") from an explicit zero value.
type Request struct {
	DryRun bool
	Prune  bool
	Owner  string
	// Desired holds the objects per kind, in request order.
	Desired map[string][]json.RawMessage
	// SkipMissing drops kinds without a registered reconciler instead of
	// failing (used for the config file at startup, when an optional
	// module is unavailable). Plan.Skipped lists them.
	SkipMissing bool
}

// ParseRequest validates raw against api.ApplyRequest (unknown fields are
// rejected) and splits it per kind.
func ParseRequest(raw []byte) (*Request, error) {
	var typed api.ApplyRequest
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&typed); err != nil {
		return nil, api.BadRequest("invalid apply request: %v", err)
	}
	var lists map[string]json.RawMessage
	if err := json.Unmarshal(raw, &lists); err != nil {
		return nil, api.BadRequest("invalid apply request: %v", err)
	}
	req := &Request{DryRun: typed.DryRun, Prune: typed.Prune, Owner: typed.Owner, Desired: map[string][]json.RawMessage{}}
	for key, kind := range listKinds {
		v, ok := lists[key]
		if !ok || bytes.Equal(bytes.TrimSpace(v), []byte("null")) {
			continue
		}
		var items []json.RawMessage
		if err := json.Unmarshal(v, &items); err != nil {
			return nil, api.BadRequest("%s: %v", key, err)
		}
		for i, it := range items {
			if t := bytes.TrimSpace(it); len(t) == 0 || t[0] != '{' {
				return nil, api.BadRequest("%s[%d]: must be an object", key, i)
			}
		}
		if len(items) > 0 {
			req.Desired[kind] = items
		}
	}
	if req.Prune && req.Owner == "" {
		return nil, api.BadRequest("prune requires a non-empty owner (objects created through the plain API are never pruned)")
	}
	if strings.ContainsAny(req.Owner, " \t\n") {
		return nil, api.BadRequest("invalid owner %q", req.Owner)
	}
	return req, nil
}

// Plan is the result of planning a Request.
type Plan struct {
	Request *Request
	Changes []api.ApplyChange
	// Skipped lists kinds dropped because of Request.SkipMissing.
	Skipped []string
	byKind  map[string][]api.ApplyChange
	recs    []Reconciler
}

// Changed reports whether any change is not a noop.
func (p *Plan) Changed() bool {
	for _, c := range p.Changes {
		if c.Action != ActionNoop {
			return true
		}
	}
	return false
}

// Result builds the API result (without UPID).
func (p *Plan) Result() api.ApplyResult {
	ch := p.Changes
	if ch == nil {
		ch = []api.ApplyChange{}
	}
	return api.ApplyResult{Changed: p.Changed(), Changes: ch}
}

// Actions of api.ApplyChange.
const (
	ActionCreate = "create"
	ActionUpdate = "update"
	ActionDelete = "delete"
	ActionNoop   = "noop"
)

// Plan asks every reconciler for its changes, in Order(). It has no side
// effects. A kind with desired objects but no registered reconciler is an
// error (the owning module is not available on this build/host).
func (r *Registry) Plan(ctx context.Context, req *Request) (*Plan, error) {
	recs := r.Ordered()
	known := map[string]bool{}
	for _, rc := range recs {
		known[rc.Kind()] = true
	}
	var missing []string
	for kind := range req.Desired {
		if !known[kind] {
			missing = append(missing, kind)
		}
	}
	sort.Strings(missing)
	if len(missing) > 0 && !req.SkipMissing {
		return nil, api.NotSupported("no reconciler for kind(s) %s on this node (module not available)", strings.Join(missing, ", "))
	}
	p := &Plan{Request: req, byKind: map[string][]api.ApplyChange{}, recs: recs, Skipped: missing}
	for _, rc := range recs {
		desired := req.Desired[rc.Kind()]
		if len(desired) == 0 && !req.Prune {
			continue
		}
		changes, err := rc.Plan(ctx, desired, req.Owner, req.Prune)
		if err != nil {
			return nil, fmt.Errorf("plan %s: %w", rc.Kind(), err)
		}
		for i := range changes {
			if changes[i].Kind == "" {
				changes[i].Kind = rc.Kind()
			}
		}
		p.byKind[rc.Kind()] = changes
		p.Changes = append(p.Changes, changes...)
	}
	return p, nil
}

// Execute applies the plan: creates and updates in Order(), then deletes
// in reverse Order() (guests go before the storages and networks they use).
func (p *Plan) Execute(ctx context.Context, logf func(string, ...any)) error {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	run := func(rc Reconciler, del bool) error {
		var sel []api.ApplyChange
		for _, c := range p.byKind[rc.Kind()] {
			if c.Action == ActionNoop || (c.Action == ActionDelete) != del {
				continue
			}
			sel = append(sel, c)
		}
		if len(sel) == 0 {
			return nil
		}
		for _, c := range sel {
			logf("%s %s %s", c.Action, c.Kind, c.ID)
		}
		if err := rc.Apply(ctx, sel, p.Request.Desired[rc.Kind()], p.Request.Owner, logf); err != nil {
			return fmt.Errorf("apply %s: %w", rc.Kind(), err)
		}
		return nil
	}
	for _, rc := range p.recs {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := run(rc, false); err != nil {
			return err
		}
	}
	for i := len(p.recs) - 1; i >= 0; i-- {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := run(p.recs[i], true); err != nil {
			return err
		}
	}
	return nil
}

// PermReq is one permission an apply change needs.
type PermReq struct {
	Path  string
	Privs []auth.Priv
}

// PermReconciler may be implemented by a Reconciler to declare the
// permissions a change needs (all must pass). desired is the kind's full
// desired list, for checks that depend on the object's content (pool
// members, a NIC's network). Without it DefaultPerm is used.
type PermReconciler interface {
	Perms(c api.ApplyChange, desired []json.RawMessage) []PermReq
}

// DefaultPerm returns the permission an apply change needs when its
// reconciler does not implement PermReconciler.
func DefaultPerm(c api.ApplyChange) (string, []auth.Priv) {
	switch c.Kind {
	case "storage":
		return "/storage/" + c.ID, []auth.Priv{auth.DatastoreAllocate}
	case "network":
		// IDs are "<node>/<id>" for node-scoped networks.
		return "/network/" + c.ID, []auth.Priv{auth.NetworkModify}
	case "user":
		return "/access", []auth.Priv{auth.UserModify}
	case "group":
		return "/access/groups/" + c.ID, []auth.Priv{auth.GroupAllocate}
	case "role", "acl":
		return "/access", []auth.Priv{auth.PermissionsModify}
	case "pool":
		return "/pool/" + c.ID, []auth.Priv{auth.PoolAllocate}
	case "vm", "ct":
		return "/vms/" + c.ID, []auth.Priv{auth.VMAllocate}
	default:
		return "/", []auth.Priv{auth.SysModify}
	}
}

// CheckPerms verifies that check accepts every non-noop change.
func (p *Plan) CheckPerms(check func(path string, privs []auth.Priv) error) error {
	recOf := map[string]Reconciler{}
	for _, rc := range p.recs {
		recOf[rc.Kind()] = rc
	}
	for _, c := range p.Changes {
		if c.Action == ActionNoop {
			continue
		}
		path, privs := DefaultPerm(c)
		reqs := []PermReq{{Path: path, Privs: privs}}
		if pr, ok := recOf[c.Kind].(PermReconciler); ok {
			reqs = pr.Perms(c, p.Request.Desired[c.Kind])
		}
		for _, rq := range reqs {
			if err := check(rq.Path, rq.Privs); err != nil {
				return api.Forbidden("%s %s %s: %v", c.Action, c.Kind, c.ID, api.AsError(err).Detail)
			}
		}
	}
	return nil
}
