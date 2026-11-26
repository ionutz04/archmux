// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package store

import (
	"context"
	"sort"
	"strings"
	"sync"

	"archmox.dev/archmox/internal/api"
)

// Memory is an in-process Store used by tests and the skeleton daemon.
type Memory struct {
	mu       sync.RWMutex
	rev      uint64
	data     map[string]Entry
	watchers map[int]watcher
	nextW    int
}

type watcher struct {
	prefix string
	ch     chan Event
}

func NewMemory() *Memory {
	return &Memory{data: map[string]Entry{}, watchers: map[int]watcher{}}
}

func (m *Memory) Get(_ context.Context, key string) (Entry, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	e, ok := m.data[key]
	if !ok {
		return Entry{}, api.NotFound("key %s not found", key)
	}
	return e, nil
}

func (m *Memory) List(_ context.Context, prefix string) ([]Entry, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []Entry
	for k, e := range m.data {
		if strings.HasPrefix(k, prefix) {
			out = append(out, e)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out, nil
}

func (m *Memory) Put(ctx context.Context, key string, value []byte, expectRev uint64) (uint64, error) {
	return m.Txn(ctx, []Op{{Key: key, Value: value, ExpectRev: expectRev}})
}

func (m *Memory) Delete(ctx context.Context, key string, expectRev uint64) error {
	_, err := m.Txn(ctx, []Op{{Key: key, Value: nil, ExpectRev: expectRev}})
	return err
}

func (m *Memory) Txn(_ context.Context, ops []Op) (uint64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, op := range ops {
		if !ValidKey(op.Key) {
			return 0, api.BadRequest("invalid key %q", op.Key)
		}
		cur, exists := m.data[op.Key]
		switch {
		case op.ExpectRev == AnyRevision:
		case op.ExpectRev == MustNotExist && exists:
			return 0, api.Conflict("%s already exists", op.Key)
		case op.ExpectRev != MustNotExist && (!exists || cur.Revision != op.ExpectRev):
			return 0, api.Conflict("%s was modified concurrently", op.Key)
		}
		if op.Value == nil && !exists {
			return 0, api.NotFound("key %s not found", op.Key)
		}
	}
	m.rev++
	var events []Event
	for _, op := range ops {
		if op.Value == nil {
			e := m.data[op.Key]
			delete(m.data, op.Key)
			events = append(events, Event{Type: EventDelete, Entry: e})
			continue
		}
		v := make([]byte, len(op.Value))
		copy(v, op.Value)
		e := Entry{Key: op.Key, Value: v, Revision: m.rev}
		m.data[op.Key] = e
		events = append(events, Event{Type: EventPut, Entry: e})
	}
	for _, w := range m.watchers {
		for _, ev := range events {
			if strings.HasPrefix(ev.Entry.Key, w.prefix) {
				select {
				case w.ch <- ev:
				default: // slow watcher: drop; watchers must resync with List
				}
			}
		}
	}
	return m.rev, nil
}

func (m *Memory) Watch(ctx context.Context, prefix string) (<-chan Event, error) {
	ch := make(chan Event, 256)
	m.mu.Lock()
	id := m.nextW
	m.nextW++
	m.watchers[id] = watcher{prefix: prefix, ch: ch}
	m.mu.Unlock()
	go func() {
		<-ctx.Done()
		m.mu.Lock()
		delete(m.watchers, id)
		close(ch)
		m.mu.Unlock()
	}()
	return ch, nil
}

func (m *Memory) ReadBarrier(context.Context) error { return nil }

var _ Store = (*Memory)(nil)
