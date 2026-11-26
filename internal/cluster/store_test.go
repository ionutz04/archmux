// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package cluster

import (
	"context"
	"testing"
	"time"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/store"
)

// TestStoreConformance runs the same suite against store.Memory and the
// raft-backed Store (single node), as WORKPLAN acceptance asks.
func TestStoreConformance(t *testing.T) {
	t.Run("memory", func(t *testing.T) { storeConformance(t, store.NewMemory()) })
	t.Run("raft", func(t *testing.T) {
		tc := newTestCluster(t)
		n := tc.add(1)
		storeConformance(t, n.node.Store())
	})
}

func storeConformance(t *testing.T, s store.Store) {
	t.Helper()
	ctx := context.Background()
	var last uint64
	check := func(rev uint64) {
		t.Helper()
		if rev <= last {
			t.Fatalf("revision went backwards or stalled: %d after %d", rev, last)
		}
		last = rev
	}

	// create
	rev, err := s.Put(ctx, "/guests/qemu/100/config", []byte(`{"name":"a"}`), store.MustNotExist)
	if err != nil {
		t.Fatal(err)
	}
	check(rev)
	if _, err := s.Put(ctx, "/guests/qemu/100/config", []byte(`{}`), store.MustNotExist); !api.IsCode(err, api.CodeConflict) {
		t.Fatalf("create of existing key: want conflict, got %v", err)
	}
	e, err := s.Get(ctx, "/guests/qemu/100/config")
	if err != nil || e.Revision != rev || string(e.Value) != `{"name":"a"}` {
		t.Fatalf("get: %+v %v", e, err)
	}
	// CAS update
	if _, err := s.Put(ctx, "/guests/qemu/100/config", []byte(`{"name":"b"}`), rev+100); !api.IsCode(err, api.CodeConflict) {
		t.Fatalf("stale CAS: want conflict, got %v", err)
	}
	rev2, err := s.Put(ctx, "/guests/qemu/100/config", []byte(`{"name":"b"}`), rev)
	if err != nil {
		t.Fatal(err)
	}
	check(rev2)
	rev3, err := s.Put(ctx, "/guests/qemu/100/config", []byte(`{"name":"c"}`), store.AnyRevision)
	if err != nil {
		t.Fatal(err)
	}
	check(rev3)
	// CAS delete
	if err := s.Delete(ctx, "/guests/qemu/100/config", rev2); !api.IsCode(err, api.CodeConflict) {
		t.Fatalf("stale delete: want conflict, got %v", err)
	}
	if err := s.Delete(ctx, "/guests/qemu/999/config", store.AnyRevision); !api.IsCode(err, api.CodeNotFound) {
		t.Fatalf("delete missing: want not_found, got %v", err)
	}
	// invalid keys
	if _, err := s.Put(ctx, "bad", []byte("{}"), store.AnyRevision); !api.IsCode(err, api.CodeBadRequest) {
		t.Fatalf("invalid key: want bad_request, got %v", err)
	}

	// Txn atomicity: second op fails, first must not be applied.
	_, err = s.Txn(ctx, []store.Op{
		{Key: "/storage/x", Value: []byte("1"), ExpectRev: store.MustNotExist},
		{Key: "/guests/qemu/100/config", Value: []byte("2"), ExpectRev: 1}, // stale
	})
	if !api.IsCode(err, api.CodeConflict) {
		t.Fatalf("txn: want conflict, got %v", err)
	}
	if _, err := s.Get(ctx, "/storage/x"); !api.IsCode(err, api.CodeNotFound) {
		t.Fatalf("txn was not atomic: /storage/x exists (%v)", err)
	}
	rev4, err := s.Txn(ctx, []store.Op{
		{Key: "/storage/x", Value: []byte("1"), ExpectRev: store.MustNotExist},
		{Key: "/storage/y", Value: []byte("2"), ExpectRev: store.MustNotExist},
		{Key: "/guests/qemu/100/config", Value: nil, ExpectRev: rev3},
	})
	if err != nil {
		t.Fatal(err)
	}
	check(rev4)
	ex, _ := s.Get(ctx, "/storage/x")
	ey, _ := s.Get(ctx, "/storage/y")
	if ex.Revision != rev4 || ey.Revision != rev4 {
		t.Fatalf("txn entries must share the revision: %d %d %d", ex.Revision, ey.Revision, rev4)
	}
	if _, err := s.Get(ctx, "/guests/qemu/100/config"); !api.IsCode(err, api.CodeNotFound) {
		t.Fatalf("deleted key still there: %v", err)
	}
	list, err := s.List(ctx, "/storage/")
	if err != nil || len(list) != 2 || list[0].Key != "/storage/x" || list[1].Key != "/storage/y" {
		t.Fatalf("list: %+v %v", list, err)
	}
	if err := s.ReadBarrier(ctx); err != nil {
		t.Fatalf("read barrier: %v", err)
	}

	// Watch ordering
	wctx, cancel := context.WithCancel(ctx)
	defer cancel()
	ch, err := s.Watch(wctx, "/network/")
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		if _, err := s.Put(ctx, "/network/n1/br"+string(rune('a'+i)), []byte("{}"), store.AnyRevision); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.Put(ctx, "/storage/z", []byte("{}"), store.AnyRevision); err != nil { // not watched
		t.Fatal(err)
	}
	if err := s.Delete(ctx, "/network/n1/bra", store.AnyRevision); err != nil {
		t.Fatal(err)
	}
	var got []store.Event
	timeout := time.After(5 * time.Second)
	for len(got) < 6 {
		select {
		case ev := <-ch:
			got = append(got, ev)
		case <-timeout:
			t.Fatalf("watch: got %d events", len(got))
		}
	}
	var prev uint64
	for i, ev := range got {
		if i < 5 {
			if ev.Type != store.EventPut || ev.Entry.Key != "/network/n1/br"+string(rune('a'+i)) {
				t.Fatalf("event %d out of order: %+v", i, ev)
			}
			if ev.Entry.Revision <= prev {
				t.Fatalf("event %d revision not increasing", i)
			}
			prev = ev.Entry.Revision
		} else if ev.Type != store.EventDelete || ev.Entry.Key != "/network/n1/bra" {
			t.Fatalf("last event: %+v", ev)
		}
	}
	cancel()
	waitFor(t, "watch channel close", 2*time.Second, func() bool {
		select {
		case _, ok := <-ch:
			return !ok
		default:
			return false
		}
	})
}

// TestSnapshotRestore round-trips the FSM through its snapshot format.
func TestSnapshotRestore(t *testing.T) {
	f := newFSM()
	f.Apply(logCmd(t, command{Ops: []cmdOp{{Key: "/a", Value: []byte("1"), ExpectRev: store.MustNotExist}, {Key: "/b", Value: []byte("2"), ExpectRev: store.MustNotExist}}}))
	f.Apply(logCmd(t, command{Ops: []cmdOp{{Key: "/a", Value: []byte("3"), ExpectRev: store.AnyRevision}}}))
	snap, err := f.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	sink := &memSink{}
	if err := snap.Persist(sink); err != nil {
		t.Fatal(err)
	}
	g := newFSM()
	if err := g.Restore(sink.reader()); err != nil {
		t.Fatal(err)
	}
	if g.revision() != 2 {
		t.Fatalf("revision %d", g.revision())
	}
	a, _ := g.get("/a")
	b, _ := g.get("/b")
	if string(a.Value) != "3" || a.Revision != 2 || string(b.Value) != "2" || b.Revision != 1 {
		t.Fatalf("restored: %+v %+v", a, b)
	}
}
