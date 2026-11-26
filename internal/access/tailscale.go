// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package access

import (
	"context"
	"encoding/json"
	"slices"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/server"
	"archmox.dev/archmox/internal/store"
)

// updateACL applies fn to the ACL document with optimistic concurrency.
// fn returns the new list and whether it changed.
func (m *Module) updateACL(ctx context.Context, fn func([]api.ACLEntry) ([]api.ACLEntry, bool, error)) (bool, uint64, error) {
	st, err := m.st()
	if err != nil {
		return false, 0, err
	}
	for attempt := 0; attempt < 10; attempt++ {
		acl, rev, err := m.loadACL(ctx)
		if err != nil {
			return false, 0, err
		}
		next, changed, err := fn(slices.Clone(acl))
		if err != nil {
			return false, 0, err
		}
		if !changed {
			return false, rev, nil
		}
		if next == nil {
			next = []api.ACLEntry{}
		}
		b, err := json.Marshal(next)
		if err != nil {
			return false, 0, err
		}
		nrev, err := st.Put(ctx, store.KeyACL, b, rev)
		if err != nil {
			if api.IsCode(err, api.CodeConflict) {
				continue
			}
			return false, 0, err
		}
		return true, nrev, nil
	}
	return false, 0, api.Conflict("ACL was modified concurrently, retry")
}

func sameACLKey(a, b api.ACLEntry) bool {
	return NormalizePath(a.Path) == NormalizePath(b.Path) && a.Type == b.Type && a.UGID == b.UGID && a.RoleID == b.RoleID
}

// syncTailscale makes the store match auth.tailscale.users: each mapping
// is a user "<login>@tailscale" plus ACL entries (role on path,
// propagating), all with managed_by "tailscale". Objects with that owner
// that are no longer mapped are removed. A user that already exists with a
// different owner is left as it is; only its mapped ACL entries are added.
func (m *Module) syncTailscale(ctx context.Context) error {
	cfg := m.authConfig().Tailscale
	st, err := m.st()
	if err != nil {
		return err
	}
	log := server.Logger(m.deps)
	wantUsers := map[string]bool{}
	var wantACL []api.ACLEntry
	for _, mp := range cfg.Users {
		userid := mp.Login + "@tailscale"
		if !api.UserIDRe.MatchString(userid) {
			log.Warn("ignoring invalid tailscale mapping", "login", mp.Login)
			continue
		}
		wantUsers[userid] = true
		path := NormalizePath(mp.Path)
		for _, role := range mp.Roles {
			wantACL = append(wantACL, api.ACLEntry{Path: path, Type: api.ACLUser, UGID: userid, RoleID: role, Propagate: true, ManagedBy: api.ManagedByTailscale})
		}
	}
	users, revs, err := m.listUsers(ctx)
	if err != nil {
		return err
	}
	have := map[string]bool{}
	for i, u := range users {
		have[u.UserID] = true
		if u.ManagedBy == api.ManagedByTailscale && !wantUsers[u.UserID] {
			if err := st.Delete(ctx, store.KeyUser(u.UserID), revs[i]); err != nil && !api.IsCode(err, api.CodeNotFound) {
				return err
			}
			log.Info("removed unmapped tailscale user", "userid", u.UserID)
		}
	}
	for userid := range wantUsers {
		if have[userid] {
			continue
		}
		u := userDoc{User: api.User{UserID: userid, Enable: true, Comment: "from auth.tailscale.users", ManagedBy: api.ManagedByTailscale}}
		if _, err := putJSON(ctx, st, store.KeyUser(userid), u, store.MustNotExist); err != nil && !api.IsCode(err, api.CodeConflict) {
			return err
		}
		log.Info("created tailscale user from mapping", "userid", userid)
	}
	_, _, err = m.updateACL(ctx, func(acl []api.ACLEntry) ([]api.ACLEntry, bool, error) {
		changed := false
		out := acl[:0]
		for _, e := range acl {
			keep := e.ManagedBy != api.ManagedByTailscale ||
				slices.ContainsFunc(wantACL, func(w api.ACLEntry) bool { return sameACLKey(w, e) })
			if keep {
				out = append(out, e)
			} else {
				changed = true
			}
		}
		for _, w := range wantACL {
			if !slices.ContainsFunc(out, func(e api.ACLEntry) bool { return sameACLKey(w, e) }) {
				out = append(out, w)
				changed = true
			}
		}
		return out, changed, nil
	})
	return err
}

// autocreate creates a tailnet user on first login (auth.tailscale.autocreate)
// with default_roles on "/".
func (m *Module) autocreate(ctx context.Context, userid string, roles []string) error {
	st, err := m.st()
	if err != nil {
		return err
	}
	u := userDoc{User: api.User{UserID: userid, Enable: true, Comment: "created on first Tailscale login"}}
	if _, err := putJSON(ctx, st, store.KeyUser(userid), u, store.MustNotExist); err != nil && !api.IsCode(err, api.CodeConflict) {
		return err
	}
	if len(roles) == 0 {
		return nil
	}
	_, _, err = m.updateACL(ctx, func(acl []api.ACLEntry) ([]api.ACLEntry, bool, error) {
		changed := false
		for _, r := range roles {
			e := api.ACLEntry{Path: "/", Type: api.ACLUser, UGID: userid, RoleID: r, Propagate: true}
			if !slices.ContainsFunc(acl, func(x api.ACLEntry) bool { return sameACLKey(x, e) }) {
				acl = append(acl, e)
				changed = true
			}
		}
		return acl, changed, nil
	})
	return err
}
