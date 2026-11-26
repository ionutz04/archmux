// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package access

import (
	"context"
	"encoding/json"
	"sort"
	"strings"
	"time"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/auth"
	"archmox.dev/archmox/internal/store"
)

// userDoc is the stored form of a user: the API type plus the argon2id
// hash for the local realm. Password and Digest are never stored.
type userDoc struct {
	api.User
	PasswordHash string `json:"password_hash,omitempty"`
}

// tokenDoc is the stored form of an API token.
type tokenDoc struct {
	api.APIToken
	SecretSHA256 string `json:"secret_sha256"`
}

func (m *Module) st() (store.Store, error) {
	if m.deps == nil || m.deps.Store == nil {
		return nil, api.Unavailable("store not configured")
	}
	return m.deps.Store, nil
}

func getJSON(ctx context.Context, st store.Store, key string, v any) (uint64, error) {
	e, err := st.Get(ctx, key)
	if err != nil {
		return 0, err
	}
	if err := json.Unmarshal(e.Value, v); err != nil {
		return 0, err
	}
	return e.Revision, nil
}

func putJSON(ctx context.Context, st store.Store, key string, v any, expect uint64) (uint64, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return 0, err
	}
	return st.Put(ctx, key, b, expect)
}

func (m *Module) getUser(ctx context.Context, userid string) (userDoc, uint64, error) {
	st, err := m.st()
	if err != nil {
		return userDoc{}, 0, err
	}
	var u userDoc
	rev, err := getJSON(ctx, st, store.KeyUser(userid), &u)
	if err != nil {
		if api.IsCode(err, api.CodeNotFound) {
			return userDoc{}, 0, api.NotFound("user %s not found", userid)
		}
		return userDoc{}, 0, err
	}
	return u, rev, nil
}

func (m *Module) listUsers(ctx context.Context) ([]userDoc, []uint64, error) {
	st, err := m.st()
	if err != nil {
		return nil, nil, err
	}
	ents, err := st.List(ctx, store.PrefixAccess+"users/")
	if err != nil {
		return nil, nil, err
	}
	var out []userDoc
	var revs []uint64
	for _, e := range ents {
		var u userDoc
		if json.Unmarshal(e.Value, &u) != nil {
			continue
		}
		out = append(out, u)
		revs = append(revs, e.Revision)
	}
	return out, revs, nil
}

func (m *Module) loadACL(ctx context.Context) ([]api.ACLEntry, uint64, error) {
	st, err := m.st()
	if err != nil {
		return nil, 0, err
	}
	var acl []api.ACLEntry
	rev, err := getJSON(ctx, st, store.KeyACL, &acl)
	if err != nil {
		if api.IsCode(err, api.CodeNotFound) {
			return nil, store.MustNotExist, nil
		}
		return nil, 0, err
	}
	return acl, rev, nil
}

func (m *Module) customRoles(ctx context.Context) (map[string]api.Role, error) {
	st, err := m.st()
	if err != nil {
		return nil, err
	}
	ents, err := st.List(ctx, store.PrefixAccess+"roles/")
	if err != nil {
		return nil, err
	}
	out := map[string]api.Role{}
	for _, e := range ents {
		var r api.Role
		if json.Unmarshal(e.Value, &r) == nil && r.RoleID != "" {
			out[r.RoleID] = r
		}
	}
	return out, nil
}

func (m *Module) listPools(ctx context.Context) ([]api.Pool, error) {
	st, err := m.st()
	if err != nil {
		return nil, err
	}
	ents, err := st.List(ctx, store.PrefixAccess+"pools/")
	if err != nil {
		return nil, err
	}
	var out []api.Pool
	for _, e := range ents {
		var p api.Pool
		if json.Unmarshal(e.Value, &p) == nil && p.PoolID != "" {
			p.Digest = api.Digest(e.Revision)
			out = append(out, p)
		}
	}
	return out, nil
}

// snapshot loads the RBAC data relevant to p.
func (m *Module) snapshot(ctx context.Context, p auth.Principal) (*aclData, error) {
	d := &aclData{roles: map[string][]auth.Priv{}, userGroups: map[string][]string{}}
	for k, v := range auth.BuiltinRoles {
		d.roles[k] = v
	}
	if m.deps == nil || m.deps.Store == nil {
		return d, nil
	}
	var err error
	if d.acl, _, err = m.loadACL(ctx); err != nil {
		return nil, err
	}
	custom, err := m.customRoles(ctx)
	if err != nil {
		return nil, err
	}
	for id, r := range custom {
		if _, builtin := auth.BuiltinRoles[id]; builtin {
			continue
		}
		privs := make([]auth.Priv, 0, len(r.Privs))
		for _, x := range r.Privs {
			privs = append(privs, auth.Priv(x))
		}
		d.roles[id] = privs
	}
	if p.UserID != "" {
		if u, _, err := m.getUser(ctx, p.UserID); err == nil {
			d.userGroups[p.UserID] = u.Groups
		} else if !api.IsCode(err, api.CodeNotFound) {
			return nil, err
		}
	}
	if d.pools, err = m.listPools(ctx); err != nil {
		return nil, err
	}
	return d, nil
}

// userUsable reports whether a stored user may authenticate now.
func userUsable(u userDoc, now time.Time) error {
	if !u.Enable {
		return api.Unauthorized("user %s is disabled", u.UserID)
	}
	if u.Expire != nil && !u.Expire.IsZero() && now.After(*u.Expire) {
		return api.Unauthorized("user %s has expired", u.UserID)
	}
	return nil
}

// realmOf returns the realm part of a userid ("pam" for "ionutz@pam").
func realmOf(userid string) string {
	i := strings.LastIndexByte(userid, '@')
	if i < 0 {
		return ""
	}
	return userid[i+1:]
}

// nameOf returns the name part of a userid.
func nameOf(userid string) string {
	i := strings.LastIndexByte(userid, '@')
	if i < 0 {
		return userid
	}
	return userid[:i]
}

func sortStrings(s []string) []string {
	out := append([]string(nil), s...)
	sort.Strings(out)
	return out
}
