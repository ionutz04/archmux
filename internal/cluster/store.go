// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package cluster

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/hashicorp/raft"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/store"
)

// Store is the Raft-replicated store.Store. Reads are served from the local
// FSM copy; writes go through raft.Apply on the leader, or are forwarded to
// the leader over the peer API (POST /peer/v1/store/apply) from followers.
type Store struct {
	n *Node
}

var _ store.Store = (*Store)(nil)

// Node returns the cluster node that owns the store.
func (s *Store) Node() *Node { return s.n }

func (s *Store) Get(_ context.Context, key string) (store.Entry, error) {
	return s.n.currentFSM().get(key)
}

func (s *Store) List(_ context.Context, prefix string) ([]store.Entry, error) {
	return s.n.currentFSM().list(prefix), nil
}

func (s *Store) Put(ctx context.Context, key string, value []byte, expectRev uint64) (uint64, error) {
	if value == nil {
		value = []byte{}
	}
	return s.Txn(ctx, []store.Op{{Key: key, Value: value, ExpectRev: expectRev}})
}

func (s *Store) Delete(ctx context.Context, key string, expectRev uint64) error {
	_, err := s.Txn(ctx, []store.Op{{Key: key, Value: nil, ExpectRev: expectRev}})
	return err
}

func (s *Store) Txn(ctx context.Context, ops []store.Op) (uint64, error) {
	c := command{Ops: make([]cmdOp, len(ops))}
	for i, op := range ops {
		if !store.ValidKey(op.Key) {
			return 0, api.BadRequest("invalid key %q", op.Key)
		}
		c.Ops[i] = cmdOp{Key: op.Key, Value: op.Value, ExpectRev: op.ExpectRev}
	}
	return s.n.apply(ctx, c)
}

func (s *Store) Watch(ctx context.Context, prefix string) (<-chan store.Event, error) {
	return s.n.currentFSM().watch(ctx, prefix), nil
}

// ReadBarrier: on the leader a raft Barrier; on a follower the leader's
// committed index is fetched and awaited locally.
func (s *Store) ReadBarrier(ctx context.Context) error {
	return s.n.readBarrier(ctx)
}

// applyTimeout derives the raft apply timeout from the context.
func applyTimeout(ctx context.Context) time.Duration {
	t := 10 * time.Second
	if d, ok := ctx.Deadline(); ok {
		if r := time.Until(d); r < t {
			t = r
		}
	}
	if t <= 0 {
		t = time.Millisecond
	}
	return t
}

// apply commits a command: locally when this node is the leader, otherwise
// through the leader's peer API.
func (n *Node) apply(ctx context.Context, c command) (uint64, error) {
	data, err := json.Marshal(c)
	if err != nil {
		return 0, err
	}
	r := n.currentRaft()
	if r == nil {
		return 0, noQuorum("raft is not running on this node")
	}
	if r.State() == raft.Leader {
		fut := r.Apply(data, applyTimeout(ctx))
		err := fut.Error()
		switch {
		case err == nil:
			res, _ := fut.Response().(applyResult)
			if res.Err != nil {
				return 0, res.Err
			}
			return res.Rev, nil
		case errors.Is(err, raft.ErrNotLeader), errors.Is(err, raft.ErrLeadershipLost), errors.Is(err, raft.ErrLeadershipTransferInProgress):
			// fall through to forwarding
		case errors.Is(err, raft.ErrEnqueueTimeout):
			return 0, noQuorum("raft apply timed out")
		default:
			return 0, noQuorum("raft apply failed: %v", err)
		}
	}
	return n.forwardApply(ctx, data)
}

func noQuorum(format string, args ...any) *api.Error {
	return api.Errorf(http.StatusServiceUnavailable, api.CodeNoQuorum, format, args...)
}

type applyReply struct {
	Rev uint64 `json:"rev"`
}

// forwardApply sends a raw command to the leader.
func (n *Node) forwardApply(ctx context.Context, data []byte) (uint64, error) {
	addr := n.leaderAddr()
	if addr == "" {
		return 0, noQuorum("no leader known")
	}
	var reply applyReply
	if err := n.peerJSON(ctx, n.memberHTTP, http.MethodPost, addr, "/peer/v1/store/apply", json.RawMessage(data), &reply); err != nil {
		var ae *api.Error
		if errors.As(err, &ae) {
			return 0, ae
		}
		return 0, noQuorum("forward to leader %s: %v", addr, err)
	}
	return reply.Rev, nil
}

type indexReply struct {
	Index uint64 `json:"index"`
}

func (n *Node) readBarrier(ctx context.Context) error {
	r := n.currentRaft()
	if r == nil {
		return noQuorum("raft is not running on this node")
	}
	if r.State() == raft.Leader {
		if err := r.Barrier(applyTimeout(ctx)).Error(); err == nil {
			return nil
		} else if !errors.Is(err, raft.ErrNotLeader) && !errors.Is(err, raft.ErrLeadershipLost) {
			return noQuorum("barrier: %v", err)
		}
	}
	addr := n.leaderAddr()
	if addr == "" {
		return noQuorum("no leader known")
	}
	var reply indexReply
	if err := n.peerJSON(ctx, n.memberHTTP, http.MethodGet, addr, "/peer/v1/store/index", nil, &reply); err != nil {
		return noQuorum("leader index: %v", err)
	}
	for r.AppliedIndex() < reply.Index {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Millisecond):
		}
		if r2 := n.currentRaft(); r2 != r {
			return noQuorum("raft restarted during read barrier")
		}
	}
	return nil
}

// peerJSON performs a JSON request against a peer's cluster port and
// decodes the reply. problem+json errors come back as *api.Error.
func (n *Node) peerJSON(ctx context.Context, hc *http.Client, method, addr, path string, in, out any) error {
	var body *bytes.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	} else {
		body = bytes.NewReader(nil)
	}
	req, err := http.NewRequestWithContext(ctx, method, "https://"+addr+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		var ae api.Error
		if err := json.NewDecoder(resp.Body).Decode(&ae); err == nil && ae.Code != "" {
			if ae.Status == 0 {
				ae.Status = resp.StatusCode
			}
			return &ae
		}
		return fmt.Errorf("%s %s: %s", method, path, resp.Status)
	}
	if out == nil || resp.StatusCode == http.StatusNoContent {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}
