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
	"archmox.dev/archmox/internal/auth"
	"archmox.dev/archmox/internal/config"
	"archmox.dev/archmox/internal/server"
	"archmox.dev/archmox/internal/storage"
	"archmox.dev/archmox/internal/store"
	"archmox.dev/archmox/internal/system"
	"archmox.dev/archmox/internal/tasks"
)

// startStorageDaemon serves the real system+storage modules on a unix
// socket; every connection is treated as root.
func startStorageDaemon(t *testing.T) string {
	t.Helper()
	st := store.NewMemory()
	tm, err := tasks.Open(tasks.Options{Dir: t.TempDir(), Node: "n1", Store: st, Log: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { tm.Close(context.Background()) })
	cfg := config.Defaults()
	cfg.Node.Name = "n1"
	cfg.Paths.StateDir = t.TempDir()
	acc := access.NewModule()
	srv := server.New(&server.Deps{Config: cfg, Node: "n1", Store: st, Tasks: tm, RBAC: acc, Log: slog.New(slog.DiscardHandler)},
		acc, system.NewModule(), storage.NewModule())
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

func TestStorageCLI(t *testing.T) {
	if _, err := os.Stat("/usr/bin/qemu-img"); err != nil {
		t.Skip("qemu-img not installed")
	}
	sock := startStorageDaemon(t)
	base := filepath.Join(t.TempDir(), "s")
	must := func(args ...string) string {
		t.Helper()
		code, out, errs := run(t, sock, args...)
		if code != 0 {
			t.Fatalf("archmox %s: code %d: %s", strings.Join(args, " "), code, errs)
		}
		return out
	}
	must("storage", "add", "dir", "s1", "--path", base, "--nocow=false")
	if out := must("storage", "list"); !strings.Contains(out, "s1") || !strings.Contains(out, base) {
		t.Fatalf("list: %s", out)
	}
	if out := must("storage", "alloc", "s1", "9001", "8M"); strings.TrimSpace(out) != "s1:9001/vm-9001-disk-0.qcow2" {
		t.Fatalf("alloc: %q", out)
	}
	iso := filepath.Join(t.TempDir(), "x.iso")
	os.WriteFile(iso, []byte("iso data"), 0o644)
	must("storage", "upload", "s1", iso, "--checksum", "deb36af2816fa0dce7500d7e1d7385f6d7b777037fefc5558d463747876e4bd4")
	if code, _, errs := run(t, sock, "storage", "upload", "s1", iso, "--filename", "y.iso", "--checksum", strings.Repeat("0", 64)); code != 1 || !strings.Contains(errs, "checksum mismatch") {
		t.Fatalf("bad checksum upload: %d %s", code, errs)
	}
	out := must("storage", "content", "s1", "-o", "json")
	var vols []api.Volume
	if err := json.Unmarshal([]byte(out), &vols); err != nil || len(vols) != 2 {
		t.Fatalf("content: %v %s", err, out)
	}
	must("storage", "set", "s1", "--content", "images,iso", "--format", "raw")
	must("storage", "free", "s1:9001/vm-9001-disk-0.qcow2")
	if out := must("storage", "status"); !strings.Contains(out, "s1") {
		t.Fatalf("status: %s", out)
	}
	must("storage", "remove", "s1")
	if _, err := os.Stat(filepath.Join(base, "template/iso/x.iso")); err != nil {
		t.Fatalf("uploaded file: %v", err)
	}
}
