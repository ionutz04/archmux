// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package system_test

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/auth"
	"archmox.dev/archmox/internal/server"
	"archmox.dev/archmox/internal/system"
)

func TestEventsSSE(t *testing.T) {
	e := newApplyEnv(t, nil)
	hs := httptest.NewUnstartedServer(e.srv.Handler())
	hs.Config.ConnContext = func(ctx context.Context, _ net.Conn) context.Context {
		return server.WithConnInfo(ctx, auth.ConnInfo{PeerUID: 0})
	}
	hs.Start()
	defer hs.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", hs.URL+"/api/v1/events?types=guest.status,node.status", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("content type %q", ct)
	}
	rd := bufio.NewReader(resp.Body)
	if l, _ := rd.ReadString('\n'); !strings.HasPrefix(l, ":") {
		t.Fatalf("first line %q", l)
	}
	// Subscription is registered before the first comment is flushed.
	e.bus.Publish(api.Event{Type: "storage.status", Node: "n1", ID: "storage/n1/local"}) // filtered by ?types
	e.bus.Publish(api.Event{Type: "guest.status", Node: "n1", ID: "qemu/100", Data: json.RawMessage(`{"status":"running"}`)})
	var lines []string
	for len(lines) < 2 {
		l, err := rd.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		l = strings.TrimRight(l, "\n")
		if l == "" || strings.HasPrefix(l, ":") {
			continue
		}
		lines = append(lines, l)
	}
	if lines[0] != "event: guest.status" || !strings.HasPrefix(lines[1], "data: ") {
		t.Fatalf("lines %q", lines)
	}
	var ev api.Event
	if err := json.Unmarshal([]byte(strings.TrimPrefix(lines[1], "data: ")), &ev); err != nil || ev.ID != "qemu/100" {
		t.Fatalf("event %+v %v", ev, err)
	}
}

func TestEventPerm(t *testing.T) {
	cases := []struct {
		e    api.Event
		path string
		priv auth.Priv
	}{
		{api.Event{Type: "guest.status", ID: "qemu/100"}, "/vms/100", auth.VMAudit},
		{api.Event{Type: "guest.config", ID: "lxc/101"}, "/vms/101", auth.VMAudit},
		{api.Event{Type: "node.status", Node: "n1"}, "/nodes/n1", auth.SysAudit},
		{api.Event{Type: "storage.status", ID: "storage/n1/local"}, "/storage/local", auth.DatastoreAudit},
		{api.Event{Type: "network.pending", Node: "n1", ID: "network/n1/vmbr0"}, "/network/n1/vmbr0", auth.NetworkAudit},
		{api.Event{Type: "cluster.pending"}, "/cluster", auth.ClusterAudit},
		{api.Event{Type: "task.end", Node: "n1"}, "/nodes/n1", auth.SysAudit},
	}
	for _, c := range cases {
		p, pr := system.EventPerm(c.e)
		if p != c.path || pr != c.priv {
			t.Errorf("%s %s: got %s %s", c.e.Type, c.e.ID, p, pr)
		}
	}
}
