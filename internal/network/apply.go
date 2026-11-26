// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package network

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/auth"
	"archmox.dev/archmox/internal/store"
	"archmox.dev/archmox/internal/tasks"
)

// activeApply is an applied change waiting for confirmation.
type activeApply struct {
	id       string
	revertAt time.Time
	upid     api.UPID
	rec      applyRecord
	done     chan struct{} // closed when confirmed (worker exits)
}

// applyRecord is persisted under the state dir while an apply awaits
// confirmation, so a daemon restart reverts it.
type applyRecord struct {
	ID            string                     `json:"id"`
	RevertAt      time.Time                  `json:"revert_at"`
	Checkpoint    Checkpoint                 `json:"checkpoint"`
	Snapshot      map[string]json.RawMessage `json:"snapshot"` // store key -> previous value ("null" = absent)
	BridgesBefore []string                   `json:"bridges_before"`
}

func (m *Module) recordPath() string {
	if m.stateDir == "" {
		return ""
	}
	return filepath.Join(m.stateDir, "apply.json")
}

func (m *Module) saveRecord(rec applyRecord) error {
	p := m.recordPath()
	if p == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	b, _ := json.Marshal(rec)
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

func (m *Module) dropRecord() {
	if p := m.recordPath(); p != "" {
		_ = os.Remove(p)
	}
}

// validApplyID: a client may choose the apply id (16 hex digits) so it can
// still confirm when the response to POST /apply is lost.
func validApplyID(s string) bool {
	if len(s) != 16 {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func newApplyID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

type applyResult struct {
	out api.NetworkApply
	err error
}

// startApply applies all pending host changes inside a "netapply" task and
// returns once they are live. Unless confirmed within timeout, the task
// restores the previous configuration. timeout 0 disables the revert.
func (m *Module) startApply(ctx context.Context, p auth.Principal, timeout time.Duration, id string) (api.NetworkApply, error) {
	if err := m.ready(); err != nil {
		return api.NetworkApply{}, err
	}
	if m.deps.Tasks == nil {
		return api.NetworkApply{}, api.Unavailable("task manager unavailable")
	}
	m.mu.Lock()
	if err := m.busy(); err != nil {
		m.mu.Unlock()
		return api.NetworkApply{}, err
	}
	m.mu.Unlock()

	resCh := make(chan applyResult, 1)
	if id == "" {
		id = newApplyID()
	}
	user := p.ID()
	if user == "" {
		user = "root@pam"
	}
	upid, err := m.deps.Tasks.Start(ctx, tasks.Spec{Type: "netapply", ID: "network", User: user}, func(tctx context.Context, log tasks.Logger) error {
		return m.applyWorker(tctx, log, id, timeout, resCh)
	})
	if err != nil {
		return api.NetworkApply{}, err
	}
	select {
	case r := <-resCh:
		if r.err != nil {
			return api.NetworkApply{}, r.err
		}
		r.out.UPID = upid
		return r.out, nil
	case <-ctx.Done():
		return api.NetworkApply{}, ctx.Err()
	}
}

func (m *Module) applyWorker(ctx context.Context, log tasks.Logger, id string, timeout time.Duration, resCh chan<- applyResult) error {
	m.mu.Lock()
	act, diff, err := m.doApply(ctx, log, id, timeout)
	if err != nil {
		m.mu.Unlock()
		resCh <- applyResult{err: err}
		return err
	}
	if timeout == 0 {
		m.active = nil
		m.mu.Unlock()
		resCh <- applyResult{out: api.NetworkApply{ApplyID: id, Diff: diff}}
		log.Printf("applied without auto-revert (timeout 0)")
		return nil
	}
	m.mu.Unlock()
	resCh <- applyResult{out: api.NetworkApply{ApplyID: id, RevertAt: act.revertAt, Diff: diff}}
	log.Printf("applied; waiting for confirmation until %s", act.revertAt.Format(time.RFC3339))

	timer := time.NewTimer(time.Until(act.revertAt))
	defer timer.Stop()
	var cause string
	select {
	case <-act.done:
		log.Printf("confirmed")
		return nil
	case <-timer.C:
		cause = "not confirmed within " + timeout.String()
	case <-ctx.Done():
		cause = "aborted"
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	select {
	case <-act.done: // confirmed while we waited for the lock
		log.Printf("confirmed")
		return nil
	default:
	}
	log.Printf("%s: reverting", cause)
	rerr := m.revert(context.WithoutCancel(ctx), act.rec)
	m.active = nil
	if rerr != nil {
		log.Printf("revert failed: %v", rerr)
		return fmt.Errorf("%s; revert failed: %w", cause, rerr)
	}
	log.Printf("previous network configuration restored")
	return fmt.Errorf("%s; previous configuration restored", cause)
}

// doApply runs with m.mu held.
func (m *Module) doApply(ctx context.Context, log tasks.Logger, id string, timeout time.Duration) (*activeApply, string, error) {
	if err := m.busy(); err != nil {
		return nil, "", err
	}
	st, err := m.load(ctx)
	if err != nil {
		return nil, "", err
	}
	desired := st.desiredHost()
	v := m.validator(st, desired)
	for _, pid := range sortedKeys(st.pending) {
		p := st.pending[pid]
		if p.doc.Action == "delete" {
			continue
		}
		if f := v.validate(p.doc.Config, p.doc.Takeover); f != nil {
			return nil, "", api.Validation(prefixFields(pid, f))
		}
	}
	diff := pendingDiff(st)
	backend, err := m.hostBackend(ctx)
	if err != nil {
		if len(desired) == 0 && len(st.appliedHost()) == 0 {
			return nil, "", api.BadRequest("nothing to apply")
		}
		return nil, "", err
	}
	if bd, err := backend.Diff(ctx, configs(desired)); err == nil && bd != "" {
		diff += "\n" + bd
	}
	log.Printf("applying network changes via %s:\n%s", backend.Name(), strings.TrimSpace(diff))

	// Snapshot every store key the apply rewrites.
	snap := map[string]json.RawMessage{}
	null := json.RawMessage("null")
	for pid := range st.pending {
		e, err := m.st.Get(ctx, keyPending(m.node, pid))
		if err == nil {
			snap[keyPending(m.node, pid)] = e.Value
		}
		if e, err := m.st.Get(ctx, store.KeyNetwork(m.node, pid)); err == nil {
			snap[store.KeyNetwork(m.node, pid)] = e.Value
		} else {
			snap[store.KeyNetwork(m.node, pid)] = null
		}
	}
	rec := applyRecord{ID: id, Snapshot: snap, BridgesBefore: bridgesOf(appliedConfigs(st))}
	if timeout > 0 {
		rec.RevertAt = time.Now().Add(timeout).UTC()
	}
	nmTimeout := time.Duration(0)
	if timeout > 0 {
		nmTimeout = timeout + 30*time.Second
	}
	cp, err := backend.Apply(ctx, configs(desired), ApplyOptions{RollbackTimeout: nmTimeout})
	rec.Checkpoint = cp
	if err != nil {
		log.Printf("apply failed: %v; rolling back", err)
		if cp.Backend != "" {
			if rerr := backend.Restore(context.WithoutCancel(ctx), cp); rerr != nil {
				log.Printf("rollback failed: %v", rerr)
				return nil, "", errors.Join(err, rerr)
			}
		}
		return nil, "", err
	}
	if timeout > 0 {
		if err := m.saveRecord(rec); err != nil {
			_ = backend.Restore(context.WithoutCancel(ctx), cp)
			return nil, "", err
		}
	}
	owned := map[string]bool{}
	for _, b := range append(bridgesOf(desired), rec.BridgesBefore...) {
		owned[b] = true
	}
	if err := m.docker.Sync(ctx, bridgesOf(desired), owned); err != nil {
		log.Printf("warning: DOCKER-USER rules: %v", err)
	}
	if err := m.ufw.Sync(ctx, bridgesOf(desired), owned); err != nil {
		log.Printf("warning: ufw rules: %v", err)
	}
	// Move pending changes to applied.
	var ops []store.Op
	for _, pid := range sortedKeys(st.pending) {
		p := st.pending[pid]
		ops = append(ops, store.Op{Key: keyPending(m.node, pid), ExpectRev: p.rev})
		if p.doc.Action == "delete" {
			if _, ok := st.applied[pid]; ok {
				ops = append(ops, store.Op{Key: store.KeyNetwork(m.node, pid), ExpectRev: store.AnyRevision})
			}
			continue
		}
		c := stripStatus(p.doc.Config)
		c.Node = m.node
		b, _ := json.Marshal(c)
		ops = append(ops, store.Op{Key: store.KeyNetwork(m.node, pid), Value: b, ExpectRev: store.AnyRevision})
	}
	if len(ops) > 0 {
		if _, err := m.st.Txn(ctx, ops); err != nil {
			_ = backend.Restore(context.WithoutCancel(ctx), cp)
			_ = m.docker.Sync(ctx, rec.BridgesBefore, owned)
			_ = m.ufw.Sync(ctx, rec.BridgesBefore, owned)
			m.dropRecord()
			return nil, "", err
		}
	}
	for pid := range st.pending {
		m.publish(pid)
	}
	if timeout == 0 {
		if err := backend.Commit(ctx, cp); err != nil {
			log.Printf("warning: commit: %v", err)
		}
		return &activeApply{id: id}, diff, nil
	}
	act := &activeApply{id: id, revertAt: rec.RevertAt, rec: rec, done: make(chan struct{})}
	m.active = act
	return act, diff, nil
}

func prefixFields(id string, f map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range f {
		out[id+"."+k] = v
	}
	return out
}

func configs(m map[string]api.NetworkConfig) []api.NetworkConfig {
	out := make([]api.NetworkConfig, 0, len(m))
	for _, id := range sortedKeys(m) {
		out = append(out, m[id])
	}
	return out
}

// confirm makes the active apply permanent.
func (m *Module) confirm(ctx context.Context, applyID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	act := m.active
	if act == nil || act.id != applyID {
		return api.Errorf(http.StatusGone, api.CodeNotFound, "apply %s is not awaiting confirmation (already confirmed or reverted)", applyID)
	}
	backend, err := m.hostBackend(ctx)
	if err != nil {
		return err
	}
	if err := backend.Commit(ctx, act.rec.Checkpoint); err != nil {
		return err
	}
	m.dropRecord()
	m.active = nil
	close(act.done)
	return nil
}

// revert restores the state captured in rec (m.mu held).
func (m *Module) revert(ctx context.Context, rec applyRecord) error {
	var errs []error
	if rec.Checkpoint.Backend != "" {
		backend, err := m.hostBackend(ctx)
		if err == nil {
			err = backend.Restore(ctx, rec.Checkpoint)
		}
		if err != nil {
			errs = append(errs, err)
		}
	}
	owned := map[string]bool{}
	for _, b := range rec.BridgesBefore {
		owned[b] = true
	}
	if st, err := m.load(ctx); err == nil {
		for _, b := range bridgesOf(appliedConfigs(st)) {
			owned[b] = true
		}
	}
	if err := m.docker.Sync(ctx, rec.BridgesBefore, owned); err != nil {
		errs = append(errs, err)
	}
	if err := m.ufw.Sync(ctx, rec.BridgesBefore, owned); err != nil {
		errs = append(errs, err)
	}
	for _, k := range sortedKeys(rec.Snapshot) {
		v := rec.Snapshot[k]
		if string(v) == "null" {
			if err := m.st.Delete(ctx, k, store.AnyRevision); err != nil && !api.IsCode(err, api.CodeNotFound) {
				errs = append(errs, err)
			}
			continue
		}
		if _, err := m.st.Put(ctx, k, v, store.AnyRevision); err != nil {
			errs = append(errs, err)
		}
	}
	m.dropRecord()
	for _, k := range sortedKeys(rec.Snapshot) {
		parts := strings.Split(strings.TrimPrefix(k, store.PrefixNetwork+m.node+"/"), "/")
		m.publish(parts[0])
	}
	return errors.Join(errs...)
}

// recoverApply reverts an apply that was still unconfirmed when the daemon
// stopped.
func (m *Module) recoverApply(ctx context.Context) error {
	p := m.recordPath()
	if p == "" {
		return nil
	}
	b, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var rec applyRecord
	if err := json.Unmarshal(b, &rec); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.log.Warn("network: reverting apply that was not confirmed before the daemon stopped", "apply_id", rec.ID)
	return m.revert(ctx, rec)
}

// pendingDiff renders the pending changes as a readable diff.
func pendingDiff(st *netState) string {
	var sb strings.Builder
	for _, id := range sortedKeys(st.pending) {
		p := st.pending[id]
		switch p.doc.Action {
		case "delete":
			fmt.Fprintf(&sb, "- %s (%s)\n", id, p.doc.Config.Type)
		case "create":
			b, _ := json.Marshal(stripStatus(p.doc.Config))
			fmt.Fprintf(&sb, "+ %s %s\n", id, b)
		default:
			old := st.applied[id].cfg
			ch := fieldChanges(old, p.doc.Config, nil)
			fmt.Fprintf(&sb, "~ %s\n", id)
			for _, k := range sortedKeys(ch) {
				fmt.Fprintf(&sb, "    %s: %s\n", k, ch[k])
			}
		}
	}
	return sb.String()
}
