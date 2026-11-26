// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package main

import (
	"context"
	"strings"
	"testing"

	"archmox.dev/archmox/internal/config"
)

// The live configuration on omarchyhq: five other ports are served.
const liveStatus = `{
  "TCP": {"443": {"HTTPS": true}, "8443": {"HTTPS": true}, "10000": {"TCPForward": "127.0.0.1:22"}},
  "Web": {
    "omarchyhq.tailf118d9.ts.net:443":  {"Handlers": {"/": {"Proxy": "http://127.0.0.1:3000"}}},
    "omarchyhq.tailf118d9.ts.net:8443": {"Handlers": {"/": {"Proxy": "http://127.0.0.1:8080"}}}
  }
}`

const withOurs = `{
  "TCP": {"443": {"HTTPS": true}, "8006": {"HTTPS": true}},
  "Web": {
    "omarchyhq.tailf118d9.ts.net:443":  {"Handlers": {"/": {"Proxy": "http://127.0.0.1:3000"}}},
    "omarchyhq.tailf118d9.ts.net:8006": {"Handlers": {"/": {"Proxy": "unix:/run/archmox/proxy/proxy.sock"}}}
  }
}`

type fakeTS struct {
	status string
	calls  []string
}

func (f *fakeTS) run(_ context.Context, args ...string) ([]byte, error) {
	f.calls = append(f.calls, strings.Join(args, " "))
	if len(args) >= 2 && args[0] == "serve" && args[1] == "status" {
		return []byte(f.status), nil
	}
	return nil, nil
}

func TestTSServe(t *testing.T) {
	cfg := config.Defaults()
	cases := []struct {
		name, status, action string
		port                 int
		wantErr              bool
		wantCall             string
	}{
		{"up on a free port", liveStatus, "up", 8006, false, "serve --bg --https=8006 unix:/run/archmox/proxy/proxy.sock"},
		{"up already ours", withOurs, "up", 8006, false, ""},
		{"up refuses a foreign https port", liveStatus, "up", 443, true, ""},
		{"up refuses a tcp forward", liveStatus, "up", 10000, true, ""},
		{"down ours", withOurs, "down", 8006, false, "serve --https=8006 off"},
		{"down not served", liveStatus, "down", 8006, false, ""},
		{"down refuses foreign", liveStatus, "down", 8443, true, ""},
		{"empty status", "", "up", 8006, false, "serve --bg --https=8006 unix:/run/archmox/proxy/proxy.sock"},
		{"bad action", liveStatus, "reset", 8006, true, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cfg.Tailscale.Serve.HTTPSPort = c.port
			f := &fakeTS{status: c.status}
			_, err := tsserve(context.Background(), cfg, c.action, f.run)
			if (err != nil) != c.wantErr {
				t.Fatalf("err = %v", err)
			}
			var mutating []string
			for _, call := range f.calls {
				if !strings.HasPrefix(call, "serve status") {
					mutating = append(mutating, call)
				}
				if strings.Contains(call, "reset") {
					t.Fatal("tailscale serve reset must never run")
				}
			}
			switch {
			case c.wantCall == "" && len(mutating) > 0:
				t.Fatalf("unexpected calls %v", mutating)
			case c.wantCall != "" && (len(mutating) != 1 || mutating[0] != c.wantCall):
				t.Fatalf("calls %v, want %q", mutating, c.wantCall)
			}
		})
	}
}
