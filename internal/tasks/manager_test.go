// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package tasks

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/events"
	"archmox.dev/archmox/internal/store"
)

func open(t *testing.T, dir string, mod func(*Options)) *LocalManager {
	t.Helper()
	o := Options{Dir: dir, Node: "n1", Store: store.NewMemory(), Log: slog.New(slog.DiscardHandler)}
	if mod != nil {
		mod(&o)
	}
	m, err := Open(o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		m.Close(ctx)
	})
	return m
}

func waitT(t *testing.T, m Manager, u api.UPID) api.Task {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	tk, err := m.Wait(ctx, u)
	if err != nil {
		t.Fatalf("wait %s: %v", u, err)
	}
	return tk
}

func logText(t *testing.T, m Manager, u api.UPID) []string {
	t.Helper()
	lines, total, err := m.Log(context.Background(), u, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if total != len(lines) {
		t.Fatalf("total %d != %d lines", total, len(lines))
	}
	var out []string
	for i, l := range lines {
		if l.N != i {
			t.Fatalf("line %d has N=%d", i, l.N)
		}
		out = append(out, l.T)
	}
	return out
}

func TestStartLogOK(t *testing.T) {
	bus := events.NewBus()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	evs := bus.Subscribe(ctx, nil)
	m := open(t, t.TempDir(), func(o *Options) { o.Events = bus })

	u, err := m.Start(context.Background(), Spec{Type: "qmstart", VMID: 9001, User: "alice@pam"}, func(ctx context.Context, log Logger) error {
		log.Printf("starting VM %d", 9001)
		log.Progress(0.5)
		log.Printf("two\nlines\n")
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	p, err := api.ParseUPID(u)
	if err != nil || p.Node != "n1" || p.Type != "qmstart" || p.ID != "9001" || p.User != "alice@pam" {
		t.Fatalf("upid %s parsed %+v %v", u, p, err)
	}
	tk := waitT(t, m, u)
	if tk.Status != api.TaskOK || tk.ExitStatus != ExitOK || tk.EndTime == nil || tk.Progress != 1 {
		t.Fatalf("task = %+v", tk)
	}
	want := []string{"starting VM 9001", "two", "lines", "TASK OK"}
	if got := logText(t, m, u); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("log = %q", got)
	}
	// paging
	lines, total, err := m.Log(context.Background(), u, 1, 2)
	if err != nil || total != 4 || len(lines) != 2 || lines[0].T != "two" || lines[1].N != 2 {
		t.Fatalf("paged log = %+v total %d err %v", lines, total, err)
	}
	// events
	var types []string
	for len(types) < 2 {
		select {
		case e := <-evs:
			if e.ID != string(u) {
				t.Fatalf("event id %s", e.ID)
			}
			var et api.Task
			if json.Unmarshal(e.Data, &et) != nil || et.UPID != u {
				t.Fatalf("event data %s", e.Data)
			}
			types = append(types, e.Type)
		case <-time.After(2 * time.Second):
			t.Fatalf("events: %v", types)
		}
	}
	if types[0] != EventTaskStart || types[1] != EventTaskEnd {
		t.Fatalf("event types %v", types)
	}
}

func TestErrorAndPanic(t *testing.T) {
	m := open(t, t.TempDir(), nil)
	u1, _ := m.Start(context.Background(), Spec{Type: "x"}, func(context.Context, Logger) error {
		return errors.New("disk full\nsecond line")
	})
	u2, _ := m.Start(context.Background(), Spec{Type: "x"}, func(context.Context, Logger) error {
		panic("boom")
	})
	if tk := waitT(t, m, u1); tk.Status != api.TaskError || tk.ExitStatus != "disk full; second line" {
		t.Fatalf("task1 = %+v", tk)
	}
	if tk := waitT(t, m, u2); tk.Status != api.TaskError || tk.ExitStatus != "panic: boom" {
		t.Fatalf("task2 = %+v", tk)
	}
	if l := logText(t, m, u1); l[len(l)-1] != "TASK ERROR: disk full; second line" {
		t.Fatalf("log = %q", l)
	}
	if u1 == u2 {
		t.Fatal("duplicate UPID")
	}
}

func TestAbort(t *testing.T) {
	m := open(t, t.TempDir(), nil)
	started := make(chan struct{})
	u, err := m.Start(context.Background(), Spec{Type: "qmshutdown", ID: "9002"}, func(ctx context.Context, log Logger) error {
		log.Printf("waiting")
		close(started)
		<-ctx.Done()
		return ctx.Err()
	})
	if err != nil {
		t.Fatal(err)
	}
	<-started
	if tk, _ := m.Get(context.Background(), u); tk.Status != api.TaskRunning {
		t.Fatalf("want running, got %+v", tk)
	}
	running := true
	if l, total, _ := m.List(context.Background(), ListFilter{Running: &running}); total != 1 || l[0].UPID != u {
		t.Fatalf("running list = %+v", l)
	}
	if err := m.Stop(context.Background(), u); err != nil {
		t.Fatal(err)
	}
	tk := waitT(t, m, u)
	if tk.Status != api.TaskStopped || tk.ExitStatus != ExitAborted {
		t.Fatalf("task = %+v", tk)
	}
	l := logText(t, m, u)
	if l[len(l)-1] != "TASK ABORTED" || !strings.Contains(strings.Join(l, "\n"), "received abort request") {
		t.Fatalf("log = %q", l)
	}
	// Stopping again is a no-op; an unknown UPID is not_found.
	if err := m.Stop(context.Background(), u); err != nil {
		t.Fatal(err)
	}
	bogus := api.FormatUPID("n1", time.Now(), 999, "x", "", "root@pam")
	if err := m.Stop(context.Background(), bogus); !api.IsCode(err, api.CodeNotFound) {
		t.Fatalf("stop unknown: %v", err)
	}
	if _, err := m.Get(context.Background(), "garbage"); !api.IsCode(err, api.CodeBadRequest) {
		t.Fatalf("get garbage: %v", err)
	}
}

func TestDaemonRestarted(t *testing.T) {
	dir := t.TempDir()
	// Simulate a crashed daemon: an index entry still marked running.
	db, err := bolt.Open(filepath.Join(dir, "index.db"), 0o600, nil)
	if err != nil {
		t.Fatal(err)
	}
	stale := api.Task{
		UPID: api.FormatUPID("n1", time.Unix(1700000000, 0), 7, "qmstart", "100", "root@pam"),
		Node: "n1", Type: "qmstart", ID: "100", User: "root@pam",
		StartTime: time.Unix(1700000000, 0).UTC(), Status: api.TaskRunning,
	}
	js, _ := json.Marshal(stale)
	err = db.Update(func(tx *bolt.Tx) error {
		b, _ := tx.CreateBucketIfNotExists(bucketTasks)
		meta, _ := tx.CreateBucketIfNotExists(bucketMeta)
		meta.Put(keySeq, []byte("7"))
		return b.Put([]byte(stale.UPID), js)
	})
	db.Close()
	if err != nil {
		t.Fatal(err)
	}

	m := open(t, dir, nil)
	tk, err := m.Get(context.Background(), stale.UPID)
	if err != nil {
		t.Fatal(err)
	}
	if tk.Status != api.TaskError || tk.ExitStatus != ExitDaemonRestart || tk.EndTime == nil {
		t.Fatalf("task = %+v", tk)
	}
	if l := logText(t, m, stale.UPID); len(l) != 1 || l[0] != "TASK ERROR: daemon restarted" {
		t.Fatalf("log = %q", l)
	}
	// The sequence continues after the persisted value.
	u, _ := m.Start(context.Background(), Spec{Type: "x"}, func(context.Context, Logger) error { return nil })
	if p, _ := api.ParseUPID(u); p.Seq != 8 {
		t.Fatalf("seq = %d, want 8", p.Seq)
	}
	waitT(t, m, u)
}

func TestCloseMarksShutdownAndReopen(t *testing.T) {
	dir := t.TempDir()
	m, err := Open(Options{Dir: dir, Node: "n1", Log: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	u, _ := m.Start(context.Background(), Spec{Type: "x"}, func(ctx context.Context, _ Logger) error {
		close(started)
		<-ctx.Done()
		return ctx.Err()
	})
	<-started
	if err := m.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Start(context.Background(), Spec{Type: "x"}, func(context.Context, Logger) error { return nil }); !api.IsCode(err, api.CodeUnavailable) {
		t.Fatalf("start after close: %v", err)
	}
	m2 := open(t, dir, nil)
	tk, err := m2.Get(context.Background(), u)
	if err != nil || tk.Status != api.TaskError || tk.ExitStatus != ExitDaemonShutdown {
		t.Fatalf("task = %+v %v", tk, err)
	}
	// A second Start gets a fresh UPID.
	u2, _ := m2.Start(context.Background(), Spec{Type: "x"}, func(context.Context, Logger) error { return nil })
	if u2 == u {
		t.Fatal("UPID reused after reopen")
	}
	waitT(t, m2, u2)
}

func putVM(t *testing.T, st store.Store, vmid int, lock string) {
	t.Helper()
	js, _ := json.Marshal(api.VMConfig{VMID: api.VMID(vmid), Name: "amx-test", Lock: lock, Description: "keep me"})
	if _, err := st.Put(context.Background(), store.KeyVM(vmid), js, store.AnyRevision); err != nil {
		t.Fatal(err)
	}
}

func getVM(t *testing.T, st store.Store, vmid int) api.VMConfig {
	t.Helper()
	e, err := st.Get(context.Background(), store.KeyVM(vmid))
	if err != nil {
		t.Fatal(err)
	}
	var c api.VMConfig
	if err := json.Unmarshal(e.Value, &c); err != nil {
		t.Fatal(err)
	}
	return c
}

func TestGuestLock(t *testing.T) {
	st := store.NewMemory()
	m := open(t, t.TempDir(), func(o *Options) { o.Store = st })
	ctx := context.Background()
	putVM(t, st, 9010, "")

	release := make(chan struct{})
	u, err := m.Start(ctx, Spec{Type: "qmsnapshot", VMID: 9010, Lock: api.LockSnapshot}, func(ctx context.Context, _ Logger) error {
		<-release
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if c := getVM(t, st, 9010); c.Lock != api.LockSnapshot || c.Description != "keep me" {
		t.Fatalf("config while running = %+v", c)
	}
	// A second locking task fails fast with "locked".
	_, err = m.Start(ctx, Spec{Type: "qmclone", VMID: 9010, Lock: api.LockClone}, func(context.Context, Logger) error { return nil })
	if !api.IsCode(err, api.CodeLocked) {
		t.Fatalf("second lock: %v", err)
	}
	// A non-locking task on the same guest is fine.
	u2, err := m.Start(ctx, Spec{Type: "qmstatus", VMID: 9010}, func(context.Context, Logger) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	waitT(t, m, u2)

	close(release)
	waitT(t, m, u)
	if c := getVM(t, st, 9010); c.Lock != "" || c.Description != "keep me" || c.Name != "amx-test" {
		t.Fatalf("config after task = %+v", c)
	}

	// A pre-existing lock (e.g. left by a crash) blocks.
	putVM(t, st, 9011, api.LockBackup)
	if _, err := m.Start(ctx, Spec{Type: "qmstart", VMID: 9011, Lock: api.LockDisk}, func(context.Context, Logger) error { return nil }); !api.IsCode(err, api.CodeLocked) {
		t.Fatalf("crash lock: %v", err)
	}
	// Unknown guest: not found, except for create.
	if _, err := m.Start(ctx, Spec{Type: "qmstart", VMID: 9012, Lock: api.LockDisk}, func(context.Context, Logger) error { return nil }); !api.IsCode(err, api.CodeNotFound) {
		t.Fatalf("missing guest: %v", err)
	}
	uc, err := m.Start(ctx, Spec{Type: "qmcreate", VMID: 9012, Lock: api.LockCreate}, func(context.Context, Logger) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	waitT(t, m, uc)
	// Lock on a container config.
	js, _ := json.Marshal(api.CTConfig{VMID: 9101})
	st.Put(ctx, store.KeyCT(9101), js, store.AnyRevision)
	uct, err := m.Start(ctx, Spec{Type: "vzstart", VMID: 9101, Lock: api.LockDisk}, func(ctx context.Context, _ Logger) error {
		e, _ := st.Get(ctx, store.KeyCT(9101))
		if !strings.Contains(string(e.Value), `"lock":"disk"`) {
			return errors.New("ct not locked")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if tk := waitT(t, m, uct); tk.Status != api.TaskOK {
		t.Fatalf("ct task = %+v", tk)
	}
	// Lock without a VMID is a bad request.
	if _, err := m.Start(ctx, Spec{Type: "x", Lock: api.LockDisk}, func(context.Context, Logger) error { return nil }); !api.IsCode(err, api.CodeBadRequest) {
		t.Fatalf("lock without vmid: %v", err)
	}
}

func TestConcurrentLockOneWinner(t *testing.T) {
	st := store.NewMemory()
	m := open(t, t.TempDir(), func(o *Options) { o.Store = st })
	putVM(t, st, 9020, "")
	block := make(chan struct{})
	var wg sync.WaitGroup
	var mu sync.Mutex
	ok, locked := 0, 0
	var ups []api.UPID
	for range 10 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			u, err := m.Start(context.Background(), Spec{Type: "x", VMID: 9020, Lock: api.LockDisk}, func(context.Context, Logger) error {
				<-block
				return nil
			})
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				ok++
				ups = append(ups, u)
			case api.IsCode(err, api.CodeLocked):
				locked++
			default:
				t.Errorf("unexpected: %v", err)
			}
		}()
	}
	wg.Wait()
	close(block)
	for _, u := range ups {
		waitT(t, m, u)
	}
	if ok != 1 || locked != 9 {
		t.Fatalf("ok=%d locked=%d", ok, locked)
	}
}

func TestListFiltersAndPaging(t *testing.T) {
	now := time.Unix(1800000000, 0)
	var mu sync.Mutex
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	m := open(t, t.TempDir(), func(o *Options) { o.Now = clock })
	ctx := context.Background()
	var all []api.UPID
	for i, s := range []Spec{
		{Type: "qmstart", ID: "100", User: "a@pam"},
		{Type: "qmstop", ID: "100", User: "b@pam"},
		{Type: "qmstart", ID: "101", User: "a@pam"},
		{Type: "vzstart", ID: "200", User: "a@pam"},
	} {
		mu.Lock()
		now = now.Add(time.Duration(i+1) * time.Second)
		mu.Unlock()
		u, err := m.Start(ctx, s, func(context.Context, Logger) error { return nil })
		if err != nil {
			t.Fatal(err)
		}
		waitT(t, m, u)
		all = append(all, u)
	}
	l, total, err := m.List(ctx, ListFilter{})
	if err != nil || total != 4 || l[0].UPID != all[3] || l[3].UPID != all[0] {
		t.Fatalf("list = %+v %d %v", l, total, err)
	}
	if l, total, _ := m.List(ctx, ListFilter{Type: "qmstart"}); total != 2 || l[0].ID != "101" {
		t.Fatalf("type filter = %+v", l)
	}
	if _, total, _ := m.List(ctx, ListFilter{VMID: "100"}); total != 2 {
		t.Fatalf("vmid filter total = %d", total)
	}
	if _, total, _ := m.List(ctx, ListFilter{User: "b@pam"}); total != 1 {
		t.Fatalf("user filter total = %d", total)
	}
	if l, total, _ := m.List(ctx, ListFilter{Start: 1, Limit: 2}); total != 4 || len(l) != 2 || l[0].UPID != all[2] {
		t.Fatalf("paging = %+v", l)
	}
	if l, total, _ := m.List(ctx, ListFilter{Start: 10}); total != 4 || len(l) != 0 {
		t.Fatalf("past end = %+v", l)
	}
	if _, total, _ := m.List(ctx, ListFilter{Since: 1800000000 + 6}); total != 2 {
		t.Fatalf("since total = %d", total)
	}
	f := false
	if _, total, _ := m.List(ctx, ListFilter{Running: &f}); total != 4 {
		t.Fatalf("not running total = %d", total)
	}
}

func TestPrune(t *testing.T) {
	now := time.Unix(1800000000, 0)
	var mu sync.Mutex
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	m := open(t, t.TempDir(), func(o *Options) { o.Now = clock; o.KeepFor = time.Hour })
	ctx := context.Background()
	old, _ := m.Start(ctx, Spec{Type: "old"}, func(context.Context, Logger) error { return nil })
	waitT(t, m, old)
	mu.Lock()
	now = now.Add(2 * time.Hour)
	mu.Unlock()
	recent, _ := m.Start(ctx, Spec{Type: "new"}, func(context.Context, Logger) error { return nil })
	waitT(t, m, recent)
	n, err := m.Prune()
	if err != nil || n != 1 {
		t.Fatalf("pruned %d %v", n, err)
	}
	if _, err := m.Get(ctx, old); !api.IsCode(err, api.CodeNotFound) {
		t.Fatalf("old task still there: %v", err)
	}
	if _, err := m.Get(ctx, recent); err != nil {
		t.Fatal(err)
	}
}

func TestMaxWorkersQueues(t *testing.T) {
	m := open(t, t.TempDir(), func(o *Options) { o.MaxWorkers = 1 })
	ctx := context.Background()
	release := make(chan struct{})
	running := make(chan struct{})
	first, _ := m.Start(ctx, Spec{Type: "a"}, func(ctx context.Context, _ Logger) error {
		close(running)
		select {
		case <-release:
		case <-ctx.Done():
		}
		return nil
	})
	<-running
	ran := make(chan struct{})
	second, _ := m.Start(ctx, Spec{Type: "b"}, func(context.Context, Logger) error { close(ran); return nil })
	select {
	case <-ran:
		t.Fatal("second worker ran while the only slot was busy")
	case <-time.After(100 * time.Millisecond):
	}
	if l := logText(t, m, second); len(l) == 0 || !strings.Contains(l[0], "waiting for a free worker slot") {
		t.Fatalf("second log = %q", l)
	}
	close(release)
	waitT(t, m, first)
	if tk := waitT(t, m, second); tk.Status != api.TaskOK {
		t.Fatalf("second = %+v", tk)
	}
}

func TestInvalidSpec(t *testing.T) {
	m := open(t, t.TempDir(), nil)
	ok := func(context.Context, Logger) error { return nil }
	for _, s := range []Spec{{}, {Type: "a:b"}, {Type: "x", ID: "a/b"}, {Type: "x", User: "bad\nuser"}} {
		if _, err := m.Start(context.Background(), s, ok); !api.IsCode(err, api.CodeBadRequest) {
			t.Errorf("%+v: %v", s, err)
		}
	}
	if _, err := m.Start(context.Background(), Spec{Type: "x"}, nil); !api.IsCode(err, api.CodeBadRequest) {
		t.Errorf("nil worker: %v", err)
	}
}
