// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"archmox.dev/archmox/internal/auth"
	"archmox.dev/archmox/internal/config"
	"archmox.dev/archmox/internal/server"
	"archmox.dev/archmox/internal/store"
)

// TestRouteRegistration initialises every module exactly as the daemon
// does. ServeMux pattern conflicts between modules surface here as errors.
func TestRouteRegistration(t *testing.T) {
	cfg := config.Defaults()
	cfg.Node.Name = "n1"
	cfg.Paths.StateDir = t.TempDir()
	srv, closeFn, err := buildServer(context.Background(), cfg, store.NewMemory(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer closeFn()

	seen := map[string]bool{}
	for _, rt := range srv.Routes() {
		key := rt.Method + " " + rt.Pattern
		if seen[key] {
			t.Errorf("duplicate route %s", key)
		}
		seen[key] = true
		if !strings.HasPrefix(rt.Pattern, "/") || strings.HasPrefix(rt.Pattern, server.Prefix) {
			t.Errorf("%s: pattern must be relative to %s and start with /", key, server.Prefix)
		}
		if rt.NodeLocal && !strings.Contains(rt.Pattern, "{node}") {
			t.Errorf("%s: NodeLocal route without {node}", key)
		}
	}
	for _, want := range []string{"GET /version", "GET /nodes/{node}/tasks", "DELETE /nodes/{node}/tasks/{upid}"} {
		if !seen[want] {
			t.Errorf("missing route %s", want)
		}
	}

	// Smoke: root over peercred gets /version; no transport identity is 401.
	req := httptest.NewRequest("GET", "/api/v1/version", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req.WithContext(server.WithConnInfo(req.Context(), auth.ConnInfo{PeerUID: 0})))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"node":"n1"`) {
		t.Fatalf("version: %d %s", rec.Code, rec.Body)
	}
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/api/v1/version", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("no conn info: %d", rec.Code)
	}
}

func TestDuplicateRouteIsAnError(t *testing.T) {
	d := &server.Deps{Node: "n1"}
	srv := server.New(d, nil, dupModule{}, dupModule{})
	if err := srv.Init(context.Background()); err == nil || !strings.Contains(err.Error(), "/dup") {
		t.Fatalf("want conflict error, got %v", err)
	}
}

type dupModule struct{ server.NopModule }

func (dupModule) Routes(r server.Router) {
	r.Add(server.Route{Method: "GET", Pattern: "/dup", Handler: func(*server.Request) (any, error) { return nil, nil }})
}
