// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package storage

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"sort"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/apply"
	"archmox.dev/archmox/internal/store"
)

// reconciler implements apply.Reconciler for kind "storage". Only fields
// present in a desired object are compared and changed; deletes happen
// only with prune and only for definitions managed by the same owner.
type reconciler struct {
	m    *LocalManager
	node string
}

var _ apply.Reconciler = (*reconciler)(nil)

func (r *reconciler) Kind() string { return "storage" }
func (r *reconciler) Order() int   { return apply.OrderStorage }

// ignoredFields are never compared.
var ignoredFields = map[string]bool{"digest": true, "managed_by": true}

type desiredStorage struct {
	cfg    api.StorageConfig
	fields map[string]json.RawMessage
}

func parseDesired(desired []json.RawMessage) ([]desiredStorage, error) {
	out := make([]desiredStorage, 0, len(desired))
	seen := map[string]bool{}
	for i, raw := range desired {
		var d desiredStorage
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&d.cfg); err != nil {
			return nil, api.BadRequest("storages[%d]: %v", i, err)
		}
		if err := json.Unmarshal(raw, &d.fields); err != nil {
			return nil, api.BadRequest("storages[%d]: %v", i, err)
		}
		if !api.StorageIDRe.MatchString(d.cfg.ID) {
			return nil, api.Validation(map[string]string{fmt.Sprintf("storages[%d].storage", i): "invalid storage id"})
		}
		if seen[d.cfg.ID] {
			return nil, api.Validation(map[string]string{fmt.Sprintf("storages[%d].storage", i): "duplicate storage id " + d.cfg.ID})
		}
		seen[d.cfg.ID] = true
		out = append(out, d)
	}
	return out, nil
}

// fieldDiff compares the desired fields with the current definition.
func fieldDiff(cur *api.StorageConfig, want map[string]json.RawMessage) (map[string]string, error) {
	c := *cur
	c.Digest = ""
	b, _ := json.Marshal(c)
	var have map[string]json.RawMessage
	_ = json.Unmarshal(b, &have)
	diff := map[string]string{}
	keys := make([]string, 0, len(want))
	for k := range want {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if ignoredFields[k] {
			continue
		}
		w, err := canonical(want[k])
		if err != nil {
			return nil, err
		}
		h, _ := canonical(have[k])
		if isZeroJSON(w) && isZeroJSON(h) {
			continue
		}
		if w != h {
			diff[k] = fmt.Sprintf("%s => %s", orNone(h), w)
		}
	}
	return diff, nil
}

func canonical(raw json.RawMessage) (string, error) {
	if len(raw) == 0 {
		return "", nil
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return "", err
	}
	b, _ := json.Marshal(v)
	return string(b), nil
}

func isZeroJSON(s string) bool {
	switch s {
	case "", "null", "false", "0", `""`, "[]", "{}":
		return true
	}
	return false
}

func orNone(s string) string {
	if s == "" {
		return "(unset)"
	}
	return s
}

func (r *reconciler) Plan(ctx context.Context, desired []json.RawMessage, owner string, prune bool) ([]api.ApplyChange, error) {
	ds, err := parseDesired(desired)
	if err != nil {
		return nil, err
	}
	cur, err := r.m.List(ctx)
	if err != nil {
		return nil, err
	}
	byID := map[string]*api.StorageConfig{}
	for i := range cur {
		byID[cur[i].ID] = &cur[i]
	}
	var changes []api.ApplyChange
	listed := map[string]bool{}
	for _, d := range ds {
		listed[d.cfg.ID] = true
		c, ok := byID[d.cfg.ID]
		if !ok {
			cfg := d.cfg
			cfg.ManagedBy = owner
			if _, err := ValidateConfig(&cfg); err != nil {
				return nil, err
			}
			f := map[string]string{}
			for k := range d.fields {
				if !ignoredFields[k] {
					v, _ := canonical(d.fields[k])
					f[k] = v
				}
			}
			changes = append(changes, api.ApplyChange{Kind: "storage", ID: d.cfg.ID, Action: "create", Fields: f})
			continue
		}
		diff, err := fieldDiff(c, d.fields)
		if err != nil {
			return nil, err
		}
		if len(diff) == 0 {
			changes = append(changes, api.ApplyChange{Kind: "storage", ID: d.cfg.ID, Action: "noop"})
			continue
		}
		if _, ok := diff["type"]; ok {
			return nil, api.Conflict("storage %s exists with type %s; type cannot be changed", c.ID, c.Type)
		}
		merged, err := mergeJSON(*c, d.fields, nil)
		if err != nil {
			return nil, err
		}
		if _, err := ValidateConfig(&merged); err != nil {
			return nil, err
		}
		changes = append(changes, api.ApplyChange{Kind: "storage", ID: d.cfg.ID, Action: "update", Fields: diff})
	}
	if prune {
		for _, c := range cur {
			if !listed[c.ID] && c.ManagedBy != "" && c.ManagedBy == owner {
				changes = append(changes, api.ApplyChange{Kind: "storage", ID: c.ID, Action: "delete"})
			}
		}
	}
	return changes, nil
}

func (r *reconciler) Apply(ctx context.Context, changes []api.ApplyChange, desired []json.RawMessage, owner string, logf func(string, ...any)) error {
	ds, err := parseDesired(desired)
	if err != nil {
		return err
	}
	want := map[string]desiredStorage{}
	for _, d := range ds {
		want[d.cfg.ID] = d
	}
	for _, ch := range changes {
		switch ch.Action {
		case "create":
			cfg := want[ch.ID].cfg
			cfg.ManagedBy, cfg.Digest = owner, ""
			if _, err := ValidateConfig(&cfg); err != nil {
				return err
			}
			if _, err := r.m.put(ctx, cfg, store.MustNotExist); err != nil {
				return fmt.Errorf("create storage %s: %w", ch.ID, err)
			}
			if !cfg.Disabled && OnNode(&cfg, r.node) {
				if _, err := r.m.Activate(ctx, &cfg); err != nil {
					logf("storage %s created but not activated: %v", ch.ID, err)
				}
			}
			logf("created storage %s", ch.ID)
		case "update":
			cur, rev, err := r.m.getEntry(ctx, ch.ID)
			if err != nil {
				return err
			}
			merged, err := mergeJSON(*cur, want[ch.ID].fields, nil)
			if err != nil {
				return err
			}
			merged.ManagedBy = owner
			if _, err := ValidateConfig(&merged); err != nil {
				return err
			}
			if _, err := r.m.put(ctx, merged, rev); err != nil {
				return fmt.Errorf("update storage %s: %w", ch.ID, err)
			}
			logf("updated storage %s", ch.ID)
		case "delete":
			if err := r.m.Delete(ctx, ch.ID, ""); err != nil {
				return fmt.Errorf("remove storage %s: %w", ch.ID, err)
			}
			logf("removed storage definition %s (data kept)", ch.ID)
		}
	}
	return nil
}
