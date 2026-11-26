// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package cluster

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/auth"
	"archmox.dev/archmox/internal/tasks"
)

// TestForwardingRealAccess runs cross-node forwarding with the real access
// module (WP-auth) as authenticator and RBAC on both members: the token
// user is authenticated on n1, the principal travels in HdrForwarded
// (base64url JSON) over member mTLS, and n2 evaluates the replicated ACL.
func TestForwardingRealAccess(t *testing.T) {
	tc := newTestCluster(t)
	tc.realAccess = true
	n1 := tc.add(1)
	n2 := tc.add(2)
	tc.accept(n1, n2)
	tc.waitMembers(n2, 2)

	mustCode := func(want, got int, body []byte, what string) {
		t.Helper()
		if got != want {
			t.Fatalf("%s: want %d, got %d: %s", what, want, got, body)
		}
	}
	code, body := n1.api("POST", "/access/users", map[string]any{"userid": "alice@pam"})
	mustCode(200, code, body, "create alice")
	token := func(id string, privsep bool) string {
		t.Helper()
		code, body := n1.api("POST", "/access/users/alice@pam/tokens/"+id, map[string]any{"privsep": privsep})
		mustCode(200, code, body, "create token "+id)
		var sec api.APITokenSecret
		if err := json.Unmarshal(body, &sec); err != nil {
			t.Fatal(err)
		}
		return "ArchmoxAPIToken=" + sec.FullTokenID + "=" + sec.Value
	}
	full := token("full", false)
	sep := token("sep", true)
	acl := func(path string) {
		t.Helper()
		code, body := n1.api("PUT", "/access/acl", api.ACLEntry{Path: path, Type: api.ACLUser, UGID: "alice@pam", RoleID: "Auditor", Propagate: true})
		mustCode(200, code, body, "acl "+path)
	}
	acl("/nodes/n1")

	echo := func(n *testNode, target, authz string, extra ...string) (int, map[string]string, []byte) {
		t.Helper()
		h := append([]string{"Authorization", authz}, extra...)
		code, body := n.api("GET", "/nodes/"+target+"/echo", nil, h...)
		var out map[string]string
		_ = json.Unmarshal(body, &out)
		return code, out, body
	}

	// Local on n1: allowed by the ACL on /nodes/n1.
	waitFor(t, "alice allowed on n1", 5*time.Second, func() bool {
		code, out, _ := echo(n1, "n1", full)
		return code == 200 && out["user"] == "alice@pam" && out["method"] == "token"
	})
	// Forwarded to n2: authenticated there as the forwarded principal,
	// denied by n2's RBAC (no ACL on /nodes/n2).
	if code, _, body := echo(n1, "n2", full); code != 403 || !strings.Contains(string(body), "/nodes/n2") {
		t.Fatalf("alice forwarded without ACL on n2: %d %s", code, body)
	}
	acl("/nodes/n2")
	waitFor(t, "alice allowed on n2 through n1", 5*time.Second, func() bool {
		code, out, _ := echo(n1, "n2", full)
		return code == 200 && out["node"] == "n2" && out["user"] == "alice@pam" && out["method"] == string(auth.MethodCluster)
	})
	// A privilege-separated token without its own ACL has no privileges
	// on n2 either: Privsep and TokenID survive forwarding.
	if code, _, body := echo(n1, "n2", sep); code != 403 {
		t.Fatalf("privsep token forwarded: %d %s", code, body)
	}
	// A client-supplied forwarded-principal header is ignored on the API
	// listener: alice stays alice.
	if code, out, body := echo(n2, "n2", full, auth.HdrForwarded, rootForwarded); code != 200 || out["user"] != "alice@pam" || out["method"] != "token" {
		t.Fatalf("spoofed header on n2: %d %s", code, body)
	}
	// Root over peercred on n1 is forwarded as root.
	var out map[string]string
	if code := n1.apiJSON("GET", "/nodes/n2/echo", nil, &out); code != 200 || out["user"] != "root@pam" || out["method"] != "cluster" {
		t.Fatalf("root forwarded: %d %+v", code, out)
	}
}

// TestClusterResourcesFanout: /cluster/resources and /cluster/tasks on one
// member include the other members' rows (fetched as the caller, without
// recursion), and an offline member shows up as an offline node row.
func TestClusterResourcesFanout(t *testing.T) {
	tc := newTestCluster(t)
	n1 := tc.add(1)
	n2 := tc.add(2)
	tc.accept(n1, n2)
	tc.waitMembers(n2, 2)

	// A task on n2 appears in n1's /cluster/tasks.
	upid, err := n2.tm.Start(context.Background(), tasks.Spec{Type: "fanouttest", ID: "x", User: "root@pam"}, func(context.Context, tasks.Logger) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	n2.waitTask(upid)
	waitFor(t, "n2's task in n1's /cluster/tasks", 5*time.Second, func() bool {
		var list []api.Task
		if n1.apiJSON("GET", "/cluster/tasks", nil, &list) != 200 {
			return false
		}
		for _, tk := range list {
			if tk.UPID == upid && tk.Node == "n2" {
				return true
			}
		}
		return false
	})
	// Without a fan-out a member never lists another member's task twice.
	var list []api.Task
	n1.apiJSON("GET", "/cluster/tasks", nil, &list)
	seen := 0
	for _, tk := range list {
		if tk.UPID == upid {
			seen++
		}
	}
	if seen != 1 {
		t.Fatalf("task listed %d times", seen)
	}

	n2.close()
	waitFor(t, "n2 offline in /cluster/resources", 10*time.Second, func() bool {
		var rows []api.Resource
		if n1.apiJSON("GET", "/cluster/resources", nil, &rows) != 200 {
			return false
		}
		for _, r := range rows {
			if r.ID == "node/n2" && r.Status == string(api.NodeOffline) {
				return true
			}
		}
		return false
	})
}
