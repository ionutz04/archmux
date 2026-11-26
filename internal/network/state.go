// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package network

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/store"
)

// Store layout (node-scoped, under /network/<node>/):
//
//	<id>          api.NetworkConfig  applied config (host types) or the
//	                                 libvirt network config
//	<id>/pending  pendingDoc         change not yet applied (host types)
//	<id>/basexml  string (JSON)      libvirt base XML
func keyPending(node, id string) string { return store.KeyNetwork(node, id) + "/pending" }

type pendingDoc struct {
	Action   string            `json:"action"` // create | update | delete
	Config   api.NetworkConfig `json:"config"`
	Takeover bool              `json:"takeover,omitempty"`
}

type appliedEntry struct {
	cfg api.NetworkConfig
	rev uint64
}

type pendingEntry struct {
	doc pendingDoc
	rev uint64
}

type netState struct {
	applied map[string]appliedEntry
	pending map[string]pendingEntry
	baseXML map[string]string
}

func (m *Module) load(ctx context.Context) (*netState, error) {
	prefix := store.PrefixNetwork + m.node + "/"
	ents, err := m.st.List(ctx, prefix)
	if err != nil {
		return nil, err
	}
	s := &netState{applied: map[string]appliedEntry{}, pending: map[string]pendingEntry{}, baseXML: map[string]string{}}
	for _, e := range ents {
		rest := strings.TrimPrefix(e.Key, prefix)
		id, sub, _ := strings.Cut(rest, "/")
		switch sub {
		case "":
			var c api.NetworkConfig
			if err := json.Unmarshal(e.Value, &c); err != nil {
				return nil, fmt.Errorf("%s: %w", e.Key, err)
			}
			s.applied[id] = appliedEntry{cfg: c, rev: e.Revision}
		case "pending":
			var p pendingDoc
			if err := json.Unmarshal(e.Value, &p); err != nil {
				return nil, fmt.Errorf("%s: %w", e.Key, err)
			}
			s.pending[id] = pendingEntry{doc: p, rev: e.Revision}
		case "basexml":
			var x string
			if json.Unmarshal(e.Value, &x) == nil {
				s.baseXML[id] = x
			}
		}
	}
	return s, nil
}

// effective returns the config of id as it will be after apply, whether it
// exists, and whether it has a pending change.
func (s *netState) effective(id string) (api.NetworkConfig, bool, bool) {
	if p, ok := s.pending[id]; ok {
		if p.doc.Action == "delete" {
			return p.doc.Config, false, true
		}
		return p.doc.Config, true, true
	}
	if a, ok := s.applied[id]; ok {
		return a.cfg, true, false
	}
	return api.NetworkConfig{}, false, false
}

// desiredHost is the complete set of host interfaces after applying all
// pending changes.
func (s *netState) desiredHost() map[string]api.NetworkConfig {
	out := map[string]api.NetworkConfig{}
	for id, a := range s.applied {
		if isHostType(a.cfg.Type) {
			out[id] = a.cfg
		}
	}
	for id, p := range s.pending {
		if p.doc.Action == "delete" {
			delete(out, id)
		} else {
			out[id] = p.doc.Config
		}
	}
	return out
}

// appliedHost returns the applied host interface IDs.
func (s *netState) appliedHost() map[string]bool {
	out := map[string]bool{}
	for id, a := range s.applied {
		if isHostType(a.cfg.Type) {
			out[id] = true
		}
	}
	return out
}

func isHostType(t api.NetworkType) bool {
	return t == api.NetBridge || t == api.NetBond || t == api.NetVLAN
}

func digest(rev uint64) string { return fmt.Sprintf("%x", rev) }

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// ---------------------------------------------------------------- partial updates

// readOnlyFields are status fields ignored in requests.
var readOnlyFields = map[string]bool{"active": true, "pending": true, "managed_by": true, "digest": true, "node": true}

// overlay applies the fields present in patch onto cur. Keys listed in del
// are reset to their zero value.
func overlay(cur api.NetworkConfig, patch map[string]json.RawMessage, del []string) (api.NetworkConfig, error) {
	b, _ := json.Marshal(cur)
	var m map[string]json.RawMessage
	_ = json.Unmarshal(b, &m)
	for k, v := range patch {
		if readOnlyFields[k] {
			continue
		}
		m[k] = mergeJSON(m[k], v)
	}
	for _, k := range del {
		delete(m, k)
	}
	b, _ = json.Marshal(m)
	var out api.NetworkConfig
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&out); err != nil {
		return cur, api.BadRequest("invalid network config: %v", err)
	}
	return out, nil
}

// mergeJSON merges object patches key by key (nested partial semantics,
// e.g. "libvirt": {"dhcp_range": [...]}); any other value replaces cur.
func mergeJSON(cur, patch json.RawMessage) json.RawMessage {
	var co, po map[string]json.RawMessage
	if json.Unmarshal(cur, &co) != nil || json.Unmarshal(patch, &po) != nil || co == nil || po == nil {
		return patch
	}
	for k, v := range po {
		co[k] = mergeJSON(co[k], v)
	}
	b, _ := json.Marshal(co)
	return b
}

// fieldChanges compares the fields present in patch between old and new
// ("old => new"). Read-only fields are skipped.
func fieldChanges(old, new api.NetworkConfig, patch map[string]json.RawMessage) map[string]string {
	ob, _ := json.Marshal(old)
	nb, _ := json.Marshal(new)
	var om, nm map[string]json.RawMessage
	_ = json.Unmarshal(ob, &om)
	_ = json.Unmarshal(nb, &nm)
	out := map[string]string{}
	keys := map[string]bool{}
	if patch == nil {
		for k := range om {
			keys[k] = true
		}
		for k := range nm {
			keys[k] = true
		}
	} else {
		for k := range patch {
			keys[k] = true
		}
	}
	for k := range keys {
		if readOnlyFields[k] {
			continue
		}
		o, n := string(om[k]), string(nm[k])
		if o != n {
			if o == "" {
				o = "(unset)"
			}
			if n == "" {
				n = "(unset)"
			}
			out[k] = o + " => " + n
		}
	}
	return out
}
