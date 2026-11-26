// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"archmox.dev/archmox/internal/api"
)

// fakeDaemon serves a tiny subset of the API on a unix socket.
type fakeDaemon struct {
	mu       sync.Mutex
	polls    int
	finalErr string
	bodies   []string
}

const testUPID = "UPID:n1:6553F100:00000001:qmstart:9001:root@pam:"

func (f *fakeDaemon) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/version", func(w http.ResponseWriter, _ *http.Request) {
		json.NewEncoder(w).Encode(map[string]string{"version": "1.2.3", "commit": "abc", "api": "v1", "node": "n1"})
	})
	mux.HandleFunc("POST /api/v1/nodes/n1/qemu/9001/status/start", func(w http.ResponseWriter, r *http.Request) {
		var b bytes.Buffer
		b.ReadFrom(r.Body)
		f.mu.Lock()
		f.bodies = append(f.bodies, b.String())
		f.mu.Unlock()
		w.WriteHeader(http.StatusAccepted)
		json.NewEncoder(w).Encode(api.TaskRef{UPID: testUPID})
	})
	mux.HandleFunc("GET /api/v1/nodes/n1/tasks/{upid}/status", func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("upid") != testUPID {
			w.WriteHeader(404)
			json.NewEncoder(w).Encode(api.NotFound("no such task"))
			return
		}
		f.mu.Lock()
		f.polls++
		polls := f.polls
		f.mu.Unlock()
		t := api.Task{UPID: testUPID, Node: "n1", Type: "qmstart", ID: "9001", User: "root@pam", Status: api.TaskRunning}
		if polls >= 2 {
			t.Status, t.ExitStatus = api.TaskOK, "OK"
			if f.finalErr != "" {
				t.Status, t.ExitStatus = api.TaskError, f.finalErr
			}
		}
		json.NewEncoder(w).Encode(t)
	})
	mux.HandleFunc("GET /api/v1/nodes/n1/tasks/{upid}/log", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		polls := f.polls
		f.mu.Unlock()
		all := []string{"starting"}
		if polls >= 2 {
			all = append(all, "TASK OK")
		}
		start := 0
		if s := r.URL.Query().Get("start"); s != "" {
			start = int(s[0] - '0')
		}
		lg := api.TaskLog{Total: len(all), Lines: []api.TaskLogLine{}}
		for i := start; i < len(all); i++ {
			lg.Lines = append(lg.Lines, api.TaskLogLine{N: i, T: all[i]})
		}
		json.NewEncoder(w).Encode(lg)
	})
	mux.HandleFunc("GET /api/v1/nodes/n1/tasks", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode([]api.Task{{UPID: testUPID, Type: "qmstart", ID: "9001", User: "root@pam", Status: api.TaskOK}})
	})
	mux.HandleFunc("GET /api/v1/boom", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(422)
		json.NewEncoder(w).Encode(api.Validation(map[string]string{"memory.size": "too small"}))
	})
	return mux
}

func startFake(t *testing.T, f *fakeDaemon) string {
	t.Helper()
	sock := filepath.Join(t.TempDir(), "d.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: f.handler()}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
	return sock
}

func run(t *testing.T, sock string, args ...string) (int, string, string) {
	t.Helper()
	var out, errb bytes.Buffer
	a := &App{Out: &out, Err: &errb, PollInterval: time.Millisecond}
	t.Setenv("ARCHMOX_URL", "")
	t.Setenv("ARCHMOX_OUTPUT", "")
	code := Run(context.Background(), a, append([]string{"--socket", sock}, args...))
	return code, out.String(), errb.String()
}

func TestVersion(t *testing.T) {
	sock := startFake(t, &fakeDaemon{})
	code, out, errs := run(t, sock, "version")
	if code != 0 || !strings.Contains(out, "archmoxd 1.2.3 (abc) api v1 on n1") {
		t.Fatalf("code %d out %q err %q", code, out, errs)
	}
	code, out, _ = run(t, sock, "version", "-o", "json")
	var v map[string]map[string]any
	if code != 0 || json.Unmarshal([]byte(out), &v) != nil || v["daemon"]["node"] != "n1" {
		t.Fatalf("json: %d %q", code, out)
	}
	code, out, _ = run(t, sock, "version", "-o", "yaml")
	if code != 0 || !strings.Contains(out, "daemon:\n") || !strings.Contains(out, "node: n1") {
		t.Fatalf("yaml: %d %q", code, out)
	}
}

func TestUnreachableDaemon(t *testing.T) {
	code, _, errs := run(t, filepath.Join(t.TempDir(), "none.sock"), "version")
	if code != 1 || !strings.Contains(errs, "cannot reach archmoxd") {
		t.Fatalf("code %d err %q", code, errs)
	}
}

func TestUsageErrors(t *testing.T) {
	sock := startFake(t, &fakeDaemon{})
	for _, args := range [][]string{{"nosuchcmd"}, {"api", "get"}, {"version", "-o", "xml"}, {"--bogus"}, {"api", "frob", "/x"}} {
		if code, _, errs := run(t, sock, args...); code != 2 {
			t.Errorf("%v: code %d (%s)", args, code, errs)
		}
	}
}

func TestAPIErrorRendering(t *testing.T) {
	sock := startFake(t, &fakeDaemon{})
	code, _, errs := run(t, sock, "api", "get", "/boom")
	if code != 1 || !strings.Contains(errs, "parameter validation failed (validation_failed)") || !strings.Contains(errs, "memory.size: too small") {
		t.Fatalf("code %d err %q", code, errs)
	}
}

func TestAPITaskWait(t *testing.T) {
	f := &fakeDaemon{}
	sock := startFake(t, f)
	code, out, errs := run(t, sock, "api", "create", "/nodes/n1/qemu/9001/status/start", `{"timeout": 5}`)
	if code != 0 {
		t.Fatalf("code %d err %q", code, errs)
	}
	if errs != "starting\nTASK OK\n" {
		t.Fatalf("followed log = %q", errs)
	}
	if out != "" {
		t.Fatalf("table output should be empty, got %q", out)
	}
	if len(f.bodies) != 1 || f.bodies[0] != `{"timeout":5}` {
		t.Fatalf("bodies %q", f.bodies)
	}

	// --async prints the UPID only.
	code, out, _ = run(t, sock, "--async", "api", "post", "/nodes/n1/qemu/9001/status/start")
	if code != 0 || strings.TrimSpace(out) != testUPID {
		t.Fatalf("async: %d %q", code, out)
	}
}

func TestTaskFailureExitCode(t *testing.T) {
	f := &fakeDaemon{finalErr: "disk full"}
	sock := startFake(t, f)
	code, out, errs := run(t, sock, "-o", "json", "api", "post", "/nodes/n1/qemu/9001/status/start")
	if code != 1 || !strings.Contains(errs, "disk full") {
		t.Fatalf("code %d err %q", code, errs)
	}
	var tk api.Task
	if json.Unmarshal([]byte(out), &tk) != nil || tk.Status != api.TaskError {
		t.Fatalf("json task output %q", out)
	}
}

func TestTaskCommands(t *testing.T) {
	sock := startFake(t, &fakeDaemon{})
	code, out, errs := run(t, sock, "task", "list")
	if code != 0 || !strings.HasPrefix(out, "UPID") || !strings.Contains(out, testUPID) || !strings.Contains(out, "qmstart") {
		t.Fatalf("list: %d %q %q", code, out, errs)
	}
	code, out, _ = run(t, sock, "task", "wait", testUPID)
	if code != 0 || !strings.Contains(out, "status") || !strings.Contains(out, "ok") {
		t.Fatalf("wait: %d %q", code, out)
	}
	code, _, errs = run(t, sock, "task", "status", "garbage")
	if code != 1 || !strings.Contains(errs, "invalid UPID") {
		t.Fatalf("bad upid: %d %q", code, errs)
	}
}

func TestPrintTable(t *testing.T) {
	var b bytes.Buffer
	a := &App{Out: &b, Output: OutputTable}
	rows := []map[string]any{{"vmid": 100, "name": "a", "tags": []string{"x"}}, {"vmid": 101, "name": "bb", "mem": 1.5}}
	if err := a.Print(rows); err != nil {
		t.Fatal(err)
	}
	want := "MEM  NAME  TAGS   VMID\n     a     [\"x\"]  100\n1.5  bb           101\n"
	if b.String() != want {
		t.Fatalf("table:\n%q\nwant\n%q", b.String(), want)
	}
	b.Reset()
	a.Print(map[string]any{"b": true, "a": nil})
	if b.String() != "a  \nb  true\n" {
		t.Fatalf("kv table %q", b.String())
	}
	b.Reset()
	a.Print(rows, "vmid", "name")
	if !strings.HasPrefix(b.String(), "VMID  NAME\n100   a\n") {
		t.Fatalf("columns %q", b.String())
	}
}

func TestRegister(t *testing.T) {
	saved := registry
	defer func() { registry = saved }()
	called := false
	Register(func(a *App) *cobra.Command {
		return &cobra.Command{Use: "zzz", RunE: func(c *cobra.Command, _ []string) error {
			called = true
			return a.Print(map[string]int{"answer": 42})
		}}
	})
	code, out, _ := run(t, "/nonexistent", "-o", "json", "zzz")
	if code != 0 || !called || !strings.Contains(out, `"answer": 42`) {
		t.Fatalf("code %d out %q", code, out)
	}
}
