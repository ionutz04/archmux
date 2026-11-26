// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package access

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/apply"
	"archmox.dev/archmox/internal/auth"
	"archmox.dev/archmox/internal/store"
)

// Reconcilers for the declarative apply engine (kinds role, group, user,
// acl, pool). Planning validates syntax only; references between objects
// (a user's groups, an ACL's role and subject) are checked when applying,
// because they may be created by the same request (roles and groups are
// applied before users, users before ACL entries).

func (m *Module) reconcilers() []apply.Reconciler {
	return []apply.Reconciler{
		&keyedRec{m: m, kind: "role", order: apply.OrderAccess, idKey: "roleid", ops: roleOps{m}},
		&keyedRec{m: m, kind: "group", order: apply.OrderAccess + 1, idKey: "groupid", ops: groupOps{m}},
		&keyedRec{m: m, kind: "user", order: apply.OrderAccess + 2, idKey: "userid", ops: userOps{m}},
		&aclRec{m: m},
		&keyedRec{m: m, kind: "pool", order: apply.OrderAccess + 4, idKey: "poolid", ops: poolOps{m}},
	}
}

// current is an existing object as the reconciler compares it.
type current struct {
	view      any // API representation used for diffs
	managedBy string
	extra     any // kind-specific (e.g. userDoc with the hash)
}

type keyedOps interface {
	load(ctx context.Context) (map[string]current, error)
	// normalize canonicalizes a desired object (sorted lists, defaults).
	normalize(raw json.RawMessage) (json.RawMessage, error)
	validate(id string, raw json.RawMessage) error
	skip() []string
	// extraDiff reports differences the JSON diff can't see (passwords).
	extraDiff(cur current, raw json.RawMessage) map[string]string
	write(ctx context.Context, id string, cur *current, raw json.RawMessage, owner string) error
	remove(ctx context.Context, id string) error
	// protected objects are never pruned.
	protected(id string) bool
}

type keyedRec struct {
	m     *Module
	kind  string
	order int
	idKey string
	ops   keyedOps
}

// Perms: the default permission of the kind, plus for pools VM.Allocate /
// Datastore.Allocate on every member listed (putting a guest into a pool
// extends the pool's ACL to it).
func (r *keyedRec) Perms(c api.ApplyChange, desired []json.RawMessage) []apply.PermReq {
	path, privs := apply.DefaultPerm(c)
	out := []apply.PermReq{{Path: path, Privs: privs}}
	if r.kind != "pool" || c.Action == apply.ActionDelete {
		return out
	}
	for _, raw := range desired {
		var p api.Pool
		if json.Unmarshal(raw, &p) != nil || p.PoolID != c.ID {
			continue
		}
		for _, v := range p.VMs {
			out = append(out, apply.PermReq{Path: "/vms/" + v.String(), Privs: []auth.Priv{auth.VMAllocate}})
		}
		for _, s := range p.Storage {
			out = append(out, apply.PermReq{Path: "/storage/" + s, Privs: []auth.Priv{auth.DatastoreAllocate}})
		}
	}
	return out
}

func (r *keyedRec) Kind() string { return r.kind }
func (r *keyedRec) Order() int   { return r.order }

func (r *keyedRec) desired(desired []json.RawMessage) ([]string, map[string]json.RawMessage, error) {
	var ids []string
	byID := map[string]json.RawMessage{}
	for i, raw := range desired {
		var probe map[string]json.RawMessage
		if err := json.Unmarshal(raw, &probe); err != nil {
			return nil, nil, api.BadRequest("%ss[%d]: %v", r.kind, i, err)
		}
		var id string
		if err := json.Unmarshal(probe[r.idKey], &id); err != nil || id == "" {
			return nil, nil, api.Validation(map[string]string{fmt.Sprintf("%ss[%d].%s", r.kind, i, r.idKey): "required"})
		}
		if _, dup := byID[id]; dup {
			return nil, nil, api.Validation(map[string]string{fmt.Sprintf("%ss[%d].%s", r.kind, i, r.idKey): "duplicate " + id})
		}
		norm, err := r.ops.normalize(raw)
		if err != nil {
			return nil, nil, err
		}
		if err := r.ops.validate(id, norm); err != nil {
			return nil, nil, err
		}
		ids = append(ids, id)
		byID[id] = norm
	}
	return ids, byID, nil
}

func (r *keyedRec) Plan(ctx context.Context, desired []json.RawMessage, owner string, prune bool) ([]api.ApplyChange, error) {
	ids, byID, err := r.desired(desired)
	if err != nil {
		return nil, err
	}
	have, err := r.ops.load(ctx)
	if err != nil {
		return nil, err
	}
	skip := append([]string{"digest", "managed_by", r.idKey}, r.ops.skip()...)
	var out []api.ApplyChange
	for _, id := range ids {
		raw := byID[id]
		cur, ok := have[id]
		if !ok {
			f, err := apply.Fields(raw, nil, skip...)
			if err != nil {
				return nil, err
			}
			out = append(out, api.ApplyChange{Kind: r.kind, ID: id, Action: apply.ActionCreate, Fields: f})
			continue
		}
		f, err := apply.Fields(raw, cur.view, skip...)
		if err != nil {
			return nil, err
		}
		for k, v := range r.ops.extraDiff(cur, raw) {
			f[k] = v
		}
		action := apply.ActionUpdate
		if len(f) == 0 {
			action, f = apply.ActionNoop, nil
		}
		out = append(out, api.ApplyChange{Kind: r.kind, ID: id, Action: action, Fields: f})
	}
	if prune && owner != "" {
		var gone []string
		for id, cur := range have {
			if _, want := byID[id]; !want && cur.managedBy == owner && !r.ops.protected(id) {
				gone = append(gone, id)
			}
		}
		sort.Strings(gone)
		for _, id := range gone {
			out = append(out, api.ApplyChange{Kind: r.kind, ID: id, Action: apply.ActionDelete})
		}
	}
	return out, nil
}

func (r *keyedRec) Apply(ctx context.Context, changes []api.ApplyChange, desired []json.RawMessage, owner string, logf func(string, ...any)) error {
	_, byID, err := r.desired(desired)
	if err != nil {
		return err
	}
	have, err := r.ops.load(ctx)
	if err != nil {
		return err
	}
	for _, c := range changes {
		switch c.Action {
		case apply.ActionDelete:
			cur, ok := have[c.ID]
			if !ok {
				continue
			}
			if cur.managedBy != owner || owner == "" {
				return api.Conflict("%s %s is no longer managed by %q; not deleting", r.kind, c.ID, owner)
			}
			if err := r.ops.remove(ctx, c.ID); err != nil && !api.IsCode(err, api.CodeNotFound) {
				return fmt.Errorf("%s %s: %w", r.kind, c.ID, err)
			}
		case apply.ActionCreate, apply.ActionUpdate:
			raw, ok := byID[c.ID]
			if !ok {
				return fmt.Errorf("%s %s: not in the desired state", r.kind, c.ID)
			}
			var cp *current
			if cur, ok := have[c.ID]; ok {
				cp = &cur
			}
			if err := r.ops.write(ctx, c.ID, cp, raw, owner); err != nil {
				return fmt.Errorf("%s %s: %w", r.kind, c.ID, err)
			}
		}
		if len(c.Fields) > 0 {
			logf("  %s %s: %s", r.kind, c.ID, strings.Join(apply.SortedKeys(c.Fields), ", "))
		}
	}
	return nil
}

// ownerFor decides managed_by on write: creations get owner; updates keep
// an existing owner and claim unowned objects.
func ownerFor(cur *current, owner string) string {
	if cur != nil && cur.managedBy != "" {
		return cur.managedBy
	}
	return owner
}

// normalizeLists sorts and de-duplicates the given string-array fields.
func normalizeLists(raw json.RawMessage, keys ...string) (json.RawMessage, error) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	for _, k := range keys {
		v, ok := m[k]
		if !ok {
			continue
		}
		var list []string
		if err := json.Unmarshal(v, &list); err != nil {
			continue // left to strict decoding to report
		}
		sort.Strings(list)
		list = slices.Compact(list)
		if list == nil {
			list = []string{}
		}
		m[k], _ = json.Marshal(list)
	}
	return json.Marshal(m)
}

func strictDecode(raw json.RawMessage, v any) error {
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return api.BadRequest("%v", err)
	}
	return nil
}

// ---------------------------------------------------------------- roles

type roleOps struct{ m *Module }

func (o roleOps) load(ctx context.Context) (map[string]current, error) {
	rs, err := o.m.customRoles(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string]current{}
	for id, r := range rs {
		out[id] = current{view: normRole(r), managedBy: r.ManagedBy}
	}
	return out, nil
}
func (roleOps) normalize(raw json.RawMessage) (json.RawMessage, error) {
	return normalizeLists(raw, "privs")
}
func (roleOps) validate(id string, raw json.RawMessage) error {
	if _, b := auth.BuiltinRoles[id]; b {
		return api.Validation(map[string]string{"roles": id + " is a built-in role"})
	}
	var r api.Role
	if err := strictDecode(raw, &r); err != nil {
		return err
	}
	return validateRole(r)
}
func (roleOps) skip() []string                                       { return []string{"builtin"} }
func (roleOps) extraDiff(current, json.RawMessage) map[string]string { return nil }
func (roleOps) protected(string) bool                                { return false }
func (o roleOps) write(ctx context.Context, id string, cur *current, raw json.RawMessage, owner string) error {
	var next api.Role
	var base any
	if cur != nil {
		base = cur.view
	}
	if err := apply.Overlay(base, raw, &next); err != nil {
		return err
	}
	next = normRole(next)
	next.ManagedBy = ownerFor(cur, owner)
	st, err := o.m.st()
	if err != nil {
		return err
	}
	_, err = putJSON(ctx, st, store.KeyRole(id), next, store.AnyRevision)
	return err
}
func (o roleOps) remove(ctx context.Context, id string) error { return o.m.removeRole(ctx, id) }

// ---------------------------------------------------------------- groups

type groupOps struct{ m *Module }

func (o groupOps) load(ctx context.Context) (map[string]current, error) {
	gs, _, err := o.m.listGroupDocs(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string]current{}
	for _, g := range gs {
		g.Members = nil
		out[g.GroupID] = current{view: g, managedBy: g.ManagedBy}
	}
	return out, nil
}
func (groupOps) normalize(raw json.RawMessage) (json.RawMessage, error) { return raw, nil }
func (groupOps) validate(id string, raw json.RawMessage) error {
	var g api.Group
	if err := strictDecode(raw, &g); err != nil {
		return err
	}
	if !groupIDRe(id) {
		return api.Validation(map[string]string{"groupid": "invalid group id " + id})
	}
	return nil
}
func (groupOps) skip() []string                                       { return []string{"members"} }
func (groupOps) extraDiff(current, json.RawMessage) map[string]string { return nil }
func (groupOps) protected(string) bool                                { return false }
func (o groupOps) write(ctx context.Context, id string, cur *current, raw json.RawMessage, owner string) error {
	var next api.Group
	var base any
	if cur != nil {
		base = cur.view
	}
	if err := apply.Overlay(base, raw, &next); err != nil {
		return err
	}
	next.Members = nil
	next.ManagedBy = ownerFor(cur, owner)
	st, err := o.m.st()
	if err != nil {
		return err
	}
	_, err = putJSON(ctx, st, store.KeyGroup(id), next, store.AnyRevision)
	return err
}
func (o groupOps) remove(ctx context.Context, id string) error { return o.m.removeGroup(ctx, id) }

// ---------------------------------------------------------------- users

type userOps struct{ m *Module }

func (o userOps) load(ctx context.Context) (map[string]current, error) {
	us, revs, err := o.m.listUsers(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string]current{}
	for i, u := range us {
		v := publicUser(u, revs[i])
		v.Digest = ""
		out[u.UserID] = current{view: v, managedBy: u.ManagedBy, extra: u}
	}
	return out, nil
}
func (userOps) normalize(raw json.RawMessage) (json.RawMessage, error) {
	return normalizeLists(raw, "groups")
}
func (userOps) validate(id string, raw json.RawMessage) error {
	var u api.User
	if err := strictDecode(raw, &u); err != nil {
		return err
	}
	return validateUser(u)
}
func (userOps) skip() []string { return []string{"password"} }
func (userOps) extraDiff(cur current, raw json.RawMessage) map[string]string {
	var in struct {
		Password string `json:"password"`
	}
	_ = json.Unmarshal(raw, &in)
	if in.Password == "" {
		return nil
	}
	if u, ok := cur.extra.(userDoc); ok && u.PasswordHash != "" && checkPassword(u.PasswordHash, in.Password) {
		return nil
	}
	return map[string]string{"password": "(redacted)"}
}
func (userOps) protected(id string) bool { return id == "root@pam" }
func (o userOps) write(ctx context.Context, id string, cur *current, raw json.RawMessage, owner string) error {
	var next api.User
	var base any
	var hash string
	if cur != nil {
		base = cur.view
		if u, ok := cur.extra.(userDoc); ok {
			hash = u.PasswordHash
		}
	}
	if err := apply.Overlay(base, raw, &next); err != nil {
		return err
	}
	if cur == nil && !apply.HasField(raw, "enable") {
		next.Enable = true // a declared user is enabled unless stated otherwise
	}
	next.ManagedBy = ownerFor(cur, owner)
	if err := o.m.checkGroupsExist(ctx, next.Groups); err != nil {
		return err
	}
	_, err := o.m.putUser(ctx, userDoc{User: next, PasswordHash: hash}, store.AnyRevision)
	return err
}
func (o userOps) remove(ctx context.Context, id string) error { return o.m.removeUser(ctx, id) }

// ---------------------------------------------------------------- pools

type poolOps struct{ m *Module }

func (o poolOps) load(ctx context.Context) (map[string]current, error) {
	ps, err := o.m.listPools(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string]current{}
	for _, p := range ps {
		out[p.PoolID] = current{view: normPool(p), managedBy: p.ManagedBy}
	}
	return out, nil
}
func (poolOps) normalize(raw json.RawMessage) (json.RawMessage, error) {
	raw, err := normalizeLists(raw, "storage")
	if err != nil {
		return nil, err
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	if v, ok := m["vms"]; ok {
		var vms []api.VMID
		if json.Unmarshal(v, &vms) == nil {
			slices.Sort(vms)
			vms = slices.Compact(vms)
			if vms == nil {
				vms = []api.VMID{}
			}
			m["vms"], _ = json.Marshal(vms)
		}
	}
	return json.Marshal(m)
}
func (poolOps) validate(id string, raw json.RawMessage) error {
	var p api.Pool
	if err := strictDecode(raw, &p); err != nil {
		return err
	}
	if !groupIDRe(id) {
		return api.Validation(map[string]string{"poolid": "invalid pool id " + id})
	}
	return nil
}
func (poolOps) skip() []string                                       { return nil }
func (poolOps) extraDiff(current, json.RawMessage) map[string]string { return nil }
func (poolOps) protected(string) bool                                { return false }
func (o poolOps) write(ctx context.Context, id string, cur *current, raw json.RawMessage, owner string) error {
	var next api.Pool
	var base any
	if cur != nil {
		base = cur.view
	}
	if err := apply.Overlay(base, raw, &next); err != nil {
		return err
	}
	next = normPool(next)
	next.ManagedBy = ownerFor(cur, owner)
	if err := o.m.checkPoolMembers(ctx, nil, id, next.VMs, next.Storage); err != nil {
		return err
	}
	st, err := o.m.st()
	if err != nil {
		return err
	}
	_, err = putJSON(ctx, st, store.KeyPool(id), next, store.AnyRevision)
	return err
}
func (o poolOps) remove(ctx context.Context, id string) error {
	st, err := o.m.st()
	if err != nil {
		return err
	}
	return st.Delete(ctx, store.KeyPool(id), store.AnyRevision)
}

// ---------------------------------------------------------------- ACL

type aclRec struct{ m *Module }

func (*aclRec) Kind() string { return "acl" }
func (*aclRec) Order() int   { return apply.OrderAccess + 3 }

func aclID(e api.ACLEntry) string {
	return fmt.Sprintf("%s %s:%s %s", NormalizePath(e.Path), e.Type, e.UGID, e.RoleID)
}

// Perms: an ACL entry needs Permissions.Modify on its own path.
func (*aclRec) Perms(c api.ApplyChange, _ []json.RawMessage) []apply.PermReq {
	path, _, _ := strings.Cut(c.ID, " ")
	return []apply.PermReq{{Path: path, Privs: []auth.Priv{auth.PermissionsModify}}}
}

func (r *aclRec) desired(desired []json.RawMessage) ([]api.ACLEntry, error) {
	var out []api.ACLEntry
	seen := map[string]bool{}
	for i, raw := range desired {
		var e api.ACLEntry
		if err := strictDecode(raw, &e); err != nil {
			return nil, err
		}
		if !apply.HasField(raw, "propagate") {
			e.Propagate = true
		}
		e.Path = NormalizePath(e.Path)
		e.ManagedBy = ""
		f := map[string]string{}
		if e.Type != api.ACLUser && e.Type != api.ACLGroup && e.Type != api.ACLToken {
			f[fmt.Sprintf("acl[%d].type", i)] = "must be user, group or token"
		}
		if e.UGID == "" {
			f[fmt.Sprintf("acl[%d].ugid", i)] = "required"
		}
		if e.RoleID == "" {
			f[fmt.Sprintf("acl[%d].roleid", i)] = "required"
		}
		if len(f) > 0 {
			return nil, api.Validation(f)
		}
		id := aclID(e)
		if seen[id] {
			return nil, api.Validation(map[string]string{fmt.Sprintf("acl[%d]", i): "duplicate entry"})
		}
		seen[id] = true
		out = append(out, e)
	}
	return out, nil
}

func (r *aclRec) Plan(ctx context.Context, desired []json.RawMessage, owner string, prune bool) ([]api.ApplyChange, error) {
	want, err := r.desired(desired)
	if err != nil {
		return nil, err
	}
	have, _, err := r.m.loadACL(ctx)
	if err != nil {
		return nil, err
	}
	var out []api.ApplyChange
	for _, w := range want {
		i := slices.IndexFunc(have, func(e api.ACLEntry) bool { return sameACLKey(e, w) })
		switch {
		case i < 0:
			out = append(out, api.ApplyChange{Kind: "acl", ID: aclID(w), Action: apply.ActionCreate, Fields: map[string]string{"propagate": fmt.Sprint(w.Propagate)}})
		case have[i].Propagate != w.Propagate:
			out = append(out, api.ApplyChange{Kind: "acl", ID: aclID(w), Action: apply.ActionUpdate,
				Fields: map[string]string{"propagate": fmt.Sprintf("%v => %v", have[i].Propagate, w.Propagate)}})
		default:
			out = append(out, api.ApplyChange{Kind: "acl", ID: aclID(w), Action: apply.ActionNoop})
		}
	}
	if prune && owner != "" {
		for _, e := range have {
			if e.ManagedBy == owner && !slices.ContainsFunc(want, func(w api.ACLEntry) bool { return sameACLKey(e, w) }) {
				out = append(out, api.ApplyChange{Kind: "acl", ID: aclID(e), Action: apply.ActionDelete})
			}
		}
	}
	return out, nil
}

func (r *aclRec) Apply(ctx context.Context, changes []api.ApplyChange, desired []json.RawMessage, owner string, logf func(string, ...any)) error {
	want, err := r.desired(desired)
	if err != nil {
		return err
	}
	act := map[string]string{}
	for _, c := range changes {
		act[c.ID] = c.Action
	}
	for _, w := range want {
		if a := act[aclID(w)]; a == apply.ActionCreate || a == apply.ActionUpdate {
			if err := r.m.validateACL(ctx, w); err != nil {
				return fmt.Errorf("acl %s: %w", aclID(w), err)
			}
		}
	}
	_, _, err = r.m.updateACL(ctx, func(acl []api.ACLEntry) ([]api.ACLEntry, bool, error) {
		changed := false
		for _, w := range want {
			switch act[aclID(w)] {
			case apply.ActionCreate, apply.ActionUpdate:
				i := slices.IndexFunc(acl, func(e api.ACLEntry) bool { return sameACLKey(e, w) })
				if i < 0 {
					w.ManagedBy = owner
					acl = append(acl, w)
				} else {
					acl[i].Propagate = w.Propagate
					if acl[i].ManagedBy == "" {
						acl[i].ManagedBy = owner
					}
				}
				changed = true
			}
		}
		acl = slices.DeleteFunc(acl, func(e api.ACLEntry) bool {
			if act[aclID(e)] == apply.ActionDelete && e.ManagedBy == owner && owner != "" {
				changed = true
				return true
			}
			return false
		})
		return acl, changed, nil
	})
	for _, c := range changes {
		logf("  acl %s %s", c.Action, c.ID)
	}
	return err
}
