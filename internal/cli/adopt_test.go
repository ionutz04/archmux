// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package cli

import (
	"encoding/json"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"archmox.dev/archmox/internal/api"
)

func startAdoptFake(t *testing.T) (string, *[]string) {
	t.Helper()
	f := &fakeDaemon{}
	mux := f.handler().(*http.ServeMux)
	var mu sync.Mutex
	var bodies []string
	record := func(r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, r.URL.Path+" "+string(b))
		mu.Unlock()
	}
	mux.HandleFunc("GET /api/v1/nodes/n1/adopt/scan", func(w http.ResponseWriter, _ *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{
			"candidates": []api.AdoptCandidate{
				{Kind: "vm", Name: "ubuntu2204", State: "running", Issues: []api.AdoptIssue{{Severity: "info", Message: "preserved: watchdog"}}},
				{Kind: "vm", Name: "old", State: "stopped", Managed: true, VMID: 101},
				{Kind: "network", Name: "default", State: "active", Issues: []api.AdoptIssue{{Severity: "blocker", Message: "nope"}}},
			},
			"host_checks": []map[string]string{{"id": "ufw", "status": "ok", "message": "ufw active"}},
		})
	})
	mux.HandleFunc("POST /api/v1/nodes/n1/adopt", func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, r.URL.Path+" "+string(b))
		mu.Unlock()
		var req api.AdoptRequest
		json.Unmarshal(b, &req)
		if req.DryRun {
			json.NewEncoder(w).Encode(api.AdoptCandidate{Kind: "vm", Name: req.Name, VMID: req.VMID, State: "running", Autostart: true,
				Disks:          []api.AdoptDisk{{Slot: "virtio0", Target: "vda", Path: "/var/lib/libvirt/images/ubuntu2204.qcow2", VolID: "libvirt-images:ubuntu2204.qcow2"}},
				Nets:           []api.AdoptNIC{{Slot: "net0", MAC: "52:54:00:27:d7:c8", Source: "default", Network: "default"}},
				CreateStorages: []string{"libvirt-images"}, RegisterNetworks: []string{"default"},
				Issues: []api.AdoptIssue{{Severity: "info", Message: "preserved: rng virtio preserved"}}})
			return
		}
		w.WriteHeader(http.StatusAccepted)
		json.NewEncoder(w).Encode(api.TaskRef{UPID: testUPID})
	})
	mux.HandleFunc("POST /api/v1/nodes/n1/adopt/release", func(w http.ResponseWriter, r *http.Request) {
		record(r)
		w.WriteHeader(http.StatusAccepted)
		json.NewEncoder(w).Encode(api.TaskRef{UPID: testUPID})
	})
	mux.HandleFunc("GET /api/v1/nodes/n1/adopt/backups", func(w http.ResponseWriter, _ *http.Request) {
		json.NewEncoder(w).Encode([]map[string]any{{"dir": "/var/lib/archmox/backup/libvirt-xml/20261126T150000Z", "time": "2026-11-26T15:00:00Z", "files": []string{"a", "b"}}})
	})
	sock := filepath.Join(t.TempDir(), "d.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: mux}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
	return sock, &bodies
}

func TestAdoptCLI(t *testing.T) {
	sock, bodies := startAdoptFake(t)
	code, out, errs := run(t, sock, "adopt", "scan")
	if code != 0 || !strings.Contains(out, "ubuntu2204") || !strings.Contains(out, "vmid 101") || !strings.Contains(out, "network default: blocker: nope") || !strings.Contains(out, "ufw active") {
		t.Fatalf("scan: %d %q %q", code, out, errs)
	}
	code, out, errs = run(t, sock, "adopt", "vm", "ubuntu2204", "--vmid", "100", "--dry-run")
	if code != 0 || !strings.Contains(out, "becomes VM 100") || !strings.Contains(out, "-> libvirt-images:ubuntu2204.qcow2") ||
		!strings.Contains(out, "registers network: default") || !strings.Contains(out, "creates storage: libvirt-images") {
		t.Fatalf("dry run: %d %q %q", code, out, errs)
	}
	if code, _, errs = run(t, sock, "adopt", "vm", "ubuntu2204", "--vmid", "100"); code != 0 {
		t.Fatalf("adopt: %d %s", code, errs)
	}
	if code, _, errs = run(t, sock, "adopt", "network", "sportradar"); code != 0 {
		t.Fatalf("adopt network: %d %s", code, errs)
	}
	if code, _, errs = run(t, sock, "adopt", "release", "--vmid", "100"); code != 0 {
		t.Fatalf("release: %d %s", code, errs)
	}
	if code, _, _ = run(t, sock, "adopt", "release"); code != 2 {
		t.Fatalf("release without target: %d", code)
	}
	code, out, _ = run(t, sock, "adopt", "backups")
	if code != 0 || !strings.Contains(out, "20261126T150000Z") || !strings.Contains(out, "virsh define") {
		t.Fatalf("backups: %d %q", code, out)
	}
	got := strings.Join(*bodies, "\n")
	for _, want := range []string{
		`/api/v1/nodes/n1/adopt {"kind":"vm","name":"ubuntu2204","vmid":100,"dry_run":true}`,
		`/api/v1/nodes/n1/adopt {"kind":"vm","name":"ubuntu2204","vmid":100}`,
		`/api/v1/nodes/n1/adopt {"kind":"network","name":"sportradar"}`,
		`/api/v1/nodes/n1/adopt/release {"vmid":100}`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("request %s missing in:\n%s", want, got)
		}
	}
}
