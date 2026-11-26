// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package network

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"archmox.dev/archmox/internal/access"
	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/apply"
	"archmox.dev/archmox/internal/auth"
	"archmox.dev/archmox/internal/server"
	"archmox.dev/archmox/internal/store"
	"archmox.dev/archmox/internal/tasks"
)

type env struct {
	t   *testing.T
	srv *server.Server
	m   *Module
	be  *fakeBackend
	lv  *fakeLibvirt
	ipt *fakeIPTables
	st  store.Store
	tm  *tasks.LocalManager
	reg *apply.Registry
}

func newEnv(t *testing.T) *env {
	t.Helper()
	st := store.NewMemory()
	tm, err := tasks.Open(tasks.Options{Dir: t.TempDir(), Node: "n1", Store: st, Log: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { tm.Close(context.Background()) })
	e := &env{t: t, be: &fakeBackend{}, lv: newFakeLibvirt(t), ipt: newFakeIPTables(), st: st, tm: tm, reg: apply.NewRegistry()}
	e.m = NewModuleWith(Options{Host: fakeSys(t), Libvirt: e.lv, Backend: e.be, Runner: e.ipt, StateDir: t.TempDir()})
	acc := access.NewModule()
	e.srv = server.New(&server.Deps{Node: "n1", Store: st, Tasks: tm, RBAC: acc, Apply: e.reg}, acc, e.m)
	if err := e.srv.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	return e
}

func (e *env) call(method, path string, body any, out any) int {
	e.t.Helper()
	var rd *bytes.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	} else {
		rd = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, "/api/v1"+path, rd)
	req = req.WithContext(server.WithConnInfo(req.Context(), auth.ConnInfo{PeerUID: 0}))
	rec := httptest.NewRecorder()
	e.srv.Handler().ServeHTTP(rec, req)
	if out != nil && rec.Code < 300 {
		if s, ok := out.(*string); ok {
			*s = rec.Body.String()
		} else if err := json.Unmarshal(rec.Body.Bytes(), out); err != nil {
			e.t.Fatalf("%s %s: %v: %s", method, path, err, rec.Body)
		}
	}
	if rec.Code >= 300 && out == nil {
		e.t.Logf("%s %s -> %d %s", method, path, rec.Code, rec.Body)
	}
	return rec.Code
}

func (e *env) list() map[string]api.NetworkConfig {
	var l []api.NetworkConfig
	if c := e.call("GET", "/nodes/n1/network", nil, &l); c != 200 {
		e.t.Fatalf("list: %d", c)
	}
	out := map[string]api.NetworkConfig{}
	for _, n := range l {
		out[n.ID] = n
	}
	return out
}

func TestListShowsPhysicalAndDiscoveredLibvirt(t *testing.T) {
	e := newEnv(t)
	l := e.list()
	if l["enp86s0"].Type != api.NetPhysical || l["enp86s0"].CIDR != "192.168.88.20/24" {
		t.Fatalf("enp86s0: %+v", l["enp86s0"])
	}
	if l["wlo1"].Type != api.NetPhysical {
		t.Fatalf("wlo1 missing")
	}
	for _, n := range []string{"default", "sportradar"} {
		c := l[n]
		if c.Type != api.NetLibvirt || c.Libvirt == nil || c.ManagedBy != "" || c.Libvirt.Adopted {
			t.Fatalf("%s: %+v", n, c)
		}
	}
	if l["default"].Libvirt.Bridge != "virbr0" {
		t.Fatalf("default bridge: %+v", l["default"].Libvirt)
	}
	if _, ok := l["virbr0"]; ok {
		t.Fatal("foreign bridges must not be listed as archmox networks")
	}
	// The libvirt networks are read-only here.
	if c := e.call("PUT", "/nodes/n1/network/default", map[string]any{"comments": "x"}, nil); c != http.StatusConflict {
		t.Fatalf("update default: %d", c)
	}
	if c := e.call("DELETE", "/nodes/n1/network/sportradar", nil, nil); c != http.StatusConflict {
		t.Fatalf("delete sportradar: %d", c)
	}
	var leases []Lease
	if c := e.call("GET", "/nodes/n1/network/default/leases", nil, &leases); c != 200 || len(leases) != 1 {
		t.Fatalf("leases: %d %v", c, leases)
	}
}

func TestValidationRefusesUplinkAndForeign(t *testing.T) {
	e := newEnv(t)
	cases := []struct {
		body  map[string]any
		field string
	}{
		{map[string]any{"id": "vmbr0", "type": "bridge", "bridge_ports": []string{"enp86s0"}}, "bridge_ports"},
		{map[string]any{"id": "amxtbr0", "type": "bridge", "bridge_ports": []string{"wlo1"}}, "bridge_ports"},
		{map[string]any{"id": "virbr7", "type": "bridge"}, "id"},
		{map[string]any{"id": "docker5", "type": "bridge"}, "id"},
		{map[string]any{"id": "enp86s0", "type": "bridge"}, "id"},
		{map[string]any{"id": "amxtbr0", "type": "bridge", "method": "static", "cidr": "10.250.0.1/24", "gateway": "10.250.0.254"}, "gateway"},
		{map[string]any{"id": "amxtbond0", "type": "bond", "slaves": []string{"amxtest1"}}, "bond_mode"},
		{map[string]any{"id": "amxtbr0.5", "type": "vlan", "vlan_raw_device": "nope0", "vlan_id": 5}, "vlan_raw_device"},
		{map[string]any{"id": "amxtbr0", "type": "bridge", "bridge_ports": []string{"virbr0"}}, "bridge_ports"},
	}
	for _, tc := range cases {
		req := httptest.NewRequest("POST", "/api/v1/nodes/n1/network", strings.NewReader(mustJSON(tc.body)))
		req = req.WithContext(server.WithConnInfo(req.Context(), auth.ConnInfo{PeerUID: 0}))
		rec := httptest.NewRecorder()
		e.srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("%v: want 422, got %d %s", tc.body, rec.Code, rec.Body)
			continue
		}
		var pe api.Error
		_ = json.Unmarshal(rec.Body.Bytes(), &pe)
		if pe.Fields[tc.field] == "" {
			t.Errorf("%v: want field %s, got %v", tc.body, tc.field, pe.Fields)
		}
	}
	// takeover allows the uplink (not applied in this test).
	if c := e.call("POST", "/nodes/n1/network", map[string]any{"id": "vmbr0", "type": "bridge", "bridge_ports": []string{"enp86s0"}, "takeover": true}, nil); c != 200 {
		t.Fatalf("takeover: %d", c)
	}
}

func mustJSON(v any) string { b, _ := json.Marshal(v); return string(b) }

func TestPendingApplyConfirm(t *testing.T) {
	e := newEnv(t)
	ufw := &fakeUFW{active: true, rules: []string{"allow 22/tcp"}}
	e.m.ufw = &UFW{Run: ufw}
	before := e.ipt.snapshot()
	var created api.NetworkConfig
	if c := e.call("POST", "/nodes/n1/network", map[string]any{"id": "amxtbr0", "type": "bridge", "method": "static", "cidr": "10.250.0.1/24"}, &created); c != 200 {
		t.Fatalf("create: %d", c)
	}
	if !created.Pending || !created.Autostart {
		t.Fatalf("created: %+v", created)
	}
	var diff string
	if c := e.call("GET", "/nodes/n1/network/diff", nil, &diff); c != 200 || !strings.Contains(diff, "+ amxtbr0") {
		t.Fatalf("diff %d: %q", c, diff)
	}
	// Resolve ignores pending bridges.
	if _, err := e.m.Resolve(context.Background(), "amxtbr0"); !api.IsCode(err, api.CodeNotFound) {
		t.Fatalf("resolve pending: %v", err)
	}
	var ap api.NetworkApply
	if c := e.call("POST", "/nodes/n1/network/apply", map[string]any{"timeout": 30}, &ap); c != 200 {
		t.Fatalf("apply: %d", c)
	}
	if ap.ApplyID == "" || ap.UPID == "" || time.Until(ap.RevertAt) < 20*time.Second {
		t.Fatalf("apply result: %+v", ap)
	}
	if n := e.list()["amxtbr0"]; n.Pending {
		t.Fatalf("still pending after apply: %+v", n)
	}
	rules := e.ipt.snapshot()
	if len(rules) != len(before)+2 || !strings.Contains(rules[0], `"archmox:amxtbr0"`) {
		t.Fatalf("DOCKER-USER: %v", rules)
	}
	if !ufw.has("allow in on amxtbr0 comment 'archmox:amxtbr0'") {
		t.Fatalf("ufw: %v", ufw.rules)
	}
	// mutations are refused while waiting for confirmation
	if c := e.call("POST", "/nodes/n1/network", map[string]any{"id": "amxtbr1", "type": "bridge"}, nil); c != http.StatusConflict {
		t.Fatalf("create during apply: %d", c)
	}
	if c := e.call("POST", "/nodes/n1/network/confirm", map[string]any{"apply_id": "bogus"}, nil); c != http.StatusGone {
		t.Fatalf("bogus confirm: %d", c)
	}
	if c := e.call("POST", "/nodes/n1/network/confirm", map[string]any{"apply_id": ap.ApplyID}, nil); c != 204 {
		t.Fatalf("confirm: %d", c)
	}
	task, err := e.tm.Wait(context.Background(), ap.UPID)
	if err != nil || task.ExitStatus != "OK" {
		t.Fatalf("task: %+v %v", task, err)
	}
	if a, r, cm := e.be.counts(); a != 1 || r != 0 || cm != 1 {
		t.Fatalf("backend counts apply=%d restore=%d commit=%d", a, r, cm)
	}
	if c := e.call("POST", "/nodes/n1/network/confirm", map[string]any{"apply_id": ap.ApplyID}, nil); c != http.StatusGone {
		t.Fatalf("second confirm: %d", c)
	}
	att, err := e.m.Resolve(context.Background(), "amxtbr0")
	if err != nil || att.Kind != "bridge" || att.Bridge != "amxtbr0" {
		t.Fatalf("resolve: %+v %v", att, err)
	}
	if id, ok, _ := e.m.FindByBridge(context.Background(), "amxtbr0"); !ok || id != "amxtbr0" {
		t.Fatalf("FindByBridge")
	}

	// delete -> pending -> apply removes the docker rules again
	if c := e.call("DELETE", "/nodes/n1/network/amxtbr0", nil, nil); c != 204 {
		t.Fatalf("delete: %d", c)
	}
	if !e.list()["amxtbr0"].Pending {
		t.Fatal("delete must be pending")
	}
	if c := e.call("POST", "/nodes/n1/network/apply", map[string]any{"timeout": 0}, &ap); c != 200 {
		t.Fatalf("apply delete: %d", c)
	}
	if _, ok := e.list()["amxtbr0"]; ok {
		t.Fatal("amxtbr0 still listed")
	}
	if got := e.ipt.snapshot(); strings.Join(got, "\n") != strings.Join(before, "\n") {
		t.Fatalf("DOCKER-USER changed:\nbefore %v\nafter %v", before, got)
	}
	if len(ufw.rules) != 1 || ufw.rules[0] != "allow 22/tcp" {
		t.Fatalf("ufw after delete: %v", ufw.rules)
	}
}

func TestApplyRevertsWithoutConfirm(t *testing.T) {
	e := newEnv(t)
	before := e.ipt.snapshot()
	if c := e.call("POST", "/nodes/n1/network", map[string]any{"id": "amxtbr0", "type": "bridge"}, nil); c != 200 {
		t.Fatalf("create: %d", c)
	}
	ap, err := e.m.startApply(context.Background(), auth.Principal{UserID: "root@pam"}, 300*time.Millisecond, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(e.m.stateDir, "apply.json")); err != nil {
		t.Fatalf("apply record: %v", err)
	}
	task, _ := e.tm.Wait(context.Background(), ap.UPID)
	if task.ExitStatus == "OK" || !strings.Contains(task.ExitStatus, "restored") {
		t.Fatalf("task: %+v", task)
	}
	if _, r, cm := e.be.counts(); r != 1 || cm != 0 {
		t.Fatalf("restore=%d commit=%d", r, cm)
	}
	n := e.list()["amxtbr0"]
	if !n.Pending {
		t.Fatalf("after revert the change must be pending again: %+v", n)
	}
	if got := e.ipt.snapshot(); strings.Join(got, "\n") != strings.Join(before, "\n") {
		t.Fatalf("DOCKER-USER not restored: %v", got)
	}
	if _, err := os.Stat(filepath.Join(e.m.stateDir, "apply.json")); !os.IsNotExist(err) {
		t.Fatalf("record not removed: %v", err)
	}
	if c := e.call("POST", "/nodes/n1/network/confirm", map[string]any{"apply_id": ap.ApplyID}, nil); c != http.StatusGone {
		t.Fatalf("late confirm: %d", c)
	}
	// discard
	if c := e.call("DELETE", "/nodes/n1/network", nil, nil); c != 204 {
		t.Fatal("revert pending")
	}
	if _, ok := e.list()["amxtbr0"]; ok {
		t.Fatal("pending not discarded")
	}
}

func TestApplyFailureRollsBack(t *testing.T) {
	e := newEnv(t)
	e.call("POST", "/nodes/n1/network", map[string]any{"id": "amxtbr0", "type": "bridge"}, nil)
	e.be.failNext = api.BadRequest("boom")
	if c := e.call("POST", "/nodes/n1/network/apply", map[string]any{"timeout": 10}, nil); c != 400 {
		t.Fatalf("apply: %d", c)
	}
	if _, r, _ := e.be.counts(); r != 1 {
		t.Fatalf("restore not called")
	}
	if !e.list()["amxtbr0"].Pending {
		t.Fatal("change must stay pending")
	}
	if e.m.active != nil {
		t.Fatal("no apply may stay active")
	}
}

func TestRecoverAfterRestart(t *testing.T) {
	e := newEnv(t)
	e.call("POST", "/nodes/n1/network", map[string]any{"id": "amxtbr0", "type": "bridge"}, nil)
	if _, err := e.m.startApply(context.Background(), auth.Principal{UserID: "root@pam"}, time.Hour, ""); err != nil {
		t.Fatal(err)
	}
	// Simulate a restart: a new module over the same store and state dir.
	m2 := NewModuleWith(Options{Host: e.m.host, Libvirt: e.lv, Backend: e.be, Runner: e.ipt, StateDir: e.m.stateDir})
	if err := m2.Init(context.Background(), &server.Deps{Node: "n1", Store: e.st, Tasks: e.tm, Log: slog.New(slog.DiscardHandler)}); err != nil {
		t.Fatal(err)
	}
	if err := m2.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer m2.Stop(context.Background())
	if _, r, _ := e.be.counts(); r != 1 {
		t.Fatal("restart must revert the unconfirmed apply")
	}
	st, _ := m2.load(context.Background())
	if _, ok := st.pending["amxtbr0"]; !ok {
		t.Fatal("change must be pending again")
	}
	if _, ok := st.applied["amxtbr0"]; ok {
		t.Fatal("applied doc must be removed")
	}
}

func TestUpdateAndDigest(t *testing.T) {
	e := newEnv(t)
	e.call("POST", "/nodes/n1/network", map[string]any{"id": "amxtbr0", "type": "bridge", "method": "static", "cidr": "10.250.0.1/24"}, nil)
	e.call("POST", "/nodes/n1/network/apply", map[string]any{"timeout": 0}, nil)
	n := e.list()["amxtbr0"]
	var res map[string]any
	if c := e.call("PUT", "/nodes/n1/network/amxtbr0", map[string]any{"comments": "test", "digest": "ffff"}, nil); c != http.StatusConflict {
		t.Fatalf("digest mismatch: %d", c)
	}
	if c := e.call("PUT", "/nodes/n1/network/amxtbr0", map[string]any{"comments": "test", "digest": n.Digest}, &res); c != 200 || res["changed"] != true {
		t.Fatalf("update: %d %v", c, res)
	}
	if c := e.call("PUT", "/nodes/n1/network/amxtbr0", map[string]any{"comments": "test"}, &res); c != 200 || res["changed"] != false {
		t.Fatalf("idempotent update: %d %v", c, res)
	}
	n = e.list()["amxtbr0"]
	if !n.Pending || n.Comments != "test" || n.CIDR != "10.250.0.1/24" {
		t.Fatalf("after update: %+v", n)
	}
	// delete a field -> back to applied -> pending dropped
	if c := e.call("PUT", "/nodes/n1/network/amxtbr0", map[string]any{"delete": []string{"comments"}}, &res); c != 200 {
		t.Fatalf("delete field: %d", c)
	}
	if n := e.list()["amxtbr0"]; n.Pending {
		t.Fatalf("pending should be dropped when equal to applied: %+v", n)
	}
	// guests using it block deletion
	e.st.Put(context.Background(), store.KeyVM(9001), []byte(`{"vmid":9001,"node":"n1","nets":{"net0":{"network":"amxtbr0","model":"virtio"}}}`), store.AnyRevision)
	if c := e.call("DELETE", "/nodes/n1/network/amxtbr0", nil, nil); c != http.StatusConflict {
		t.Fatalf("delete in use: %d", c)
	}
}

func TestLibvirtCreateUpdateDelete(t *testing.T) {
	e := newEnv(t)
	body := map[string]any{"id": "amxtest0", "type": "libvirt", "libvirt": map[string]any{"bridge": "amxtbr5", "forward": "isolated", "cidr": "10.250.5.1/24", "dhcp_range": []string{"10.250.5.10", "10.250.5.99"}}}
	var c0 api.NetworkConfig
	if c := e.call("POST", "/nodes/n1/network", body, &c0); c != 200 {
		t.Fatalf("create: %d", c)
	}
	if !c0.Active || !c0.Autostart || c0.Libvirt.Bridge != "amxtbr5" || c0.Pending {
		t.Fatalf("created: %+v %+v", c0, c0.Libvirt)
	}
	if c := e.call("POST", "/nodes/n1/network", body, nil); c != http.StatusConflict {
		t.Fatalf("duplicate: %d", c)
	}
	att, err := e.m.Resolve(context.Background(), "amxtest0")
	if err != nil || att.Kind != "network" || att.Bridge != "amxtbr5" || att.LibvirtNetwork != "amxtest0" {
		t.Fatalf("resolve: %+v %v", att, err)
	}
	var res map[string]any
	if c := e.call("PUT", "/nodes/n1/network/amxtest0", map[string]any{"libvirt": map[string]any{"bridge": "amxtbr5", "forward": "isolated", "cidr": "10.250.5.1/24", "dhcp_range": []string{"10.250.5.20", "10.250.5.30"}}, "autostart": false}, &res); c != 200 || res["changed"] != true {
		t.Fatalf("update: %d %v", c, res)
	}
	n, _ := e.lv.GetNetwork(context.Background(), "amxtest0")
	if !strings.Contains(n.XML, "10.250.5.20") || n.Autostart {
		t.Fatalf("libvirt not updated: %+v", n)
	}
	if !strings.Contains(n.XML, MetadataNS) {
		t.Fatal("metadata marker lost on merge")
	}
	if c := e.call("DELETE", "/nodes/n1/network/amxtest0", nil, nil); c != 204 {
		t.Fatalf("delete: %d", c)
	}
	if _, err := e.lv.GetNetwork(context.Background(), "amxtest0"); err == nil {
		t.Fatal("not undefined")
	}
	ents, _ := e.st.List(context.Background(), "/network/")
	if len(ents) != 0 {
		t.Fatalf("store not clean: %v", ents)
	}
}

func TestRegisterLibvirt(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	n, _ := e.lv.GetNetwork(ctx, "default")
	before := n.XML
	c, err := e.m.RegisterLibvirt(ctx, "default", n.InactiveXML)
	if err != nil {
		t.Fatal(err)
	}
	if !c.Libvirt.Adopted || c.Libvirt.Bridge != "virbr0" || c.ManagedBy != "adopt" || !c.Autostart {
		t.Fatalf("registered: %+v %+v", c, c.Libvirt)
	}
	c2, err := e.m.RegisterLibvirt(ctx, "default", n.InactiveXML)
	if err != nil || c2.ID != c.ID {
		t.Fatalf("idempotent: %v", err)
	}
	if id, ok, _ := e.m.FindByLibvirtNetwork(ctx, "default"); !ok || id != "default" {
		t.Fatal("FindByLibvirtNetwork")
	}
	if id, ok, _ := e.m.FindByBridge(ctx, "virbr0"); !ok || id != "default" {
		t.Fatal("FindByBridge virbr0")
	}
	l := e.list()["default"]
	if l.ManagedBy != "adopt" || !l.Libvirt.Adopted || !l.Active {
		t.Fatalf("list adopted: %+v %+v", l, l.Libvirt)
	}
	if c := e.call("PUT", "/nodes/n1/network/default", map[string]any{"comments": "x"}, nil); c != http.StatusConflict {
		t.Fatalf("adopted networks are read-only: %d", c)
	}
	if n2, _ := e.lv.GetNetwork(ctx, "default"); n2.XML != before {
		t.Fatal("libvirt changed by registration")
	}
	x, err := e.st.Get(ctx, store.KeyNetworkBaseXML("n1", "default"))
	if err != nil || !strings.Contains(string(x.Value), "virbr0") {
		t.Fatalf("base XML: %v", err)
	}
	// unmanaged libvirt networks still resolve (read-only)
	att, err := e.m.Resolve(ctx, "sportradar")
	if err != nil || att.Bridge != "virbr-sr" {
		t.Fatalf("resolve sportradar: %+v %v", att, err)
	}
}

func TestReconciler(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	rc, ok := e.reg.Get("network")
	if !ok {
		t.Fatal("reconciler not registered")
	}
	desired := []json.RawMessage{
		json.RawMessage(`{"id":"amxtbr0","type":"bridge","method":"static","cidr":"10.250.0.1/24"}`),
		json.RawMessage(`{"id":"amxtest0","type":"libvirt","libvirt":{"forward":"isolated","bridge":"amxtbr5","cidr":"10.250.5.1/24"}}`),
		json.RawMessage(`{"id":"other","node":"n2","type":"bridge"}`),
	}
	ch, err := rc.Plan(ctx, desired, "config", false)
	if err != nil {
		t.Fatal(err)
	}
	if len(ch) != 2 || ch[0].Action != "create" || !ch[0].Pending || ch[1].Action != "create" || ch[1].Pending {
		t.Fatalf("plan: %+v", ch)
	}
	if err := rc.Apply(ctx, ch, desired, "config", t.Logf); err != nil {
		t.Fatal(err)
	}
	ch, _ = rc.Plan(ctx, desired, "config", false)
	for _, c := range ch {
		if c.Action != "noop" {
			t.Fatalf("second plan not noop: %+v", ch)
		}
	}
	if m := e.list(); m["amxtbr0"].ManagedBy != "config" || m["amxtest0"].ManagedBy != "config" {
		t.Fatalf("managed_by: %+v", m)
	}
	// prune removes only owned objects
	ch, _ = rc.Plan(ctx, desired[:1], "config", true)
	var del []string
	for _, c := range ch {
		if c.Action == "delete" {
			del = append(del, c.ID)
		}
	}
	if strings.Join(del, ",") != "amxtest0" {
		t.Fatalf("prune: %+v", ch)
	}
	ch, _ = rc.Plan(ctx, desired[:1], "ansible", true)
	for _, c := range ch {
		if c.Action == "delete" {
			t.Fatalf("prune with other owner deleted %s", c.ID)
		}
	}
}

func TestResourcesListOnlyManagedNetworksWithLiveStatus(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	if rows, err := e.m.Resources(ctx); err != nil || len(rows) != 0 {
		t.Fatalf("nothing managed yet: %+v %v", rows, err)
	}
	n, _ := e.lv.GetNetwork(ctx, "default")
	if _, err := e.m.RegisterLibvirt(ctx, "default", n.InactiveXML); err != nil {
		t.Fatal(err)
	}
	rows, err := e.m.Resources(ctx)
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows: %+v %v", rows, err)
	}
	if r := rows[0]; r.ID != "network/n1/default" || r.Type != "network" || r.Name != "default" || r.Node != "n1" || r.Status != "active" {
		t.Fatalf("row: %+v", r)
	}
}

// ctxUFW fails like exec.CommandContext once the context is done.
type ctxUFW struct{ *fakeUFW }

func (c ctxUFW) Run(ctx context.Context, stdin []byte, name string, args ...string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return c.fakeUFW.Run(ctx, stdin, name, args...)
}

// A browser on the node itself drops in-flight requests when a new bridge
// appears (ERR_NETWORK_CHANGED). The network must still be completed,
// including its ufw allow rule.
func TestCreateLibvirtCompletesAfterClientGone(t *testing.T) {
	e := newEnv(t)
	ufw := &fakeUFW{active: true}
	e.m.ufw = &UFW{Run: ctxUFW{ufw}}
	b, _ := json.Marshal(map[string]any{"id": "amxtest0", "type": "libvirt", "libvirt": map[string]any{"bridge": "amxtbr5", "forward": "isolated", "cidr": "10.250.5.1/24"}})
	ctx, cancel := context.WithCancel(server.WithConnInfo(context.Background(), auth.ConnInfo{PeerUID: 0}))
	cancel() // the client is already gone when the handler runs
	req := httptest.NewRequest("POST", "/api/v1/nodes/n1/network", bytes.NewReader(b)).WithContext(ctx)
	e.srv.Handler().ServeHTTP(httptest.NewRecorder(), req)
	if !ufw.has("allow in on amxtbr5 comment 'archmox:amxtbr5'") {
		t.Fatalf("ufw rule missing after client disconnect: %v", ufw.rules)
	}
}

// The client may choose the apply id, so it can confirm even when the
// response to POST /apply never reaches it.
func TestApplyWithClientChosenID(t *testing.T) {
	e := newEnv(t)
	e.call("POST", "/nodes/n1/network", map[string]any{"id": "amxtbr0", "type": "bridge"}, nil)
	if c := e.call("POST", "/nodes/n1/network/apply", map[string]any{"timeout": 30, "apply_id": "NOT-HEX"}, nil); c != http.StatusUnprocessableEntity {
		t.Fatalf("invalid apply_id: %d", c)
	}
	if c := e.call("POST", "/nodes/n1/network/apply", map[string]any{"timeout": 30, "apply_id": "0123456789abcdef"}, nil); c != 200 {
		t.Fatalf("apply: %d", c)
	}
	if c := e.call("POST", "/nodes/n1/network/confirm", map[string]any{"apply_id": "0123456789abcdef"}, nil); c != 204 {
		t.Fatalf("confirm with client id: %d", c)
	}
}
