// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package network

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
)

// fakeUFW models `ufw status`, `ufw show added`, `ufw allow in on X
// comment C` and `ufw delete allow in on X` (rules are unique, as in ufw).
type fakeUFW struct {
	mu     sync.Mutex
	active bool
	rules  []string // "allow in on X" or "allow in on X comment 'C'"
	calls  []string
}

func (f *fakeUFW) Run(_ context.Context, _ []byte, name string, args ...string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if name != "ufw" {
		return nil, fmt.Errorf("%s: not available", name)
	}
	cmd := strings.Join(args, " ")
	f.calls = append(f.calls, cmd)
	switch {
	case cmd == "status":
		if f.active {
			return []byte("Status: active\n"), nil
		}
		return []byte("Status: inactive\n"), nil
	case cmd == "show added":
		var b strings.Builder
		b.WriteString("Added user rules (see 'ufw status' for running firewall):\n")
		for _, r := range f.rules {
			b.WriteString("ufw " + r + "\n")
		}
		return []byte(b.String()), nil
	case strings.HasPrefix(cmd, "allow in on "):
		f2 := strings.Fields(cmd)
		base := strings.Join(f2[:4], " ")
		for _, r := range f.rules {
			if r == base || strings.HasPrefix(r, base+" comment") {
				return []byte("Skipping adding existing rule\n"), nil
			}
		}
		r := base
		if len(f2) == 6 && f2[4] == "comment" {
			r += " comment '" + f2[5] + "'"
		}
		f.rules = append(f.rules, r)
		return []byte("Rule added\n"), nil
	case strings.HasPrefix(cmd, "delete allow in on "):
		base := strings.TrimPrefix(cmd, "delete ")
		for i, r := range f.rules {
			if r == base || strings.HasPrefix(r, base+" comment") {
				f.rules = append(f.rules[:i], f.rules[i+1:]...)
				return []byte("Rule deleted\n"), nil
			}
		}
		return nil, fmt.Errorf("Could not delete non-existent rule")
	}
	return nil, fmt.Errorf("unexpected ufw %s", cmd)
}

func (f *fakeUFW) has(r string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, x := range f.rules {
		if x == r {
			return true
		}
	}
	return false
}

func TestUFWSyncOwnership(t *testing.T) {
	ctx := context.Background()
	f := &fakeUFW{active: true, rules: []string{"allow 22/tcp", "allow in on virbr0", "allow in on hand0 comment 'mine'"}}
	u := &UFW{Run: f}
	if err := u.Sync(ctx, []string{"amxtbr0", "bad name"}, nil); err != nil {
		t.Fatal(err)
	}
	if !f.has("allow in on amxtbr0 comment 'archmox:amxtbr0'") {
		t.Fatalf("rule not added: %v", f.rules)
	}
	// idempotent
	n := len(f.rules)
	if err := u.Allow(ctx, "amxtbr0"); err != nil || len(f.rules) != n {
		t.Fatalf("second allow: %v %v", err, f.rules)
	}
	// A rule the admin added by hand is never adopted or removed.
	if err := u.Allow(ctx, "virbr0"); err != nil {
		t.Fatal(err)
	}
	for _, br := range []string{"virbr0", "hand0"} {
		if err := u.Remove(ctx, br); err != nil {
			t.Fatal(err)
		}
	}
	if !f.has("allow in on virbr0") || !f.has("allow in on hand0 comment 'mine'") || !f.has("allow 22/tcp") {
		t.Fatalf("foreign rules touched: %v", f.rules)
	}
	if err := u.Remove(ctx, "amxtbr0"); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.Join(f.rules, "\n"), "amxtbr0") || len(f.rules) != 3 {
		t.Fatalf("archmox rule not removed: %v", f.rules)
	}
	// inactive ufw: nothing but the status probe
	f.active = false
	f.calls = nil
	_ = u.Allow(ctx, "amxtbr1")
	if len(f.calls) != 1 || f.calls[0] != "status" || len(f.rules) != 3 {
		t.Fatalf("inactive ufw: calls %v rules %v", f.calls, f.rules)
	}
	// ufw_allow_bridges: false never runs ufw
	f.active = true
	f.calls = nil
	off := false
	(&UFW{Run: f, Mode: &off}).Allow(ctx, "amxtbr1")
	if len(f.calls) != 0 {
		t.Fatalf("mode off ran ufw: %v", f.calls)
	}
}

// TestLibvirtUFW: a libvirt network archmox creates gets the rule, its
// deletion removes it; adopting an existing network adds nothing.
func TestLibvirtUFW(t *testing.T) {
	e := newEnv(t)
	f := &fakeUFW{active: true, rules: []string{"allow in on virbr0"}}
	e.m.ufw = &UFW{Run: f}
	body := map[string]any{"id": "amxtest0", "type": "libvirt", "libvirt": map[string]any{"bridge": "amxtbr5", "forward": "isolated", "cidr": "10.250.5.1/24"}}
	if c := e.call("POST", "/nodes/n1/network", body, nil); c != 200 {
		t.Fatalf("create: %d", c)
	}
	if !f.has("allow in on amxtbr5 comment 'archmox:amxtbr5'") {
		t.Fatalf("no rule for the new network: %v", f.rules)
	}
	ctx := context.Background()
	n, _ := e.lv.GetNetwork(ctx, "default")
	if _, err := e.m.RegisterLibvirt(ctx, "default", n.InactiveXML); err != nil {
		t.Fatal(err)
	}
	if len(f.rules) != 2 {
		t.Fatalf("adoption touched ufw: %v", f.rules)
	}
	if c := e.call("DELETE", "/nodes/n1/network/amxtest0", nil, nil); c != http.StatusNoContent {
		t.Fatalf("delete: %d", c)
	}
	if len(f.rules) != 1 || f.rules[0] != "allow in on virbr0" {
		t.Fatalf("after delete: %v", f.rules)
	}
}
