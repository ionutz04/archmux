// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package system_test

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"archmox.dev/archmox/internal/access"
	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/auth"
	"archmox.dev/archmox/internal/server"
	"archmox.dev/archmox/internal/store"
	"archmox.dev/archmox/internal/system"
	"archmox.dev/archmox/internal/tasks"
)

func setup(t *testing.T) (*server.Server, *tasks.LocalManager) {
	t.Helper()
	tm, err := tasks.Open(tasks.Options{Dir: t.TempDir(), Node: "n1", Store: store.NewMemory(), Log: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { tm.Close(context.Background()) })
	acc := access.NewModule()
	srv := server.New(&server.Deps{Node: "n1", Tasks: tm, RBAC: acc}, acc, system.NewModule())
	if err := srv.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	return srv, tm
}

func call(t *testing.T, srv *server.Server, method, path string, out any) int {
	t.Helper()
	req := httptest.NewRequest(method, "/api/v1"+path, nil)
	req = req.WithContext(server.WithConnInfo(req.Context(), auth.ConnInfo{PeerUID: 0}))
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if out != nil && rec.Code < 300 {
		if err := json.Unmarshal(rec.Body.Bytes(), out); err != nil {
			t.Fatalf("%s %s: %v: %s", method, path, err, rec.Body)
		}
	}
	return rec.Code
}

func TestTaskAPI(t *testing.T) {
	srv, tm := setup(t)
	ctx := context.Background()
	done, err := tm.Start(ctx, tasks.Spec{Type: "qmstart", VMID: 9001}, func(_ context.Context, l tasks.Logger) error {
		l.Printf("hello")
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	tm.Wait(ctx, done)
	block, _ := tm.Start(ctx, tasks.Spec{Type: "qmshutdown", VMID: 9002}, func(ctx context.Context, _ tasks.Logger) error {
		<-ctx.Done()
		return ctx.Err()
	})
	esc := func(u api.UPID) string { return url.PathEscape(string(u)) }

	var list []api.Task
	if c := call(t, srv, "GET", "/nodes/n1/tasks", &list); c != 200 || len(list) != 2 || list[0].UPID != block {
		t.Fatalf("list: %d %+v", c, list)
	}
	if c := call(t, srv, "GET", "/nodes/n1/tasks?running=1&limit=5", &list); c != 200 || len(list) != 1 {
		t.Fatalf("running list: %d %+v", c, list)
	}
	if c := call(t, srv, "GET", "/nodes/n1/tasks?vmid=9001", &list); c != 200 || len(list) != 1 || list[0].UPID != done {
		t.Fatalf("vmid list: %d %+v", c, list)
	}
	if c := call(t, srv, "GET", "/nodes/n1/tasks?limit=x", nil); c != 400 {
		t.Fatalf("bad limit: %d", c)
	}
	var st api.Task
	if c := call(t, srv, "GET", "/nodes/n1/tasks/"+esc(done)+"/status", &st); c != 200 || st.Status != api.TaskOK {
		t.Fatalf("status: %d %+v", c, st)
	}
	var lg api.TaskLog
	if c := call(t, srv, "GET", "/nodes/n1/tasks/"+esc(done)+"/log?start=0&limit=1", &lg); c != 200 || lg.Total != 2 || len(lg.Lines) != 1 || lg.Lines[0].T != "hello" {
		t.Fatalf("log: %d %+v", c, lg)
	}
	if c := call(t, srv, "DELETE", "/nodes/n1/tasks/"+esc(block), nil); c != 204 {
		t.Fatalf("stop: %d", c)
	}
	wctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if tk, _ := tm.Wait(wctx, block); tk.Status != api.TaskStopped {
		t.Fatalf("after stop: %+v", tk)
	}
	if c := call(t, srv, "GET", "/nodes/n1/tasks/UPID:n1:00000000:00000063:x::root@pam:/status", nil); c != 404 {
		t.Fatalf("unknown: %d", c)
	}
	if c := call(t, srv, "GET", "/nodes/n1/tasks/garbage/status", nil); c != 400 {
		t.Fatalf("garbage: %d", c)
	}
	// Another node without forwarding configured.
	if c := call(t, srv, "GET", "/nodes/other/tasks", nil); c != http.StatusNotFound {
		t.Fatalf("other node: %d", c)
	}
}
