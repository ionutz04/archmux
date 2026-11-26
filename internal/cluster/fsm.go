// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package cluster

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"

	"github.com/hashicorp/raft"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/store"
)

// command is the Raft log payload: one atomic transaction of CAS ops.
type command struct {
	Ops []cmdOp `json:"ops"`
}

type cmdOp struct {
	Key       string `json:"key"`
	Value     []byte `json:"value"` // nil = delete
	ExpectRev uint64 `json:"expect_rev"`
}

// applyResult is what fsm.Apply returns through the ApplyFuture. Every
// member evaluates the same CAS checks on the same state, so the outcome
// is deterministic and can be computed inside the FSM.
type applyResult struct {
	Rev uint64
	Err *api.Error
}

// fsm is the in-memory document map with a store-wide revision. It
// implements raft.FSM and serves local reads and watches.
type fsm struct {
	mu       sync.RWMutex
	rev      uint64
	data     map[string]store.Entry
	watchers map[int]fsmWatcher
	nextW    int
}

type fsmWatcher struct {
	prefix string
	ch     chan store.Event
}

func newFSM() *fsm {
	return &fsm{data: map[string]store.Entry{}, watchers: map[int]fsmWatcher{}}
}

// checkOps validates every CAS precondition; it needs at least a read lock.
func (f *fsm) checkOps(ops []cmdOp) *api.Error {
	for _, op := range ops {
		if !store.ValidKey(op.Key) {
			return api.BadRequest("invalid key %q", op.Key)
		}
		cur, exists := f.data[op.Key]
		switch {
		case op.ExpectRev == store.AnyRevision:
		case op.ExpectRev == store.MustNotExist && exists:
			return api.Conflict("%s already exists", op.Key)
		case op.ExpectRev != store.MustNotExist && (!exists || cur.Revision != op.ExpectRev):
			return api.Conflict("%s was modified concurrently", op.Key)
		}
		if op.Value == nil && !exists {
			return api.NotFound("key %s not found", op.Key)
		}
	}
	return nil
}

// Apply implements raft.FSM.
func (f *fsm) Apply(l *raft.Log) any {
	if l.Type != raft.LogCommand {
		return nil
	}
	var c command
	if err := json.Unmarshal(l.Data, &c); err != nil {
		return applyResult{Err: api.BadRequest("malformed store command: %v", err)}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if e := f.checkOps(c.Ops); e != nil {
		return applyResult{Err: e}
	}
	f.rev++
	var events []store.Event
	for _, op := range c.Ops {
		if op.Value == nil {
			e := f.data[op.Key]
			delete(f.data, op.Key)
			events = append(events, store.Event{Type: store.EventDelete, Entry: e})
			continue
		}
		v := make([]byte, len(op.Value))
		copy(v, op.Value)
		e := store.Entry{Key: op.Key, Value: v, Revision: f.rev}
		f.data[op.Key] = e
		events = append(events, store.Event{Type: store.EventPut, Entry: e})
	}
	f.notify(events)
	return applyResult{Rev: f.rev}
}

func (f *fsm) notify(events []store.Event) {
	for _, w := range f.watchers {
		for _, ev := range events {
			if strings.HasPrefix(ev.Entry.Key, w.prefix) {
				select {
				case w.ch <- ev:
				default: // slow watcher: drop; watchers must resync with List
				}
			}
		}
	}
}

func (f *fsm) get(key string) (store.Entry, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	e, ok := f.data[key]
	if !ok {
		return store.Entry{}, api.NotFound("key %s not found", key)
	}
	return e, nil
}

func (f *fsm) list(prefix string) []store.Entry {
	f.mu.RLock()
	defer f.mu.RUnlock()
	var out []store.Entry
	for k, e := range f.data {
		if strings.HasPrefix(k, prefix) {
			out = append(out, e)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out
}

func (f *fsm) revision() uint64 {
	f.mu.RLock()
	defer f.mu.RUnlock()
	return f.rev
}

func (f *fsm) watch(ctx context.Context, prefix string) <-chan store.Event {
	ch := make(chan store.Event, 256)
	f.mu.Lock()
	id := f.nextW
	f.nextW++
	f.watchers[id] = fsmWatcher{prefix: prefix, ch: ch}
	f.mu.Unlock()
	go func() {
		<-ctx.Done()
		f.mu.Lock()
		delete(f.watchers, id)
		close(ch)
		f.mu.Unlock()
	}()
	return ch
}

// moveWatchers transfers the watchers of an old FSM to a new one (used when
// Raft is restarted after a join or a recovery, so consumers keep their
// subscriptions).
func (f *fsm) moveWatchers(to *fsm) {
	f.mu.Lock()
	defer f.mu.Unlock()
	to.mu.Lock()
	defer to.mu.Unlock()
	for id, w := range f.watchers {
		to.watchers[to.nextW] = w
		to.nextW++
		delete(f.watchers, id)
	}
}

// ---------------------------------------------------------------- snapshots

// snapshotHeader is the first JSON line of a snapshot.
type snapshotHeader struct {
	Format   int    `json:"format"`
	Revision uint64 `json:"revision"`
	Count    int    `json:"count"`
}

type snapshotEntry struct {
	Key      string `json:"key"`
	Value    []byte `json:"value"`
	Revision uint64 `json:"revision"`
}

const snapshotFormat = 1

// Snapshot implements raft.FSM: a point-in-time copy of the map.
func (f *fsm) Snapshot() (raft.FSMSnapshot, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	entries := make([]snapshotEntry, 0, len(f.data))
	for k, e := range f.data {
		entries = append(entries, snapshotEntry{Key: k, Value: e.Value, Revision: e.Revision})
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Key < entries[j].Key })
	return &fsmSnapshot{rev: f.rev, entries: entries}, nil
}

type fsmSnapshot struct {
	rev     uint64
	entries []snapshotEntry
}

// Persist writes JSON lines: a header, then one entry per line.
func (s *fsmSnapshot) Persist(sink raft.SnapshotSink) error {
	w := bufio.NewWriter(sink)
	enc := json.NewEncoder(w)
	if err := enc.Encode(snapshotHeader{Format: snapshotFormat, Revision: s.rev, Count: len(s.entries)}); err != nil {
		sink.Cancel()
		return err
	}
	for _, e := range s.entries {
		if err := enc.Encode(e); err != nil {
			sink.Cancel()
			return err
		}
	}
	if err := w.Flush(); err != nil {
		sink.Cancel()
		return err
	}
	return sink.Close()
}

func (s *fsmSnapshot) Release() {}

// Restore implements raft.FSM: replaces the whole state.
func (f *fsm) Restore(rc io.ReadCloser) error {
	defer rc.Close()
	dec := json.NewDecoder(bufio.NewReader(rc))
	var h snapshotHeader
	if err := dec.Decode(&h); err != nil {
		return fmt.Errorf("snapshot header: %w", err)
	}
	if h.Format != snapshotFormat {
		return fmt.Errorf("unsupported snapshot format %d", h.Format)
	}
	data := make(map[string]store.Entry, h.Count)
	for {
		var e snapshotEntry
		if err := dec.Decode(&e); err == io.EOF {
			break
		} else if err != nil {
			return fmt.Errorf("snapshot entry: %w", err)
		}
		data[e.Key] = store.Entry{Key: e.Key, Value: e.Value, Revision: e.Revision}
	}
	f.mu.Lock()
	f.data = data
	f.rev = h.Revision
	f.mu.Unlock()
	return nil
}

// dump returns a copy of all entries (used when a node re-imports its
// node-scoped documents after joining another cluster).
func (f *fsm) dump() []store.Entry {
	return f.list("/")
}
