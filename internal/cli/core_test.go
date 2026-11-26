// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package cli

import (
	"context"
	"encoding/json"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"archmox.dev/archmox/internal/access"
	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/apply"
	"archmox.dev/archmox/internal/auth"
	"archmox.dev/archmox/internal/config"
	"archmox.dev/archmox/internal/events"
	"archmox.dev/archmox/internal/server"
	"archmox.dev/archmox/internal/store"
	"archmox.dev/archmox/internal/system"
	"archmox.dev/archmox/internal/tasks"
)

// startDaemon runs the real system and access modules on a unix socket,
// every connection authenticated as root@pam via peercred.
func startDaemon(t *testing.T) string {
	t.Helper()
	cfg := config.Defaults()
	cfg.Node.Name = "n1"
	st := store.NewMemory()
	tm, err := tasks.Open(tasks.Options{Dir: t.TempDir(), Node: "n1", Store: st, Events: events.NewBus(), Log: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { tm.Close(context.Background()) })
	acc := access.NewModule()
	srv := server.New(&server.Deps{Config: cfg, Node: "n1", Store: st, Tasks: tm, RBAC: acc, Apply: apply.NewRegistry(), Log: slog.New(slog.DiscardHandler)},
		acc, system.NewModule(), acc)
	if err := srv.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(t.TempDir(), "d.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	hs := &http.Server{Handler: srv.Handler(), ConnContext: func(ctx context.Context, _ net.Conn) context.Context {
		return server.WithConnInfo(ctx, auth.ConnInfo{PeerUID: 0})
	}}
	go hs.Serve(ln)
	t.Cleanup(func() { hs.Close() })
	return sock
}

func TestApplyAndAccessCommands(t *testing.T) {
	sock := startDaemon(t)
	f := filepath.Join(t.TempDir(), "res.yaml")
	if err := os.WriteFile(f, []byte(`
groups:
  - groupid: admins
users:
  - userid: ionutz@pam
    groups: [admins]
acl:
  - {path: /, type: group, ugid: admins, roleid: Administrator}
`), 0o600); err != nil {
		t.Fatal(err)
	}
	code, out, errs := run(t, sock, "apply", "-f", f, "--dry-run")
	if code != 0 || !strings.Contains(out, "create  user       ionutz@pam") {
		t.Fatalf("dry run: %d %q %q", code, out, errs)
	}
	code, out, errs = run(t, sock, "apply", "-f", f, "--owner", "test")
	if code != 0 || !strings.Contains(out, "create") || !strings.Contains(errs, "TASK OK") {
		t.Fatalf("apply: %d %q %q", code, out, errs)
	}
	code, out, _ = run(t, sock, "apply", "-f", f, "--owner", "test")
	if code != 0 || strings.TrimSpace(out) != "no changes" {
		t.Fatalf("second apply: %d %q", code, out)
	}

	code, out, _ = run(t, sock, "access", "user", "list", "-o", "json")
	var users []api.User
	if code != 0 || json.Unmarshal([]byte(out), &users) != nil || len(users) != 1 || users[0].ManagedBy != "test" {
		t.Fatalf("user list: %d %q", code, out)
	}
	code, out, errs = run(t, sock, "access", "token", "create", "ionutz@pam", "ci", "--comment", "ci")
	if code != 0 || !strings.Contains(out, "token:  ionutz@pam!ci") || !strings.Contains(errs, "shown only once") {
		t.Fatalf("token create: %d %q %q", code, out, errs)
	}
	code, out, _ = run(t, sock, "access", "acl", "add", "/vms", "--token", "ionutz@pam!ci", "--role", "VMUser")
	if code != 0 || !strings.Contains(out, "true") {
		t.Fatalf("acl add: %d %q", code, out)
	}
	code, out, _ = run(t, sock, "access", "permissions", "--userid", "ionutz@pam!ci")
	if code != 0 || !strings.Contains(out, "/vms: ") || !strings.Contains(out, "VM.PowerMgmt") {
		t.Fatalf("token permissions: %d %q", code, out)
	}
	if code, _, errs = run(t, sock, "access", "acl", "add", "/"); code != 2 {
		t.Fatalf("acl add without subject: %d %q", code, errs)
	}
	code, out, _ = run(t, sock, "access", "me")
	if code != 0 || !strings.Contains(out, "userid: root@pam") {
		t.Fatalf("me: %d %q", code, out)
	}
	code, out, _ = run(t, sock, "access", "pool", "create", "lab")
	if code != 0 {
		t.Fatalf("pool create: %d %q", code, out)
	}
	if code, out, _ = run(t, sock, "access", "pool", "add", "lab", "--vms", "9001,9002"); code != 0 || !strings.Contains(out, "true") {
		t.Fatalf("pool add: %d %q", code, out)
	}
}

func TestSetupAndConfigCheck(t *testing.T) {
	code, out, errs := run(t, "/nonexistent", "setup", "--output", "-", "--node", "omarchyhq", "--admin-login", "ionutz.jr@gmail.com", "--pam-admin", "ionutz")
	if code != 0 || !strings.Contains(out, "login: ionutz.jr@gmail.com") || !strings.Contains(out, "userid: ionutz@pam") {
		t.Fatalf("setup: %d %q %q", code, out, errs)
	}
	p := filepath.Join(t.TempDir(), "archmox.yaml")
	if code, _, errs = run(t, "/nonexistent", "setup", "--output", p, "--node", "omarchyhq"); code != 0 {
		t.Fatalf("setup to file: %d %q", code, errs)
	}
	if code, _, _ = run(t, "/nonexistent", "setup", "--output", p); code != 1 {
		t.Fatal("setup must not overwrite without --force")
	}
	if code, out, errs = run(t, "/nonexistent", "config", "check", "-c", p); code != 0 || !strings.Contains(out, "OK") {
		t.Fatalf("config check: %d %q %q", code, out, errs)
	}
	bad := filepath.Join(t.TempDir(), "bad.yaml")
	_ = os.WriteFile(bad, []byte("version: 2\nbogus: 1\n"), 0o600)
	if code, _, _ = run(t, "/nonexistent", "config", "check", "-c", bad); code != 1 {
		t.Fatal("bad config accepted")
	}
}
