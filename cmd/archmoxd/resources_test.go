// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package main

import (
	"context"
	"errors"
	"testing"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/store"
)

type fakeVMs map[api.VMID]api.VMStatus

func (f fakeVMs) Status(_ context.Context, id api.VMID) (api.VMStatus, error) {
	if s, ok := f[id]; ok {
		return s, nil
	}
	return api.VMStatus{}, errors.New("no such vm")
}

type fakeCTs map[api.VMID]api.CTStatus

func (f fakeCTs) Status(_ context.Context, id api.VMID) (api.CTStatus, error) {
	if s, ok := f[id]; ok {
		return s, nil
	}
	return api.CTStatus{}, errors.New("no such ct")
}

type fakeStorages []api.StorageStatus

func (f fakeStorages) NodeStatus(context.Context) ([]api.StorageStatus, error) { return f, nil }

func TestGuestResources(t *testing.T) {
	ctx := context.Background()
	st := store.NewMemory()
	put := func(k, v string) {
		if _, err := st.Put(ctx, k, []byte(v), store.AnyRevision); err != nil {
			t.Fatal(err)
		}
	}
	put(store.KeyVM(100), `{"vmid":100,"name":"ubuntu2204","node":"a","tags":["x"]}`)
	put(store.KeyVM(101), `{"vmid":101,"name":"elsewhere","node":"b"}`)
	put(store.KeyVM(102), `{"vmid":102,"name":"broken","node":"a"}`)
	put(store.KeyCT(200), `{"vmid":200,"hostname":"ct","node":"a"}`)
	src := guestResources(st, "a",
		fakeVMs{100: {Status: api.StatusRunning, CPUs: 4, MaxMem: 8 << 30, Uptime: 60}, 101: {Status: api.StatusRunning}},
		fakeCTs{200: {Status: api.StatusStopped}})
	rows, err := src(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]api.Resource{}
	for _, r := range rows {
		got[r.ID] = r
	}
	if len(got) != 2 {
		t.Fatalf("rows: %+v", rows)
	}
	if r := got["qemu/100"]; r.Status != "running" || r.MaxCPU != 4 || r.Name != "ubuntu2204" || len(r.Tags) != 1 || r.Uptime != 60 {
		t.Fatalf("vm row: %+v", r)
	}
	if r := got["lxc/200"]; r.Status != "stopped" || r.Name != "ct" {
		t.Fatalf("ct row: %+v", r)
	}
}

func TestStorageResources(t *testing.T) {
	rows, err := storageResources("a", fakeStorages{
		{Storage: "local", Enabled: true, Active: true, Total: 100, Used: 40},
		{Storage: "off", Enabled: false},
	})(context.Background())
	if err != nil || len(rows) != 2 {
		t.Fatalf("%v %+v", err, rows)
	}
	if r := rows[0]; r.ID != "storage/a/local" || r.Status != "available" || r.Disk != 40 || r.MaxDisk != 100 {
		t.Fatalf("%+v", r)
	}
	if rows[1].Status != "disabled" {
		t.Fatalf("%+v", rows[1])
	}
}
