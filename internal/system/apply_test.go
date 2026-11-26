// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package system_test

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http/httptest"
	"testing"
	"time"

	"archmox.dev/archmox/internal/access"
	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/apply"
	"archmox.dev/archmox/internal/auth"
	"archmox.dev/archmox/internal/config"
	"archmox.dev/archmox/internal/events"
	"archmox.dev/archmox/internal/server"
	"archmox.dev/archmox/internal/store"
	"archmox.dev/archmox/internal/system"
	"archmox.dev/archmox/internal/tasks"
)

type applyEnv struct {
	t   *testing.T
	srv *server.Server
	tm  *tasks.LocalManager
	st  *store.Memory
	bus events.Bus
}

func newApplyEnv(t *testing.T, cfg *config.Config) *applyEnv {
	t.Helper()
	st := store.NewMemory()
	bus := events.NewBus()
	tm, err := tasks.Open(tasks.Options{Dir: t.TempDir(), Node: "n1", Store: st, Events: bus, Log: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { tm.Close(context.Background()) })
	if cfg == nil {
		cfg = config.Defaults()
		cfg.Node.Name = "n1"
	}
	acc := access.NewModule()
	deps := &server.Deps{Config: cfg, Node: "n1", Store: st, Tasks: tm, Events: bus, RBAC: acc, Apply: apply.NewRegistry(), Log: slog.New(slog.DiscardHandler)}
	srv := server.New(deps, acc, system.NewModule(), acc)
	if err := srv.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := srv.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	return &applyEnv{t: t, srv: srv, tm: tm, st: st, bus: bus}
}

func (e *applyEnv) apply(body string, ci auth.ConnInfo) (int, api.ApplyResult) {
	e.t.Helper()
	req := httptest.NewRequest("POST", "/api/v1/apply", bytes.NewBufferString(body))
	req = req.WithContext(server.WithConnInfo(req.Context(), ci))
	rec := httptest.NewRecorder()
	e.srv.Handler().ServeHTTP(rec, req)
	var res api.ApplyResult
	if rec.Code == 200 {
		if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
			e.t.Fatal(err)
		}
		if res.UPID != "" {
			tk, err := e.tm.Wait(context.Background(), res.UPID)
			if err != nil || tk.Status != api.TaskOK {
				lines, _, _ := e.tm.Log(context.Background(), res.UPID, 0, 0)
				e.t.Fatalf("apply task %v %+v: %v", err, tk, lines)
			}
		}
	} else {
		e.t.Logf("apply: %d %s", rec.Code, rec.Body)
	}
	return rec.Code, res
}

var rootConn = auth.ConnInfo{PeerUID: 0}

const desired = `{
  "owner": "ansible",
  "roles": [{"roleid": "Snap", "privs": ["VM.Snapshot", "VM.Audit"]}],
  "groups": [{"groupid": "admins", "comment": "admins"}],
  "users": [{"userid": "ionutz@pam", "groups": ["admins"], "email": "i@example.com"}],
  "acl": [{"path": "/", "type": "group", "ugid": "admins", "roleid": "Administrator"},
          {"path": "/vms", "type": "user", "ugid": "ionutz@pam", "roleid": "Snap", "propagate": false}],
  "pools": [{"poolid": "lab", "vms": [9002, 9001]}]
}`

func countActions(res api.ApplyResult) map[string]int {
	out := map[string]int{}
	for _, c := range res.Changes {
		out[c.Action]++
	}
	return out
}

func TestApplyIdempotentAndDryRun(t *testing.T) {
	e := newApplyEnv(t, nil)
	// dry run: plan without side effects
	code, res := e.apply(`{"dry_run": true, `+desired[1:], rootConn)
	if code != 200 || !res.Changed || res.UPID != "" || countActions(res)["create"] != 6 {
		t.Fatalf("dry run: %d %+v", code, res)
	}
	if _, err := e.st.Get(context.Background(), store.KeyUser("ionutz@pam")); !api.IsCode(err, api.CodeNotFound) {
		t.Fatal("dry run created a user")
	}
	code, res = e.apply(desired, rootConn)
	if code != 200 || !res.Changed || res.UPID == "" {
		t.Fatalf("first apply: %d %+v", code, res)
	}
	var u api.User
	ent, err := e.st.Get(context.Background(), store.KeyUser("ionutz@pam"))
	if err != nil {
		t.Fatal(err)
	}
	_ = json.Unmarshal(ent.Value, &u)
	if !u.Enable || u.ManagedBy != "ansible" || len(u.Groups) != 1 {
		t.Fatalf("user: %+v", u)
	}
	code, res = e.apply(desired, rootConn)
	if code != 200 || res.Changed || res.UPID != "" || countActions(res)["noop"] != len(res.Changes) {
		t.Fatalf("second apply should be a noop: %d %+v", code, res)
	}
	// change one field: only that object updates
	code, res = e.apply(`{"owner":"ansible","users":[{"userid":"ionutz@pam","email":"new@example.com"}]}`, rootConn)
	if code != 200 || !res.Changed || len(res.Changes) != 1 || res.Changes[0].Action != "update" || res.Changes[0].Fields["email"] == "" {
		t.Fatalf("update: %+v", res)
	}
	// omitted fields are left unchanged (groups still set)
	ent, _ = e.st.Get(context.Background(), store.KeyUser("ionutz@pam"))
	_ = json.Unmarshal(ent.Value, &u)
	if len(u.Groups) != 1 || u.Email != "new@example.com" {
		t.Fatalf("partial update lost fields: %+v", u)
	}
}

func TestApplyPruneOnlyOwned(t *testing.T) {
	e := newApplyEnv(t, nil)
	if code, _ := e.apply(desired, rootConn); code != 200 {
		t.Fatal("apply")
	}
	// objects owned by someone else / the plain API
	if code, _ := e.apply(`{"owner":"config","groups":[{"groupid":"cfg"}],"users":[{"userid":"cfg@pam"}]}`, rootConn); code != 200 {
		t.Fatal("config apply")
	}
	if code, _ := e.apply(`{"groups":[{"groupid":"manual"}]}`, rootConn); code != 200 {
		t.Fatal("api apply")
	}
	// prune with an empty desired state for owner ansible
	code, res := e.apply(`{"owner":"ansible","prune":true}`, rootConn)
	if code != 200 || countActions(res)["delete"] != 6 {
		t.Fatalf("prune: %d %+v", code, res)
	}
	for _, k := range []string{store.KeyUser("ionutz@pam"), store.KeyGroup("admins"), store.KeyRole("Snap"), store.KeyPool("lab")} {
		if _, err := e.st.Get(context.Background(), k); !api.IsCode(err, api.CodeNotFound) {
			t.Errorf("%s not pruned", k)
		}
	}
	for _, k := range []string{store.KeyUser("cfg@pam"), store.KeyGroup("cfg"), store.KeyGroup("manual")} {
		if _, err := e.st.Get(context.Background(), k); err != nil {
			t.Errorf("%s pruned although not owned by ansible: %v", k, err)
		}
	}
	// prune needs an owner
	if code, _ := e.apply(`{"prune":true}`, rootConn); code != 400 {
		t.Errorf("prune without owner: %d", code)
	}
	// unknown fields and kinds without a reconciler are rejected
	if code, _ := e.apply(`{"bogus":1}`, rootConn); code != 400 {
		t.Errorf("unknown field: %d", code)
	}
	if code, _ := e.apply(`{"vms":[{"vmid":9001,"name":"x"}]}`, rootConn); code != 501 {
		t.Errorf("missing reconciler: %d", code)
	}
}

func TestApplyPermissions(t *testing.T) {
	e := newApplyEnv(t, nil)
	if code, _ := e.apply(`{"users":[{"userid":"op@local","password":"longpassword"}],"acl":[{"path":"/access/groups","type":"user","ugid":"op@local","roleid":"UserAdmin"}]}`, rootConn); code != 200 {
		t.Fatal("setup")
	}
	// log in as op@local and try to apply outside its rights
	req := httptest.NewRequest("POST", "/api/v1/access/ticket", bytes.NewBufferString(`{"username":"op@local","password":"longpassword"}`))
	req = req.WithContext(server.WithConnInfo(req.Context(), rootConn))
	rec := httptest.NewRecorder()
	e.srv.Handler().ServeHTTP(rec, req)
	var tk api.Ticket
	if err := json.Unmarshal(rec.Body.Bytes(), &tk); err != nil || tk.Ticket == "" {
		t.Fatalf("login: %s", rec.Body)
	}
	call := func(body string) int {
		req := httptest.NewRequest("POST", "/api/v1/apply", bytes.NewBufferString(body))
		req.Header.Set("Cookie", auth.CookieTicket+"="+tk.Ticket)
		req.Header.Set(auth.HdrCSRF, tk.CSRFToken)
		req = req.WithContext(server.WithConnInfo(req.Context(), auth.ConnInfo{PeerUID: 977, FromProxy: true}))
		rec := httptest.NewRecorder()
		e.srv.Handler().ServeHTTP(rec, req)
		if rec.Code == 200 {
			var res api.ApplyResult
			_ = json.Unmarshal(rec.Body.Bytes(), &res)
			if res.UPID != "" {
				_, _ = e.tm.Wait(context.Background(), res.UPID)
			}
		}
		return rec.Code
	}
	if c := call(`{"groups":[{"groupid":"g1"}]}`); c != 200 {
		t.Errorf("group create with Group.Allocate on /access/groups: %d", c)
	}
	if c := call(`{"roles":[{"roleid":"R","privs":[]}]}`); c != 403 {
		t.Errorf("role create without Permissions.Modify: %d", c)
	}
	if c := call(`{"dry_run":true,"acl":[{"path":"/","type":"user","ugid":"op@local","roleid":"Administrator"}]}`); c != 403 {
		t.Errorf("acl escalation plan: %d", c)
	}
	// Pool.Allocate on the pool is not enough to pull a guest into it.
	if code, _ := e.apply(`{"acl":[{"path":"/pool","type":"user","ugid":"op@local","roleid":"PoolAdmin"}]}`, rootConn); code != 200 {
		t.Fatal("grant PoolAdmin")
	}
	if c := call(`{"pools":[{"poolid":"mine"}]}`); c != 200 {
		t.Errorf("empty pool with Pool.Allocate: %d", c)
	}
	if c := call(`{"pools":[{"poolid":"mine","vms":[100]}]}`); c != 403 {
		t.Errorf("pool member without VM.Allocate: %d", c)
	}
}

func TestConfigResourcesAppliedAtStart(t *testing.T) {
	cfg, err := config.Parse([]byte(`version: 1
node: {name: n1}
resources:
  users:
    - userid: ionutz@pam
      groups: [admins]
  groups:
    - groupid: admins
  acl:
    - {path: /, type: group, ugid: admins, roleid: Administrator, propagate: true}
`))
	if err != nil {
		t.Fatal(err)
	}
	e := newApplyEnv(t, cfg)
	deadline := time.Now().Add(5 * time.Second)
	for {
		ent, err := e.st.Get(context.Background(), store.KeyUser("ionutz@pam"))
		if err == nil {
			var u api.User
			_ = json.Unmarshal(ent.Value, &u)
			if u.ManagedBy != "config" {
				t.Fatalf("managed_by = %q", u.ManagedBy)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("config resources not applied")
		}
		time.Sleep(20 * time.Millisecond)
	}
}
