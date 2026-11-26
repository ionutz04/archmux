// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

//go:build integration

// Read-only integration test (no root): GET /nodes/{node}/network against
// the real host (sysfs, libvirt via the libvirt group). Nothing is changed.
package network

import (
	"context"
	"log/slog"
	"os"
	"testing"

	"archmox.dev/archmox/internal/access"
	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/server"
	"archmox.dev/archmox/internal/store"
	"archmox.dev/archmox/internal/tasks"
)

func TestIntegrationListReadOnly(t *testing.T) {
	if os.Getenv("ARCHMOX_IT") != "1" {
		t.Skip("set ARCHMOX_IT=1")
	}
	lv := NewLibvirt("")
	ctx := context.Background()
	before, err := lv.ListNetworks(ctx)
	if err != nil {
		t.Skipf("libvirt unavailable: %v", err)
	}
	st := store.NewMemory()
	tm, err := tasks.Open(tasks.Options{Dir: t.TempDir(), Node: "n1", Store: st, Log: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	defer tm.Close(ctx)
	// A fake backend: this test must never write host configuration.
	m := NewModuleWith(Options{Libvirt: lv, Backend: &fakeBackend{}, Runner: newFakeIPTables(), StateDir: t.TempDir()})
	acc := access.NewModule()
	srv := server.New(&server.Deps{Node: "n1", Store: st, Tasks: tm, RBAC: acc}, acc, m)
	if err := srv.Init(ctx); err != nil {
		t.Fatal(err)
	}
	e := &env{t: t, srv: srv}
	got := e.list()
	if got["enp86s0"].Type != api.NetPhysical {
		t.Errorf("enp86s0 not listed as physical: %+v", got["enp86s0"])
	}
	for _, n := range []string{"default", "sportradar"} {
		if c := got[n]; c.Type != api.NetLibvirt || c.Libvirt == nil || c.Libvirt.Bridge == "" {
			t.Errorf("%s: %+v", n, c)
		}
	}
	var leases []Lease
	if c := e.call("GET", "/nodes/n1/network/default/leases", nil, &leases); c != 200 {
		t.Errorf("leases: %d", c)
	}
	after, _ := lv.ListNetworks(ctx)
	if len(after) != len(before) {
		t.Fatal("libvirt networks changed")
	}
	for i := range before {
		if before[i].InactiveXML != after[i].InactiveXML || before[i].Autostart != after[i].Autostart {
			t.Fatalf("libvirt network %s changed", before[i].Name)
		}
	}
}
