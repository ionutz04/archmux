// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

//go:build integration

package cluster

import (
	"context"
	"os"
	"testing"
	"time"

	"archmox.dev/archmox/internal/config"
	"archmox.dev/archmox/internal/tailscale"
)

// TestLiveTailnetDiscovery runs discovery against the real tailscaled
// LocalAPI (read-only): no tag:archmox peers exist today, so no candidates
// may be listed and no error may be returned. The node binds its cluster
// port to loopback (BindIP) so the host's Tailscale IP is never used.
//
//	ARCHMOX_IT=1 go test -tags integration ./internal/cluster/
func TestLiveTailnetDiscovery(t *testing.T) {
	if os.Getenv("ARCHMOX_IT") == "" {
		t.Skip("ARCHMOX_IT not set")
	}
	if _, err := os.Stat(config.DefaultTSSocket); err != nil {
		t.Skipf("tailscaled socket: %v", err)
	}
	ts := tailscale.New(config.DefaultTSSocket)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	st, err := ts.Status(ctx)
	if err != nil {
		t.Skipf("tailscale status: %v", err)
	}
	t.Logf("tailscale %s backend=%s self=%s peers=%d", st.Version, st.BackendState, st.Self.DNSName, len(st.Peer))

	cfg := config.Defaults()
	cfg.Node.Name = "ittest"
	cfg.Paths.StateDir = t.TempDir()
	cfg.Listen.ClusterPort = freePort(t)
	n, err := Open(ctx, Options{Config: cfg, Log: testLogger(t), Tailscale: ts, BindIP: []byte{127, 0, 0, 1}, RaftConfig: fastRaft})
	if err != nil {
		t.Fatal(err)
	}
	defer n.Close()
	list, err := n.discover(ctx)
	if err != nil {
		t.Fatalf("discovery against the live tailnet errored: %v", err)
	}
	if len(list) != 0 {
		t.Fatalf("unexpected candidates: %+v", list)
	}
	status, err := n.Status(ctx)
	if err != nil || status.Mode != "single" || status.Leader != "ittest" {
		t.Fatalf("status: %+v %v", status, err)
	}
}
