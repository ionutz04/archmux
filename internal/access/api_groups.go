// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package access

import (
	"context"
	"encoding/json"
	"slices"
	"sort"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/auth"
	"archmox.dev/archmox/internal/server"
	"archmox.dev/archmox/internal/store"
)

func (m *Module) groupRoutes(r server.Router) {
	r.Add(server.Route{Method: "GET", Pattern: "/access/groups", Perm: server.Perm{Path: "/access", Privs: []auth.Priv{auth.SysAudit}}, Summary: "list groups", Handler: m.listGroups})
	r.Add(server.Route{Method: "POST", Pattern: "/access/groups", Perm: server.Perm{Path: "/access", Privs: []auth.Priv{auth.GroupAllocate}}, Summary: "create a group", Handler: m.createGroup})
	gp := "/access/groups/{groupid}"
	r.Add(server.Route{Method: "GET", Pattern: gp, Perm: server.Perm{Path: gp, Privs: []auth.Priv{auth.SysAudit}}, Summary: "get a group", Handler: m.getGroupH})
	r.Add(server.Route{Method: "PUT", Pattern: gp, Perm: server.Perm{Path: gp, Privs: []auth.Priv{auth.GroupAllocate}}, Summary: "update a group", Handler: m.updateGroup})
	r.Add(server.Route{Method: "DELETE", Pattern: gp, Perm: server.Perm{Path: gp, Privs: []auth.Priv{auth.GroupAllocate}}, Summary: "delete a group", Handler: m.deleteGroup})

	pm := server.Perm{Path: "/access", Privs: []auth.Priv{auth.PermissionsModify}}
	r.Add(server.Route{Method: "GET", Pattern: "/access/roles", Summary: "built-in and custom roles", Handler: m.listRoles})
	r.Add(server.Route{Method: "POST", Pattern: "/access/roles", Perm: pm, Summary: "create a custom role", Handler: m.createRole})
	r.Add(server.Route{Method: "GET", Pattern: "/access/roles/{roleid}", Summary: "get a role", Handler: m.getRoleH})
	r.Add(server.Route{Method: "PUT", Pattern: "/access/roles/{roleid}", Perm: pm, Summary: "update a custom role", Handler: m.updateRole})
	r.Add(server.Route{Method: "DELETE", Pattern: "/access/roles/{roleid}", Perm: pm, Summary: "delete a custom role", Handler: m.deleteRole})

	r.Add(server.Route{Method: "GET", Pattern: "/access/acl", Summary: "ACL entries (filtered)", Handler: m.getACL})
	r.Add(server.Route{Method: "PUT", Pattern: "/access/acl", Summary: "add or delete one ACL entry", Handler: m.putACL})

	r.Add(server.Route{Method: "GET", Pattern: "/pools", Summary: "list pools (Pool.Audit)", Handler: m.listPoolsH})
	r.Add(server.Route{Method: "POST", Pattern: "/pools", Summary: "create a pool", Handler: m.createPool})
	pp := "/pools/{poolid}"
	r.Add(server.Route{Method: "GET", Pattern: pp, Perm: server.Perm{Path: "/pool/{poolid}", Privs: []auth.Priv{auth.PoolAudit}}, Summary: "get a pool", Handler: m.getPoolH})
	r.Add(server.Route{Method: "PUT", Pattern: pp, Perm: server.Perm{Path: "/pool/{poolid}", Privs: []auth.Priv{auth.PoolAllocate}}, Summary: "update a pool (members)", Handler: m.updatePool})
	r.Add(server.Route{Method: "DELETE", Pattern: pp, Perm: server.Perm{Path: "/pool/{poolid}", Privs: []auth.Priv{auth.PoolAllocate}}, Summary: "delete an empty pool", Handler: m.deletePool})
}

// ---------------------------------------------------------------- groups

func (m *Module) listGroupDocs(ctx context.Context) ([]api.Group, []uint64, error) {
	st, err := m.st()
	if err != nil {
		return nil, nil, err
	}
	ents, err := st.List(ctx, store.PrefixAccess+"groups/")
	if err != nil {
		return nil, nil, err
	}
	var out []api.Group
	var revs []uint64
	for _, e := range ents {
		var g api.Group
		if json.Unmarshal(e.Value, &g) == nil && g.GroupID != "" {
			out = append(out, g)
			revs = append(revs, e.Revision)
		}
	}
	return out, revs, nil
}

// withMembers fills Group.Members from the users' group lists.
func (m *Module) withMembers(ctx context.Context, gs []api.Group) ([]api.Group, error) {
	users, _, err := m.listUsers(ctx)
	if err != nil {
		return nil, err
	}
	for i := range gs {
		gs[i].Members = nil
		for _, u := range users {
			if slices.Contains(u.Groups, gs[i].GroupID) {
				gs[i].Members = append(gs[i].Members, u.UserID)
			}
		}
		sort.Strings(gs[i].Members)
	}
	return gs, nil
}

func (m *Module) listGroups(req *server.Request) (any, error) {
	gs, _, err := m.listGroupDocs(req.Context())
	if err != nil {
		return nil, err
	}
	gs, err = m.withMembers(req.Context(), gs)
	if err != nil {
		return nil, err
	}
	if gs == nil {
		gs = []api.Group{}
	}
	return gs, nil
}

func (m *Module) getGroupH(req *server.Request) (any, error) {
	st, err := m.st()
	if err != nil {
		return nil, err
	}
	var g api.Group
	if _, err := getJSON(req.Context(), st, store.KeyGroup(req.PathValue("groupid")), &g); err != nil {
		return nil, err
	}
	gs, err := m.withMembers(req.Context(), []api.Group{g})
	if err != nil {
		return nil, err
	}
	return gs[0], nil
}

func (m *Module) createGroup(req *server.Request) (any, error) {
	var in api.Group
	if err := req.Decode(&in); err != nil {
		return nil, err
	}
	if !groupIDRe(in.GroupID) {
		return nil, api.Validation(map[string]string{"groupid": "invalid group id"})
	}
	in.Members = nil
	in.ManagedBy = api.ManagedByAPI
	st, err := m.st()
	if err != nil {
		return nil, err
	}
	if _, err := putJSON(req.Context(), st, store.KeyGroup(in.GroupID), in, store.MustNotExist); err != nil {
		if api.IsCode(err, api.CodeConflict) {
			return nil, api.Conflict("group %s already exists", in.GroupID)
		}
		return nil, err
	}
	return in, nil
}

func (m *Module) updateGroup(req *server.Request) (any, error) {
	var in api.Group
	if err := req.Decode(&in); err != nil {
		return nil, err
	}
	id := req.PathValue("groupid")
	st, err := m.st()
	if err != nil {
		return nil, err
	}
	var g api.Group
	rev, err := getJSON(req.Context(), st, store.KeyGroup(id), &g)
	if err != nil {
		return nil, err
	}
	if g.Comment == in.Comment {
		return api.Updated{Changed: false, Digest: api.Digest(rev)}, nil
	}
	g.Comment = in.Comment
	nrev, err := putJSON(req.Context(), st, store.KeyGroup(id), g, rev)
	if err != nil {
		return nil, err
	}
	return api.Updated{Changed: true, Digest: api.Digest(nrev)}, nil
}

func (m *Module) deleteGroup(req *server.Request) (any, error) {
	return nil, m.removeGroup(req.Context(), req.PathValue("groupid"))
}

// removeGroup deletes a group, drops it from users and removes its ACL entries.
func (m *Module) removeGroup(ctx context.Context, id string) error {
	st, err := m.st()
	if err != nil {
		return err
	}
	if err := st.Delete(ctx, store.KeyGroup(id), store.AnyRevision); err != nil {
		return err
	}
	users, revs, err := m.listUsers(ctx)
	if err != nil {
		return err
	}
	for i, u := range users {
		if slices.Contains(u.Groups, id) {
			u.Groups = slices.DeleteFunc(u.Groups, func(g string) bool { return g == id })
			if _, err := putJSON(ctx, st, store.KeyUser(u.UserID), u, revs[i]); err != nil {
				return err
			}
		}
	}
	_, _, err = m.updateACL(ctx, func(acl []api.ACLEntry) ([]api.ACLEntry, bool, error) {
		n := len(acl)
		acl = slices.DeleteFunc(acl, func(e api.ACLEntry) bool { return e.Type == api.ACLGroup && e.UGID == id })
		return acl, len(acl) != n, nil
	})
	return err
}

// ---------------------------------------------------------------- roles

func builtinRole(id string) (api.Role, bool) {
	privs, ok := auth.BuiltinRoles[id]
	if !ok {
		return api.Role{}, false
	}
	s := make([]string, len(privs))
	for i, p := range privs {
		s[i] = string(p)
	}
	sort.Strings(s)
	return api.Role{RoleID: id, Privs: s, Builtin: true}, true
}

func (m *Module) listRoles(req *server.Request) (any, error) {
	out := []api.Role{}
	for id := range auth.BuiltinRoles {
		r, _ := builtinRole(id)
		out = append(out, r)
	}
	custom, err := m.customRoles(req.Context())
	if err != nil {
		return nil, err
	}
	for _, r := range custom {
		if _, b := auth.BuiltinRoles[r.RoleID]; !b {
			out = append(out, r)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].RoleID < out[j].RoleID })
	return out, nil
}

func (m *Module) roleExists(ctx context.Context, id string) (bool, error) {
	if _, ok := auth.BuiltinRoles[id]; ok {
		return true, nil
	}
	st, err := m.st()
	if err != nil {
		return false, err
	}
	if _, err := st.Get(ctx, store.KeyRole(id)); err != nil {
		if api.IsCode(err, api.CodeNotFound) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func (m *Module) getRoleH(req *server.Request) (any, error) {
	id := req.PathValue("roleid")
	if r, ok := builtinRole(id); ok {
		return r, nil
	}
	st, err := m.st()
	if err != nil {
		return nil, err
	}
	var r api.Role
	if _, err := getJSON(req.Context(), st, store.KeyRole(id), &r); err != nil {
		return nil, err
	}
	return r, nil
}

func validateRole(r api.Role) error {
	f := map[string]string{}
	if !api.TokenIDRe.MatchString(r.RoleID) {
		f["roleid"] = "invalid role id"
	}
	for _, p := range r.Privs {
		if !auth.KnownPriv(auth.Priv(p)) {
			f["privs"] = "unknown privilege " + p
		}
	}
	if len(f) > 0 {
		return api.Validation(f)
	}
	return nil
}

func normRole(r api.Role) api.Role {
	r.Privs = sortStrings(r.Privs)
	r.Privs = slices.Compact(r.Privs)
	if r.Privs == nil {
		r.Privs = []string{}
	}
	r.Builtin = false
	return r
}

func (m *Module) createRole(req *server.Request) (any, error) {
	var in api.Role
	if err := req.Decode(&in); err != nil {
		return nil, err
	}
	if _, b := auth.BuiltinRoles[in.RoleID]; b {
		return nil, api.Conflict("%s is a built-in role", in.RoleID)
	}
	if err := validateRole(in); err != nil {
		return nil, err
	}
	in = normRole(in)
	in.ManagedBy = api.ManagedByAPI
	st, err := m.st()
	if err != nil {
		return nil, err
	}
	if _, err := putJSON(req.Context(), st, store.KeyRole(in.RoleID), in, store.MustNotExist); err != nil {
		if api.IsCode(err, api.CodeConflict) {
			return nil, api.Conflict("role %s already exists", in.RoleID)
		}
		return nil, err
	}
	return in, nil
}

func (m *Module) updateRole(req *server.Request) (any, error) {
	id := req.PathValue("roleid")
	if _, b := auth.BuiltinRoles[id]; b {
		return nil, api.Conflict("built-in role %s is read-only", id)
	}
	var in api.Role
	if err := req.Decode(&in); err != nil {
		return nil, err
	}
	in.RoleID = id
	if err := validateRole(in); err != nil {
		return nil, err
	}
	st, err := m.st()
	if err != nil {
		return nil, err
	}
	var cur api.Role
	rev, err := getJSON(req.Context(), st, store.KeyRole(id), &cur)
	if err != nil {
		return nil, err
	}
	next := normRole(in)
	next.ManagedBy = cur.ManagedBy
	if slices.Equal(next.Privs, normRole(cur).Privs) {
		return api.Updated{Changed: false, Digest: api.Digest(rev)}, nil
	}
	nrev, err := putJSON(req.Context(), st, store.KeyRole(id), next, rev)
	if err != nil {
		return nil, err
	}
	return api.Updated{Changed: true, Digest: api.Digest(nrev)}, nil
}

func (m *Module) deleteRole(req *server.Request) (any, error) {
	return nil, m.removeRole(req.Context(), req.PathValue("roleid"))
}

func (m *Module) removeRole(ctx context.Context, id string) error {
	if _, b := auth.BuiltinRoles[id]; b {
		return api.Conflict("built-in role %s cannot be deleted", id)
	}
	st, err := m.st()
	if err != nil {
		return err
	}
	if err := st.Delete(ctx, store.KeyRole(id), store.AnyRevision); err != nil {
		return err
	}
	_, _, err = m.updateACL(ctx, func(acl []api.ACLEntry) ([]api.ACLEntry, bool, error) {
		n := len(acl)
		acl = slices.DeleteFunc(acl, func(e api.ACLEntry) bool { return e.RoleID == id })
		return acl, len(acl) != n, nil
	})
	return err
}

// ---------------------------------------------------------------- ACL

func (m *Module) getACL(req *server.Request) (any, error) {
	acl, _, err := m.loadACL(req.Context())
	if err != nil {
		return nil, err
	}
	all := req.Check("/access", auth.SysAudit) == nil
	out := []api.ACLEntry{}
	for _, e := range acl {
		mine := (e.Type == api.ACLUser && e.UGID == req.Principal.UserID) || (e.Type == api.ACLToken && e.UGID == req.Principal.ID())
		if all || mine || req.Check(e.Path, auth.PermissionsModify) == nil {
			out = append(out, e)
		}
	}
	return out, nil
}

type aclRequest struct {
	api.ACLEntry
	Delete bool `json:"delete,omitempty"`
}

// validateACL checks an entry and that its role and subject exist.
func (m *Module) validateACL(ctx context.Context, e api.ACLEntry) error {
	f := map[string]string{}
	if e.Path == "" || e.Path[0] != '/' {
		f["path"] = "must start with /"
	}
	switch e.Type {
	case api.ACLUser:
		if !api.UserIDRe.MatchString(e.UGID) {
			f["ugid"] = "invalid userid"
		}
	case api.ACLGroup:
		if !groupIDRe(e.UGID) {
			f["ugid"] = "invalid group id"
		}
	case api.ACLToken:
		u, t, ok := cutToken(e.UGID)
		if !ok || !api.UserIDRe.MatchString(u) || !api.TokenIDRe.MatchString(t) {
			f["ugid"] = "invalid token id (want user@realm!tokenid)"
		}
	default:
		f["type"] = "must be user, group or token"
	}
	if len(f) > 0 {
		return api.Validation(f)
	}
	if ok, err := m.roleExists(ctx, e.RoleID); err != nil {
		return err
	} else if !ok {
		return api.Validation(map[string]string{"roleid": "role " + e.RoleID + " does not exist"})
	}
	st, err := m.st()
	if err != nil {
		return err
	}
	var key string
	switch e.Type {
	case api.ACLUser:
		key = store.KeyUser(e.UGID)
	case api.ACLGroup:
		key = store.KeyGroup(e.UGID)
	case api.ACLToken:
		u, t, _ := cutToken(e.UGID)
		key = store.KeyToken(u, t)
	}
	if e.Type == api.ACLUser && e.UGID == "root@pam" {
		return nil
	}
	if _, err := st.Get(ctx, key); err != nil {
		if api.IsCode(err, api.CodeNotFound) {
			return api.Validation(map[string]string{"ugid": string(e.Type) + " " + e.UGID + " does not exist"})
		}
		return err
	}
	return nil
}

func cutToken(s string) (string, string, bool) {
	i := lastIndex(s, '!')
	if i <= 0 || i == len(s)-1 {
		return "", "", false
	}
	return s[:i], s[i+1:], true
}

func lastIndex(s string, c byte) int {
	for i := len(s) - 1; i >= 0; i-- {
		if s[i] == c {
			return i
		}
	}
	return -1
}

func (m *Module) putACL(req *server.Request) (any, error) {
	var in aclRequest
	if err := req.Decode(&in); err != nil {
		return nil, err
	}
	in.Path = NormalizePath(in.Path)
	if err := req.Check(in.Path, auth.PermissionsModify); err != nil {
		return nil, err
	}
	if !in.Delete {
		if err := m.validateACL(req.Context(), in.ACLEntry); err != nil {
			return nil, err
		}
	}
	entry := in.ACLEntry
	entry.ManagedBy = api.ManagedByAPI
	changed, rev, err := m.updateACL(req.Context(), func(acl []api.ACLEntry) ([]api.ACLEntry, bool, error) {
		i := slices.IndexFunc(acl, func(e api.ACLEntry) bool { return sameACLKey(e, entry) })
		switch {
		case in.Delete && i < 0:
			return acl, false, nil
		case in.Delete:
			return slices.Delete(acl, i, i+1), true, nil
		case i < 0:
			return append(acl, entry), true, nil
		case acl[i].Propagate != entry.Propagate:
			acl[i].Propagate = entry.Propagate
			return acl, true, nil
		}
		return acl, false, nil
	})
	if err != nil {
		return nil, err
	}
	return api.Updated{Changed: changed, Digest: api.Digest(rev)}, nil
}

// ---------------------------------------------------------------- pools

func (m *Module) getPool(ctx context.Context, id string) (api.Pool, uint64, error) {
	st, err := m.st()
	if err != nil {
		return api.Pool{}, 0, err
	}
	var p api.Pool
	rev, err := getJSON(ctx, st, store.KeyPool(id), &p)
	if err != nil {
		if api.IsCode(err, api.CodeNotFound) {
			return api.Pool{}, 0, api.NotFound("pool %s not found", id)
		}
		return api.Pool{}, 0, err
	}
	p.Digest = api.Digest(rev)
	return p, rev, nil
}

func (m *Module) listPoolsH(req *server.Request) (any, error) {
	pools, err := m.listPools(req.Context())
	if err != nil {
		return nil, err
	}
	out := []api.Pool{}
	for _, p := range pools {
		if req.Check("/pool/"+p.PoolID, auth.PoolAudit) == nil {
			out = append(out, p)
		}
	}
	return out, nil
}

func (m *Module) getPoolH(req *server.Request) (any, error) {
	p, _, err := m.getPool(req.Context(), req.PathValue("poolid"))
	return p, err
}

// checkPoolMembers verifies that the caller may put the members into a pool
// and that no guest is already in another pool.
func (m *Module) checkPoolMembers(ctx context.Context, req *server.Request, poolid string, vms []api.VMID, storages []string) error {
	pools, err := m.listPools(ctx)
	if err != nil {
		return err
	}
	for _, v := range vms {
		if v < api.MinVMID || v > api.MaxVMID {
			return api.Validation(map[string]string{"vms": "invalid vmid " + v.String()})
		}
		if req != nil {
			if err := req.Check("/vms/"+v.String(), auth.VMAllocate); err != nil {
				return err
			}
		}
		for _, p := range pools {
			if p.PoolID != poolid && slices.Contains(p.VMs, v) {
				return api.Conflict("guest %d is already in pool %s", v, p.PoolID)
			}
		}
	}
	for _, s := range storages {
		if !api.StorageIDRe.MatchString(s) {
			return api.Validation(map[string]string{"storage": "invalid storage id " + s})
		}
		if req != nil {
			if err := req.Check("/storage/"+s, auth.DatastoreAllocate); err != nil {
				return err
			}
		}
	}
	return nil
}

func normPool(p api.Pool) api.Pool {
	slices.Sort(p.VMs)
	p.VMs = slices.Compact(p.VMs)
	p.Storage = slices.Compact(sortStrings(p.Storage))
	if len(p.VMs) == 0 {
		p.VMs = nil
	}
	if len(p.Storage) == 0 {
		p.Storage = nil
	}
	p.Digest = ""
	return p
}

func (m *Module) createPool(req *server.Request) (any, error) {
	var in api.Pool
	if err := req.Decode(&in); err != nil {
		return nil, err
	}
	if !groupIDRe(in.PoolID) {
		return nil, api.Validation(map[string]string{"poolid": "invalid pool id"})
	}
	if err := req.Check("/pool/"+in.PoolID, auth.PoolAllocate); err != nil {
		return nil, err
	}
	if err := m.checkPoolMembers(req.Context(), req, in.PoolID, in.VMs, in.Storage); err != nil {
		return nil, err
	}
	in = normPool(in)
	in.ManagedBy = api.ManagedByAPI
	st, err := m.st()
	if err != nil {
		return nil, err
	}
	rev, err := putJSON(req.Context(), st, store.KeyPool(in.PoolID), in, store.MustNotExist)
	if err != nil {
		if api.IsCode(err, api.CodeConflict) {
			return nil, api.Conflict("pool %s already exists", in.PoolID)
		}
		return nil, err
	}
	in.Digest = api.Digest(rev)
	return in, nil
}

type poolUpdate struct {
	Comment *string    `json:"comment,omitempty"`
	VMs     []api.VMID `json:"vms,omitempty"`
	Storage []string   `json:"storage,omitempty"`
	// Delete removes the listed vms/storage instead of adding them.
	Delete bool   `json:"delete,omitempty"`
	Digest string `json:"digest,omitempty"`
}

func (m *Module) updatePool(req *server.Request) (any, error) {
	var in poolUpdate
	if err := req.Decode(&in); err != nil {
		return nil, err
	}
	id := req.PathValue("poolid")
	cur, rev, err := m.getPool(req.Context(), id)
	if err != nil {
		return nil, err
	}
	if in.Digest != "" && in.Digest != cur.Digest {
		return nil, api.Conflict("pool %s was modified (digest mismatch)", id)
	}
	if err := m.checkPoolMembers(req.Context(), req, id, in.VMs, in.Storage); err != nil {
		return nil, err
	}
	next := cur
	if in.Comment != nil {
		next.Comment = *in.Comment
	}
	if in.Delete {
		next.VMs = slices.DeleteFunc(slices.Clone(next.VMs), func(v api.VMID) bool { return slices.Contains(in.VMs, v) })
		next.Storage = slices.DeleteFunc(slices.Clone(next.Storage), func(s string) bool { return slices.Contains(in.Storage, s) })
	} else {
		next.VMs = append(slices.Clone(next.VMs), in.VMs...)
		next.Storage = append(slices.Clone(next.Storage), in.Storage...)
	}
	next = normPool(next)
	if string(mustJSON(next)) == string(mustJSON(normPool(cur))) {
		return api.Updated{Changed: false, Digest: api.Digest(rev)}, nil
	}
	st, err := m.st()
	if err != nil {
		return nil, err
	}
	nrev, err := putJSON(req.Context(), st, store.KeyPool(id), next, rev)
	if err != nil {
		return nil, err
	}
	return api.Updated{Changed: true, Digest: api.Digest(nrev)}, nil
}

func mustJSON(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}

func (m *Module) deletePool(req *server.Request) (any, error) {
	id := req.PathValue("poolid")
	p, rev, err := m.getPool(req.Context(), id)
	if err != nil {
		return nil, err
	}
	if len(p.VMs) > 0 || len(p.Storage) > 0 {
		return nil, api.Conflict("pool %s is not empty", id)
	}
	st, err := m.st()
	if err != nil {
		return nil, err
	}
	return nil, st.Delete(req.Context(), store.KeyPool(id), rev)
}
