// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package network

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"archmox.dev/archmox/internal/api"
)

type recRunner struct {
	mu    sync.Mutex
	calls []string
}

func (r *recRunner) Run(_ context.Context, _ []byte, name string, args ...string) ([]byte, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, name+" "+strings.Join(args, " "))
	return nil, nil
}

func TestNetworkdApplyRestore(t *testing.T) {
	dir := t.TempDir()
	// a foreign file that must never be touched
	foreign := filepath.Join(dir, "20-wired.network")
	os.WriteFile(foreign, []byte("[Match]\nName=enp86s0\n"), 0o644)
	run := &recRunner{}
	b := NewNetworkdBackend(fakeSys(t, "amxtbr0"), run)
	b.Dir = dir
	ctx := context.Background()

	set := []api.NetworkConfig{{ID: "amxtbr0", Type: api.NetBridge, Method: "static", CIDR: "10.250.0.1/24"}}
	cp, err := b.Apply(ctx, set, ApplyOptions{})
	if err != nil {
		t.Fatal(err)
	}
	cur, _ := b.Current(ctx)
	if len(cur) != 1 || cur[0].ID != "amxtbr0" || cur[0].CIDR != "10.250.0.1/24" {
		t.Fatalf("current: %+v", cur)
	}
	if d, _ := b.Diff(ctx, nil); !strings.Contains(d, "- file 50-archmox-amxtbr0.netdev") {
		t.Fatalf("diff: %s", d)
	}
	if err := b.Restore(ctx, cp); err != nil {
		t.Fatal(err)
	}
	files, _ := os.ReadDir(dir)
	if len(files) != 1 || files[0].Name() != "20-wired.network" {
		t.Fatalf("restore left %v", files)
	}
	joined := strings.Join(run.calls, "\n")
	if !strings.Contains(joined, "networkctl reload") || !strings.Contains(joined, "ip link delete dev amxtbr0") {
		t.Fatalf("calls: %s", joined)
	}
	if strings.Contains(joined, "enp86s0") {
		t.Fatalf("touched the uplink: %s", joined)
	}
}
