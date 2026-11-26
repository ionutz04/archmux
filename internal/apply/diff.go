// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package apply

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// Helpers for Reconciler implementations. They work on JSON so they apply
// to every API type without reflection over Go structs.

// Fields compares the fields present in desired with the same fields of
// current (any JSON-encodable value, usually the API type read from the
// store). It returns field -> "old => new" for every difference. Fields
// listed in skip (e.g. "managed_by", "digest") are ignored. An absent or
// null current field equals the zero value of the desired one. Values of
// fields whose name contains "password" or "secret" are redacted.
func Fields(desired json.RawMessage, current any, skip ...string) (map[string]string, error) {
	var d map[string]json.RawMessage
	if err := json.Unmarshal(desired, &d); err != nil {
		return nil, err
	}
	cur := map[string]json.RawMessage{}
	if current != nil {
		b, err := json.Marshal(current)
		if err != nil {
			return nil, err
		}
		if err := json.Unmarshal(b, &cur); err != nil {
			return nil, err
		}
	}
	skipSet := map[string]bool{}
	for _, s := range skip {
		skipSet[s] = true
	}
	out := map[string]string{}
	for k, dv := range d {
		if skipSet[k] {
			continue
		}
		cv := cur[k]
		if equalJSON(dv, cv) {
			continue
		}
		if redact(k) {
			out[k] = "(redacted)"
			continue
		}
		out[k] = fmt.Sprintf("%s => %s", show(cv), show(dv))
	}
	return out, nil
}

// Overlay copies the fields present in desired onto current and decodes
// the result into out (a pointer to the API type).
func Overlay(current any, desired json.RawMessage, out any) error {
	m := map[string]json.RawMessage{}
	if current != nil {
		b, err := json.Marshal(current)
		if err != nil {
			return err
		}
		if err := json.Unmarshal(b, &m); err != nil {
			return err
		}
	}
	var d map[string]json.RawMessage
	if err := json.Unmarshal(desired, &d); err != nil {
		return err
	}
	for k, v := range d {
		m[k] = v
	}
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, out)
}

// HasField reports whether the desired object sets key.
func HasField(desired json.RawMessage, key string) bool {
	var d map[string]json.RawMessage
	if json.Unmarshal(desired, &d) != nil {
		return false
	}
	_, ok := d[key]
	return ok
}

// SortedKeys returns the keys of a Fields result in order (for logs).
func SortedKeys(m map[string]string) []string {
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return ks
}

func redact(k string) bool {
	k = strings.ToLower(k)
	return strings.Contains(k, "password") || strings.Contains(k, "secret")
}

func show(v json.RawMessage) string {
	if len(v) == 0 {
		return "null"
	}
	return string(v)
}

// equalJSON compares two JSON values semantically; null/absent equals the
// zero value ("" false 0 [] {}).
func equalJSON(a, b json.RawMessage) bool {
	var av, bv any
	if len(bytes.TrimSpace(a)) > 0 {
		if json.Unmarshal(a, &av) != nil {
			return false
		}
	}
	if len(bytes.TrimSpace(b)) > 0 {
		if json.Unmarshal(b, &bv) != nil {
			return false
		}
	}
	if isZero(av) && isZero(bv) {
		return true
	}
	ab, _ := json.Marshal(av)
	bb, _ := json.Marshal(bv)
	return bytes.Equal(ab, bb)
}

func isZero(v any) bool {
	switch x := v.(type) {
	case nil:
		return true
	case string:
		return x == ""
	case bool:
		return !x
	case float64:
		return x == 0
	case []any:
		return len(x) == 0
	case map[string]any:
		return len(x) == 0
	}
	return false
}
