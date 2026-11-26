// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package network

import (
	"context"
	"strings"
	"testing"
)

func TestDockerSyncOwnership(t *testing.T) {
	ipt := newFakeIPTables()
	ipt.rules = append([]string{
		`-A DOCKER-USER -o other0 -m comment --comment "archmox:other0" -j ACCEPT`,
		`-A DOCKER-USER -i other0 -m comment --comment "archmox:other0" -j ACCEPT`,
		`-A DOCKER-USER -o gone0 -m comment --comment "archmox:gone0" -j ACCEPT`,
	}, ipt.rules...)
	d := &DockerCompat{Mode: "auto", Run: ipt, Exists: func(n string) bool { return n == "other0" || n == "amxtbr0" }}
	ctx := context.Background()
	if err := d.Sync(ctx, []string{"amxtbr0"}, nil); err != nil {
		t.Fatal(err)
	}
	got := strings.Join(ipt.snapshot(), "\n")
	if !strings.Contains(got, "archmox:other0") {
		t.Fatal("rules of an existing bridge owned elsewhere must stay")
	}
	if strings.Contains(got, "archmox:gone0") {
		t.Fatal("rules of a vanished bridge must be removed")
	}
	if strings.Count(got, "archmox:amxtbr0") != 2 || !strings.Contains(got, "ufw-user-forward") {
		t.Fatalf("rules: %s", got)
	}
	// owned bridges are removed when no longer wanted
	if err := d.Sync(ctx, nil, map[string]bool{"amxtbr0": true}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.Join(ipt.snapshot(), "\n"), "archmox:amxtbr0") {
		t.Fatal("owned rule not removed")
	}
	// mode off never touches iptables
	off := &DockerCompat{Mode: "off", Run: ipt}
	n := len(ipt.calls)
	off.Sync(ctx, []string{"amxtbr0"}, nil)
	if len(ipt.calls) != n {
		t.Fatal("docker_compat=off ran iptables")
	}
}
