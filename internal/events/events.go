// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

// Package events is the in-process event bus feeding GET /api/v1/events
// (SSE) and cross-module notifications. Owned by WP-core.
package events

import (
	"context"
	"sync"
	"time"

	"archmox.dev/archmox/internal/api"
)

type Bus interface {
	Publish(e api.Event)
	// Subscribe returns a channel of events matching filter (nil = all)
	// until ctx is done. Slow subscribers lose events (non-blocking send).
	Subscribe(ctx context.Context, filter func(api.Event) bool) <-chan api.Event
}

type memBus struct {
	mu   sync.Mutex
	subs map[int]sub
	next int
}

type sub struct {
	filter func(api.Event) bool
	ch     chan api.Event
}

func NewBus() Bus { return &memBus{subs: map[int]sub{}} }

func (b *memBus) Publish(e api.Event) {
	if e.Time.IsZero() {
		e.Time = time.Now().UTC()
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, s := range b.subs {
		if s.filter == nil || s.filter(e) {
			select {
			case s.ch <- e:
			default:
			}
		}
	}
}

func (b *memBus) Subscribe(ctx context.Context, filter func(api.Event) bool) <-chan api.Event {
	ch := make(chan api.Event, 128)
	b.mu.Lock()
	id := b.next
	b.next++
	b.subs[id] = sub{filter: filter, ch: ch}
	b.mu.Unlock()
	go func() {
		<-ctx.Done()
		b.mu.Lock()
		delete(b.subs, id)
		close(ch)
		b.mu.Unlock()
	}()
	return ch
}
