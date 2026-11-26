// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package access

import (
	"path"
	"sort"
	"strconv"
	"strings"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/auth"
)

// aclData is a consistent view of everything RBAC evaluation needs. It is
// a pure value so the evaluation is table-testable without a store.
type aclData struct {
	acl        []api.ACLEntry
	roles      map[string][]auth.Priv // built-in + custom
	userGroups map[string][]string    // userid -> groups
	pools      []api.Pool
}

// NormalizePath cleans an ACL path ("" and "." become "/").
func NormalizePath(p string) string {
	if p == "" {
		return "/"
	}
	p = path.Clean("/" + p)
	return p
}

// levels returns "/", "/a", "/a/b" for "/a/b".
func levels(p string) []string {
	p = NormalizePath(p)
	out := []string{"/"}
	if p == "/" {
		return out
	}
	cur := ""
	for _, seg := range strings.Split(strings.TrimPrefix(p, "/"), "/") {
		cur += "/" + seg
		out = append(out, cur)
	}
	return out
}

// subject identifies whose ACL entries are evaluated.
type subject struct {
	userid  string
	tokenID string // full "user!token" when evaluating a token
	groups  []string
	extra   map[string][]string // ExtraRoles (path -> roles), user evaluation only
}

// roles evaluates the effective role set of s on p with Proxmox semantics:
// walk from "/" to p; at each level, entries for the user (or token)
// replace everything inherited; if there are none, entries for the user's
// groups do. An entry counts below its own level only if it propagates.
// NoAccess in the final set means no roles.
func (d *aclData) rolesOf(s subject, p string) map[string]bool {
	var cur map[string]bool
	lv := levels(p)
	inGroup := map[string]bool{}
	for _, g := range s.groups {
		inGroup[g] = true
	}
	for i, l := range lv {
		final := i == len(lv)-1
		userNew := map[string]bool{}
		groupNew := map[string]bool{}
		for _, e := range d.acl {
			if NormalizePath(e.Path) != l || !(final || e.Propagate) {
				continue
			}
			switch {
			case s.tokenID != "":
				if e.Type == api.ACLToken && e.UGID == s.tokenID {
					userNew[e.RoleID] = true
				}
			case e.Type == api.ACLUser && e.UGID == s.userid:
				userNew[e.RoleID] = true
			case e.Type == api.ACLGroup && inGroup[e.UGID]:
				groupNew[e.RoleID] = true
			}
		}
		if s.tokenID == "" {
			for xp, rs := range s.extra {
				if NormalizePath(xp) == l {
					for _, r := range rs {
						userNew[r] = true
					}
				}
			}
		}
		switch {
		case len(userNew) > 0:
			cur = userNew
		case len(groupNew) > 0:
			cur = groupNew
		}
	}
	if cur["NoAccess"] {
		return map[string]bool{}
	}
	if cur == nil {
		cur = map[string]bool{}
	}
	return cur
}

func (d *aclData) privsOfRoles(rs map[string]bool) map[auth.Priv]bool {
	out := map[auth.Priv]bool{}
	for r := range rs {
		for _, p := range d.roles[r] {
			out[p] = true
		}
	}
	return out
}

// subjectPrivs evaluates s on p including pool membership: an object that
// is a member of pool P also gets the privileges s holds on /pool/P.
func (d *aclData) subjectPrivs(s subject, p string) map[auth.Priv]bool {
	p = NormalizePath(p)
	out := d.privsOfRoles(d.rolesOf(s, p))
	for _, pool := range d.poolsOf(p) {
		for pr := range d.privsOfRoles(d.rolesOf(s, "/pool/"+pool)) {
			out[pr] = true
		}
	}
	return out
}

// poolsOf returns the pools containing the object at p (/vms/<id>,
// /storage/<id>).
func (d *aclData) poolsOf(p string) []string {
	var out []string
	switch {
	case strings.HasPrefix(p, "/vms/"):
		id, err := strconv.Atoi(strings.TrimPrefix(p, "/vms/"))
		if err != nil {
			return nil
		}
		for _, pool := range d.pools {
			for _, v := range pool.VMs {
				if int(v) == id {
					out = append(out, pool.PoolID)
				}
			}
		}
	case strings.HasPrefix(p, "/storage/"):
		id := strings.TrimPrefix(p, "/storage/")
		for _, pool := range d.pools {
			for _, s := range pool.Storage {
				if s == id {
					out = append(out, pool.PoolID)
				}
			}
		}
	}
	return out
}

// isSuper reports principals that bypass ACLs: root@pam itself and its
// tokens without privilege separation.
func isSuper(p auth.Principal) bool {
	return p.UserID == "root@pam" && (p.TokenID == "" || !p.Privsep)
}

// privs returns the effective privileges of p on path.
func (d *aclData) privs(p auth.Principal, path string) map[auth.Priv]bool {
	if isSuper(p) {
		all := map[auth.Priv]bool{}
		for _, x := range auth.AllPrivs {
			all[x] = true
		}
		return all
	}
	user := subject{userid: p.UserID, groups: d.userGroups[p.UserID], extra: p.ExtraRoles}
	var userPrivs map[auth.Priv]bool
	if p.UserID == "root@pam" {
		userPrivs = map[auth.Priv]bool{}
		for _, x := range auth.AllPrivs {
			userPrivs[x] = true
		}
	} else {
		userPrivs = d.subjectPrivs(user, path)
	}
	if p.TokenID == "" || !p.Privsep {
		return userPrivs
	}
	tok := d.subjectPrivs(subject{userid: p.UserID, tokenID: p.UserID + "!" + p.TokenID}, path)
	out := map[auth.Priv]bool{}
	for x := range tok {
		if userPrivs[x] {
			out[x] = true
		}
	}
	return out
}

// aclPaths returns every ACL path relevant to p (its user, token, groups
// and ExtraRoles), plus "/".
func (d *aclData) aclPaths(p auth.Principal) []string {
	set := map[string]bool{"/": true}
	groups := map[string]bool{}
	for _, g := range d.userGroups[p.UserID] {
		groups[g] = true
	}
	full := p.ID()
	for _, e := range d.acl {
		switch {
		case e.Type == api.ACLUser && e.UGID == p.UserID,
			e.Type == api.ACLGroup && groups[e.UGID],
			e.Type == api.ACLToken && e.UGID == full:
			set[NormalizePath(e.Path)] = true
		}
	}
	for xp := range p.ExtraRoles {
		set[NormalizePath(xp)] = true
	}
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func sortedPrivs(m map[auth.Priv]bool) []auth.Priv {
	out := make([]auth.Priv, 0, len(m))
	for p := range m {
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}
