// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package qmp

import (
	"context"
	"strings"
	"testing"

	"github.com/digitalocean/go-libvirt"

	"archmox.dev/archmox/internal/api"
)

type fakeMon struct {
	cmds  []string
	flags []uint32
	reply string
}

func (f *fakeMon) QEMUDomainMonitorCommand(_ libvirt.Domain, cmd string, flags uint32) (string, error) {
	f.cmds = append(f.cmds, cmd)
	f.flags = append(f.flags, flags)
	return f.reply, nil
}

func TestQueryAllowList(t *testing.T) {
	f := &fakeMon{reply: `{"return": {"status": "running", "running": true}}`}
	c := New(f, libvirt.Domain{Name: "x"})
	out, err := c.Query(context.Background(), "query-status", nil)
	if err != nil || !strings.Contains(string(out), `"running": true`) {
		t.Fatalf("query-status: %s %v", out, err)
	}
	if f.cmds[0] != `{"execute":"query-status"}` || f.flags[0] != 0 {
		t.Errorf("sent %q flags %d", f.cmds[0], f.flags[0])
	}
	for _, bad := range []string{"system_reset", "blockdev-add", "quit", "cont", "stop", "device_del"} {
		if _, err := c.Query(context.Background(), bad, nil); !api.IsCode(err, api.CodeForbidden) {
			t.Errorf("%s was not refused: %v", bad, err)
		}
	}
	if len(f.cmds) != 1 {
		t.Errorf("refused commands reached the monitor: %v", f.cmds)
	}
	f.reply = `{"error": {"class": "GenericError", "desc": "nope"}}`
	if _, err := c.Query(context.Background(), "query-kvm", nil); err == nil || !strings.Contains(err.Error(), "nope") {
		t.Errorf("qmp error not surfaced: %v", err)
	}
}

func TestHMP(t *testing.T) {
	f := &fakeMon{reply: "balloon: actual=1024\r\n"}
	c := New(f, libvirt.Domain{})
	out, err := c.HMP(context.Background(), "info balloon")
	if err != nil || out == "" || f.flags[0] != hmpFlag {
		t.Fatalf("info balloon: %q %v flags %v", out, err, f.flags)
	}
	if _, err := c.HMP(context.Background(), "system_powerdown"); !api.IsCode(err, api.CodeForbidden) {
		t.Errorf("state-changing HMP accepted: %v", err)
	}
}
