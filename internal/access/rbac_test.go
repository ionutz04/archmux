// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package access

import (
	"testing"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/auth"
)

func fixture() *aclData {
	d := &aclData{roles: map[string][]auth.Priv{}, userGroups: map[string][]string{
		"alice@pam": {"ops"},
		"bob@pam":   {"ops", "devs"},
	}}
	for k, v := range auth.BuiltinRoles {
		d.roles[k] = v
	}
	d.roles["Custom"] = []auth.Priv{auth.VMAudit}
	u := func(path, ugid, role string, prop bool) api.ACLEntry {
		return api.ACLEntry{Path: path, Type: api.ACLUser, UGID: ugid, RoleID: role, Propagate: prop}
	}
	g := func(path, ugid, role string, prop bool) api.ACLEntry {
		return api.ACLEntry{Path: path, Type: api.ACLGroup, UGID: ugid, RoleID: role, Propagate: prop}
	}
	t := func(path, ugid, role string, prop bool) api.ACLEntry {
		return api.ACLEntry{Path: path, Type: api.ACLToken, UGID: ugid, RoleID: role, Propagate: prop}
	}
	d.acl = []api.ACLEntry{
		g("/", "ops", "Auditor", true),
		g("/vms", "devs", "VMUser", true),
		u("/vms/100", "alice@pam", "VMAdmin", true),
		u("/vms/200", "bob@pam", "NoAccess", true),
		u("/storage", "carol@pam", "DatastoreUser", false),
		u("/storage/local", "carol@pam", "DatastoreAdmin", true),
		g("/nodes", "ops", "NodeAdmin", true),
		u("/nodes/n2", "alice@pam", "NoAccess", true),
		u("/pool/p1", "carol@pam", "VMUser", true),
		g("/vms/300", "ops", "NoAccess", true),
		t("/vms", "alice@pam!t1", "VMAdmin", true),
		t("/", "alice@pam!t2", "Administrator", true),
		u("/access", "dave@pam", "UserAdmin", true),
		u("/", "eve@tailscale", "Administrator", true),
		u("/vms/150", "bob@pam", "VMUser", true),
		g("/vms/150", "devs", "VMAdmin", true),
		u("/vms/500", "carol@pam", "Custom", true),
		u("/vms/600", "alice@pam", "NoAccess", false),
		u("/vms/700", "alice@pam", "VMUser", true),
		g("/vms/700", "ops", "NoAccess", true),
		t("/storage", "carol@pam!t", "DatastoreAdmin", true),
		u("/network/n1", "frank@pam", "NetworkUser", true),
		u("/network/n1/vmbr9", "frank@pam", "NetworkAdmin", false),
	}
	d.pools = []api.Pool{{PoolID: "p1", VMs: []api.VMID{400}, Storage: []string{"nfs1"}}}
	return d
}

func TestRBACTable(t *testing.T) {
	d := fixture()
	user := func(id string) auth.Principal { return auth.Principal{UserID: id} }
	tok := func(id, tid string, privsep bool) auth.Principal {
		return auth.Principal{UserID: id, TokenID: tid, Method: auth.MethodToken, Privsep: privsep}
	}
	extra := func(id string, x map[string][]string) auth.Principal {
		return auth.Principal{UserID: id, Method: auth.MethodTailscale, ExtraRoles: x}
	}
	cases := []struct {
		name string
		p    auth.Principal
		path string
		priv auth.Priv
		want bool
	}{
		{"group role at root", user("alice@pam"), "/", auth.SysAudit, true},
		{"group role propagates", user("alice@pam"), "/storage/x", auth.DatastoreAudit, true},
		{"user entry grants", user("alice@pam"), "/vms/100", auth.VMAllocate, true},
		{"user entry replaces inherited group roles", user("alice@pam"), "/vms/100", auth.SysAudit, false},
		{"inherit from root on sibling", user("alice@pam"), "/vms/101", auth.VMAudit, true},
		{"inherited role lacks priv", user("alice@pam"), "/vms/101", auth.VMPowerMgmt, false},
		{"deeper group entry replaces shallower", user("bob@pam"), "/vms/101", auth.VMPowerMgmt, true},
		{"deeper group entry drops root role", user("bob@pam"), "/vms/101", auth.SysAudit, false},
		{"user NoAccess", user("bob@pam"), "/vms/200", auth.VMAudit, false},
		{"NoAccess does not leak upward", user("bob@pam"), "/", auth.SysAudit, true},
		{"NoAccess propagates down", user("bob@pam"), "/vms/200/x", auth.VMAudit, false},
		{"non-propagating entry at its own path", user("carol@pam"), "/storage", auth.DatastoreAudit, true},
		{"non-propagating entry not below", user("carol@pam"), "/storage/other", auth.DatastoreAudit, false},
		{"deeper entry for same user", user("carol@pam"), "/storage/local", auth.DatastoreAllocate, true},
		{"pool grants member guest", user("carol@pam"), "/vms/400", auth.VMPowerMgmt, true},
		{"pool does not grant non-member", user("carol@pam"), "/vms/401", auth.VMAudit, false},
		{"pool grants member storage", user("carol@pam"), "/storage/nfs1", auth.VMAudit, true},
		{"pool path itself", user("carol@pam"), "/pool/p1", auth.VMConsole, true},
		{"group NodeAdmin", user("alice@pam"), "/nodes/n1", auth.SysModify, true},
		{"user NoAccess beats group", user("alice@pam"), "/nodes/n2", auth.SysAudit, false},
		{"other member unaffected", user("bob@pam"), "/nodes/n2", auth.SysAudit, true},
		{"group NoAccess", user("alice@pam"), "/vms/300", auth.VMAudit, false},
		{"token privsep intersection allowed", tok("alice@pam", "t1", true), "/vms/100", auth.VMAllocate, true},
		{"token privsep user lacks", tok("alice@pam", "t1", true), "/vms/101", auth.VMAllocate, false},
		{"token privsep both have", tok("alice@pam", "t1", true), "/vms/101", auth.VMAudit, true},
		{"token privsep token lacks", tok("alice@pam", "t1", true), "/", auth.SysAudit, false},
		{"token Administrator capped by user", tok("alice@pam", "t2", true), "/", auth.SysModify, false},
		{"token Administrator within user", tok("alice@pam", "t2", true), "/", auth.SysAudit, true},
		{"token without privsep = user", tok("alice@pam", "t1", false), "/", auth.SysAudit, true},
		{"token without privsep has no token-only privs", tok("alice@pam", "t1", false), "/vms/101", auth.VMAllocate, false},
		{"token does not get group roles", tok("carol@pam", "t", true), "/storage/local", auth.DatastoreAllocate, true},
		{"root bypass", user("root@pam"), "/anything", auth.SysModify, true},
		{"root token privsep without ACL", tok("root@pam", "x", true), "/", auth.SysAudit, false},
		{"root token without privsep", tok("root@pam", "x", false), "/", auth.SysModify, true},
		{"admin everywhere", user("eve@tailscale"), "/vms/9/deep", auth.SysModify, true},
		{"UserAdmin on /access", user("dave@pam"), "/access", auth.UserModify, true},
		{"UserAdmin propagates to groups", user("dave@pam"), "/access/groups/x", auth.GroupAllocate, true},
		{"UserAdmin not at root", user("dave@pam"), "/", auth.UserModify, false},
		{"unknown user", user("nobody@pam"), "/", auth.VMAudit, false},
		{"extra roles grant", extra("x@tailscale", map[string][]string{"/vms": {"VMUser"}}), "/vms/5", auth.VMPowerMgmt, true},
		{"extra roles scoped", extra("x@tailscale", map[string][]string{"/vms": {"VMUser"}}), "/storage", auth.DatastoreAudit, false},
		{"extra roles merge with user entries", extra("carol@pam", map[string][]string{"/storage": {"DatastoreAdmin"}}), "/storage/other", auth.DatastoreAllocate, true},
		{"extra roles NoAccess", extra("eve@tailscale", map[string][]string{"/vms": {"NoAccess"}}), "/vms/1", auth.VMAudit, false},
		{"user over group same level (user role)", user("bob@pam"), "/vms/150", auth.VMPowerMgmt, true},
		{"user over group same level (group role ignored)", user("bob@pam"), "/vms/150", auth.VMAllocate, false},
		{"custom role", user("carol@pam"), "/vms/500", auth.VMAudit, true},
		{"custom role limits", user("carol@pam"), "/vms/500", auth.VMPowerMgmt, false},
		{"non-propagating NoAccess at path", user("alice@pam"), "/vms/600", auth.VMAudit, false},
		{"non-propagating NoAccess not below", user("alice@pam"), "/vms/600/x", auth.VMAudit, true},
		{"user grant beats group NoAccess", user("alice@pam"), "/vms/700", auth.VMAudit, true},
		{"path normalization", user("alice@pam"), "/vms//100/", auth.VMAllocate, true},
		{"network node level", user("frank@pam"), "/network/n1/br0", auth.NetworkUse, true},
		{"network non-propagating leaf", user("frank@pam"), "/network/n1/vmbr9", auth.NetworkModify, true},
		{"network leaf does not propagate", user("frank@pam"), "/network/n1/vmbr9/x", auth.NetworkModify, false},
	}
	if len(cases) < 40 {
		t.Fatalf("acceptance wants >= 40 cases, have %d", len(cases))
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := d.privs(c.p, c.path)[c.priv]
			if got != c.want {
				t.Errorf("%s on %s for %s: got %v want %v (privs %v)", c.priv, c.path, c.p.ID(), got, c.want, sortedPrivs(d.privs(c.p, c.path)))
			}
		})
	}
}

func TestLevels(t *testing.T) {
	got := levels("/vms/100")
	if len(got) != 3 || got[0] != "/" || got[1] != "/vms" || got[2] != "/vms/100" {
		t.Fatalf("levels = %v", got)
	}
	if l := levels(""); len(l) != 1 || l[0] != "/" {
		t.Fatalf("levels(\"\") = %v", l)
	}
}

func TestACLPaths(t *testing.T) {
	d := fixture()
	got := d.aclPaths(auth.Principal{UserID: "alice@pam"})
	want := map[string]bool{"/": true, "/vms/100": true, "/nodes": true, "/nodes/n2": true, "/vms/300": true, "/vms/600": true, "/vms/700": true}
	for _, p := range got {
		if !want[p] {
			t.Errorf("unexpected path %s", p)
		}
		delete(want, p)
	}
	if len(want) > 0 {
		t.Errorf("missing paths %v", want)
	}
}
