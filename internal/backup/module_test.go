// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package backup

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/apply"
	"archmox.dev/archmox/internal/auth"
	"archmox.dev/archmox/internal/config"
	"archmox.dev/archmox/internal/events"
	"archmox.dev/archmox/internal/server"
	"archmox.dev/archmox/internal/storage"
	"archmox.dev/archmox/internal/store"
	"archmox.dev/archmox/internal/tasks"
)

// ---------------------------------------------------------------- fakes

type allowAll struct{}

func (allowAll) Check(context.Context, auth.Principal, string, []auth.Priv, bool) error { return nil }
func (allowAll) Privileges(context.Context, auth.Principal, string) ([]auth.Priv, error) {
	return auth.AllPrivs, nil
}
func (allowAll) Permissions(context.Context, auth.Principal) (map[string][]auth.Priv, error) {
	return map[string][]auth.Priv{"/": auth.AllPrivs}, nil
}

type rootAuth struct{}

func (rootAuth) Authenticate(context.Context, *http.Request, auth.ConnInfo) (auth.Principal, error) {
	return auth.Principal{UserID: "root@pam", Method: auth.MethodPeerCred}, nil
}

// fakeStorage is a dir storage "bk" (backup) and "img" (images) under root.
type fakeStorage struct {
	storage.Manager
	root string
	mu   sync.Mutex
	prot map[string]bool
}

func (f *fakeStorage) Get(_ context.Context, id string) (*api.StorageConfig, error) {
	switch id {
	case "bk":
		return &api.StorageConfig{ID: id, Type: api.StorageDir, Path: f.root, Content: []api.ContentType{api.ContentBackup}}, nil
	case "img":
		return &api.StorageConfig{ID: id, Type: api.StorageDir, Path: f.root, Content: []api.ContentType{api.ContentImages, api.ContentRootdir}}, nil
	}
	return nil, api.NotFound("storage %s", id)
}

func (f *fakeStorage) Path(_ context.Context, volid string) (string, string, error) {
	v, err := api.ParseVolID(volid)
	if err != nil {
		return "", "", err
	}
	name, ok := strings.CutPrefix(v.Name, "backup/")
	if !ok {
		return filepath.Join(f.root, "images", v.Name), "qcow2", nil
	}
	return filepath.Join(f.root, "dump", name), "", nil
}

func (f *fakeStorage) Free(ctx context.Context, volid string) error {
	p, _, _ := f.Path(ctx, volid)
	return os.Remove(p)
}

func (f *fakeStorage) ListContent(_ context.Context, st string, _ api.ContentType, vmid api.VMID) ([]api.Volume, error) {
	ents, _ := os.ReadDir(filepath.Join(f.root, "dump"))
	var out []api.Volume
	for _, e := range ents {
		info, ok := ParseArchiveName(e.Name())
		if !ok || vmid != 0 && info.VMID != vmid {
			continue
		}
		volid := st + ":backup/" + e.Name()
		f.mu.Lock()
		out = append(out, api.Volume{VolID: volid, VMID: info.VMID, Protected: f.prot[volid]})
		f.mu.Unlock()
	}
	return out, nil
}

func (f *fakeStorage) SetVolumeAttrs(_ context.Context, volid string, _ *string, p *bool) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if p != nil {
		f.prot[volid] = *p
	}
	return true, nil
}

type harness struct {
	t    *testing.T
	m    *Module
	srv  *server.Server
	st   store.Store
	tm   tasks.Manager
	bus  events.Bus
	stor *fakeStorage
	now  time.Time
	mu   sync.Mutex
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	st := store.NewMemory()
	bus := events.NewBus()
	tm, err := tasks.Open(tasks.Options{Dir: t.TempDir(), Node: "n1", Store: st, Events: bus, Log: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tm.Close(context.Background()) })
	stor := &fakeStorage{root: t.TempDir(), prot: map[string]bool{}}
	h := &harness{t: t, st: st, tm: tm, bus: bus, stor: stor, now: time.Date(2026, 11, 26, 10, 0, 0, 0, time.Local)}
	m := NewModule(nil, nil, stor)
	m.NoLoop = true
	m.Now = func() time.Time { h.mu.Lock(); defer h.mu.Unlock(); return h.now }
	cfg := config.Defaults()
	cfg.Node.Name = "n1"
	deps := &server.Deps{Config: cfg, Node: "n1", Store: st, Tasks: tm, Events: bus, RBAC: allowAll{}, Apply: apply.NewRegistry(), Log: slog.New(slog.DiscardHandler)}
	srv := server.New(deps, rootAuth{}, m)
	if err := srv.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	h.m, h.srv = m, srv
	return h
}

func (h *harness) setNow(t time.Time) { h.mu.Lock(); h.now = t; h.mu.Unlock() }

func (h *harness) do(method, path string, body any) (int, []byte) {
	h.t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = strings.NewReader(string(b))
	}
	req := httptest.NewRequest(method, "/api/v1"+path, rd)
	req = req.WithContext(server.WithConnInfo(req.Context(), auth.ConnInfo{PeerUID: 0}))
	rec := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(rec, req)
	return rec.Code, rec.Body.Bytes()
}

// guest stores a guest config document.
func (h *harness) guest(t api.GuestType, vmid api.VMID, node string) {
	key, doc := store.KeyVM(int(vmid)), map[string]any{"vmid": vmid, "node": node, "name": "vm" + vmid.String()}
	if t == api.GuestLXC {
		key, doc = store.KeyCT(int(vmid)), map[string]any{"vmid": vmid, "node": node, "hostname": "ct" + vmid.String()}
	}
	b, _ := json.Marshal(doc)
	if _, err := h.st.Put(context.Background(), key, b, store.AnyRevision); err != nil {
		h.t.Fatal(err)
	}
}

// ---------------------------------------------------------------- jobs

func TestJobsCRUD(t *testing.T) {
	h := newHarness(t)
	job := api.BackupJob{ID: "nightly", Enabled: true, Schedule: "02:00", Storage: "bk", All: true, Retention: api.PruneSettings{KeepDaily: 7}}
	if code, body := h.do("POST", "/cluster/backup", job); code != 200 {
		t.Fatalf("create: %d %s", code, body)
	}
	if code, _ := h.do("POST", "/cluster/backup", job); code != 409 {
		t.Fatalf("duplicate: %d", code)
	}
	for name, bad := range map[string]api.BackupJob{
		"schedule": {ID: "x", Schedule: "someday", Storage: "bk", All: true},
		"storage":  {ID: "x", Schedule: "daily", Storage: "img", All: true},
		"select":   {ID: "x", Schedule: "daily", Storage: "bk"},
		"mode":     {ID: "x", Schedule: "daily", Storage: "bk", All: true, Mode: "fast"},
		"id":       {ID: "1x", Schedule: "daily", Storage: "bk", All: true},
	} {
		if code, body := h.do("POST", "/cluster/backup", bad); code != 422 {
			t.Errorf("%s: %d %s", name, code, body)
		}
	}
	code, body := h.do("GET", "/cluster/backup/nightly", nil)
	var got api.BackupJob
	if code != 200 || json.Unmarshal(body, &got) != nil || got.Mode != "snapshot" || got.Compress != "zstd" || got.NextRun == nil {
		t.Fatalf("get: %d %s", code, body)
	}
	if want := time.Date(2026, 11, 27, 2, 0, 0, 0, time.Local); !got.NextRun.Equal(want) {
		t.Fatalf("next run %s, want %s", got.NextRun, want)
	}
	// Partial update; vmids replace all.
	if code, body := h.do("PUT", "/cluster/backup/nightly", map[string]any{"vmids": []int{100}}); code != 200 || !strings.Contains(string(body), `"changed":true`) {
		t.Fatalf("update: %d %s", code, body)
	}
	_, body = h.do("GET", "/cluster/backup/nightly", nil)
	got = api.BackupJob{}
	_ = json.Unmarshal(body, &got)
	if got.All || len(got.VMIDs) != 1 || got.Retention.KeepDaily != 7 || got.Schedule != "02:00" {
		t.Fatalf("after update: %+v", got)
	}
	if code, body := h.do("PUT", "/cluster/backup/nightly", map[string]any{"vmids": []int{100}}); code != 200 || !strings.Contains(string(body), `"changed":false`) {
		t.Fatalf("noop update: %d %s", code, body)
	}
	// Stored without the read-only state.
	e, _ := h.st.Get(context.Background(), store.KeyBackupJob("nightly"))
	if strings.Contains(string(e.Value), "next_run") {
		t.Fatalf("state stored with the job: %s", e.Value)
	}
	if code, _ := h.do("DELETE", "/cluster/backup/nightly", nil); code != 204 && code != 200 {
		t.Fatalf("delete: %d", code)
	}
	if code, _ := h.do("GET", "/cluster/backup/nightly", nil); code != 404 {
		t.Fatalf("after delete: %d", code)
	}
}

func TestJobReconciler(t *testing.T) {
	h := newHarness(t)
	r := &jobReconciler{m: h.m}
	ctx := context.Background()
	desired := []json.RawMessage{json.RawMessage(`{"id":"j1","enabled":true,"schedule":"daily","storage":"bk","all":true}`)}
	ch, err := r.Plan(ctx, desired, "ansible", true)
	if err != nil || len(ch) != 1 || ch[0].Action != apply.ActionCreate {
		t.Fatalf("plan: %+v %v", ch, err)
	}
	if err := r.Apply(ctx, ch, desired, "ansible", t.Logf); err != nil {
		t.Fatal(err)
	}
	if ch, _ := r.Plan(ctx, desired, "ansible", true); len(ch) != 1 || ch[0].Action != apply.ActionNoop {
		t.Fatalf("second plan: %+v", ch)
	}
	desired2 := []json.RawMessage{json.RawMessage(`{"id":"j1","schedule":"weekly"}`)}
	ch, _ = r.Plan(ctx, desired2, "ansible", true)
	if len(ch) != 1 || ch[0].Action != apply.ActionUpdate || ch[0].Fields["schedule"] == "" {
		t.Fatalf("update plan: %+v", ch)
	}
	if ch, _ := r.Plan(ctx, nil, "ansible", true); len(ch) != 1 || ch[0].Action != apply.ActionDelete {
		t.Fatalf("prune plan: %+v", ch)
	}
	if ch, _ := r.Plan(ctx, nil, "other", true); len(ch) != 0 {
		t.Fatalf("prune must only touch the owner's jobs: %+v", ch)
	}
}

// ---------------------------------------------------------------- scheduler

func (h *harness) vzdumpTasks() []api.Task {
	ts, _, _ := h.tm.List(context.Background(), tasks.ListFilter{Type: "vzdump"})
	return ts
}

func TestSchedulerFakeClock(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.guest(api.GuestQEMU, 100, "n1")
	h.guest(api.GuestQEMU, 101, "n2") // another node's guest is never selected
	h.m.sched = newScheduler(h.m)     // started at the fake now (10:00)
	job := api.BackupJob{ID: "hourly", Enabled: true, Schedule: "*:30", Storage: "bk", All: true}
	if code, body := h.do("POST", "/cluster/backup", job); code != 200 {
		t.Fatalf("%d %s", code, body)
	}
	h.m.sched.tick(ctx, h.now) // first sight at 10:00
	if n := len(h.vzdumpTasks()); n != 0 {
		t.Fatalf("ran before it was due: %d", n)
	}
	h.setNow(time.Date(2026, 11, 26, 10, 29, 59, 0, time.Local))
	if wake := h.m.sched.tick(ctx, h.now); !wake.Equal(time.Date(2026, 11, 26, 10, 30, 0, 0, time.Local)) {
		t.Fatalf("wake %s", wake)
	}
	h.setNow(time.Date(2026, 11, 26, 10, 30, 1, 0, time.Local))
	h.m.sched.tick(ctx, h.now)
	ts := h.vzdumpTasks()
	if len(ts) != 1 {
		t.Fatalf("want one run at 10:30, got %d", len(ts))
	}
	h.m.sched.tick(ctx, h.now) // same minute: no second run
	if len(h.vzdumpTasks()) != 1 {
		t.Fatal("ran twice")
	}
	// The run selected only the local guest (task id = vmid).
	if ts[0].ID != "100" {
		t.Fatalf("task id %q", ts[0].ID)
	}
	if _, err := h.tm.Wait(ctx, ts[0].UPID); err != nil {
		t.Fatal(err)
	}
	// State: last run recorded; the worker failed (no VM driver) and says so.
	var st api.BackupJobState
	for i := 0; i < 50; i++ {
		st, _ = h.m.jobState(ctx, "hourly")
		if st.LastStatus != "running" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !st.LastRun.Equal(time.Date(2026, 11, 26, 10, 30, 1, 0, time.Local)) || st.LastStatus == "OK" || st.LastStatus == "" {
		t.Fatalf("state %+v", st)
	}
	// Daemon down from 11:00 to 13:10: without repeat_missed nothing runs
	// at the restart; with it, one catch-up run.
	h.setNow(time.Date(2026, 11, 26, 13, 10, 0, 0, time.Local))
	h.m.sched = newScheduler(h.m)
	h.m.sched.tick(ctx, h.now)
	if len(h.vzdumpTasks()) != 1 {
		t.Fatal("missed run repeated without repeat_missed")
	}
	if code, body := h.do("PUT", "/cluster/backup/hourly", map[string]any{"repeat_missed": true}); code != 200 {
		t.Fatalf("%d %s", code, body)
	}
	h.m.sched = newScheduler(h.m)
	h.m.sched.tick(ctx, h.now)
	if n := len(h.vzdumpTasks()); n != 2 {
		t.Fatalf("repeat_missed: want a catch-up run, have %d runs", n)
	}
	// Disabled jobs never run.
	_, _ = h.do("PUT", "/cluster/backup/hourly", map[string]any{"enabled": false})
	h.setNow(time.Date(2026, 11, 26, 15, 0, 0, 0, time.Local))
	h.m.sched.tick(ctx, h.now)
	if n := len(h.vzdumpTasks()); n != 2 {
		t.Fatalf("disabled job ran (%d runs)", n)
	}
}

// ---------------------------------------------------------------- prune

func TestPruneEndpoint(t *testing.T) {
	h := newHarness(t)
	dump := filepath.Join(h.stor.root, "dump")
	_ = os.MkdirAll(dump, 0o755)
	for _, ts := range []string{"2026_11_20-02_00_00", "2026_11_21-02_00_00", "2026_11_22-02_00_00"} {
		_ = os.WriteFile(filepath.Join(dump, "vzdump-qemu-100-"+ts+".tar.zst"), nil, 0o600)
	}
	_ = os.WriteFile(filepath.Join(dump, "unrelated.tar.zst"), nil, 0o600)
	h.stor.prot["bk:backup/vzdump-qemu-100-2026_11_20-02_00_00.tar.zst"] = true
	code, body := h.do("POST", "/nodes/n1/storage/bk/prunebackups", map[string]any{"keep_last": 1, "dry_run": true})
	if code != 200 {
		t.Fatalf("%d %s", code, body)
	}
	var marks []struct{ VolID, Mark string }
	_ = json.Unmarshal(body, &marks)
	got := map[string]string{}
	for _, m := range marks {
		got[m.VolID[len("bk:backup/vzdump-qemu-100-"):][:10]] = m.Mark
	}
	if got["2026_11_22"] != "keep" || got["2026_11_21"] != "remove" || got["2026_11_20"] != "protected" || len(got) != 3 {
		t.Fatalf("marks %v", got)
	}
	code, body = h.do("POST", "/nodes/n1/storage/bk/prunebackups", map[string]any{"keep_last": 1})
	var ref api.TaskRef
	if code != 202 || json.Unmarshal(body, &ref) != nil {
		t.Fatalf("%d %s", code, body)
	}
	if tk, _ := h.tm.Wait(context.Background(), ref.UPID); tk.Status != api.TaskOK {
		t.Fatalf("prune task %+v", tk)
	}
	left, _ := os.ReadDir(dump)
	if len(left) != 3 { // keep, protected, unrelated
		t.Fatalf("left %v", left)
	}
}

// ---------------------------------------------------------------- vzdump/restore validation

func TestVzdumpAndRestoreValidation(t *testing.T) {
	h := newHarness(t)
	h.guest(api.GuestQEMU, 100, "n1")
	h.guest(api.GuestQEMU, 102, "n2")
	cases := []struct {
		body api.BackupRequest
		code int
	}{
		{api.BackupRequest{Storage: "bk"}, 422},
		{api.BackupRequest{VMIDs: []api.VMID{100}, Storage: "img"}, 422},
		{api.BackupRequest{VMIDs: []api.VMID{100}, Storage: "nope"}, 404},
		{api.BackupRequest{VMIDs: []api.VMID{100}, Storage: "bk", Mode: "warp"}, 422},
		{api.BackupRequest{VMIDs: []api.VMID{100}, Storage: "bk", Compress: "xz"}, 422},
		{api.BackupRequest{VMIDs: []api.VMID{999}, Storage: "bk"}, 404},
		{api.BackupRequest{VMIDs: []api.VMID{102}, Storage: "bk"}, 400},
		{api.BackupRequest{VMIDs: []api.VMID{100, 100}, Storage: "bk"}, 422},
	}
	for i, c := range cases {
		if code, body := h.do("POST", "/nodes/n1/vzdump", c.body); code != c.code {
			t.Errorf("case %d: %d %s (want %d)", i, code, body, c.code)
		}
	}
	if code, body := h.do("POST", "/nodes/n1/restore", api.RestoreRequest{Archive: "bk:backup/vzdump-qemu-100-2026_11_20-02_00_00.tar.zst", VMID: 120}); code != 404 {
		t.Errorf("missing archive: %d %s", code, body)
	}
	if code, body := h.do("POST", "/nodes/n1/restore", api.RestoreRequest{Archive: "garbage", VMID: 120}); code != 422 {
		t.Errorf("bad volid: %d %s", code, body)
	}
}

// TestArchiveRoundTrip writes an archive with the real tar/zstd and reads
// the manifest and members back.
func TestArchiveRoundTrip(t *testing.T) {
	for _, tool := range []string{"tar", "zstd", "gzip"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s missing", tool)
		}
	}
	for _, comp := range []string{"zstd", "gzip", "none"} {
		stage, out := t.TempDir(), t.TempDir()
		_ = os.MkdirAll(filepath.Join(stage, "disks"), 0o711)
		_ = os.WriteFile(filepath.Join(stage, "disks", "virtio0.qcow2"), []byte("disk-data"), 0o600)
		cfg := &api.VMConfig{VMID: 100, Name: "x"}
		man := &api.BackupManifest{Version: 1, Type: api.GuestQEMU, VMID: 100, VM: cfg, Files: []api.BackupFile{{Slot: "virtio0", Name: "disks/virtio0.qcow2", Format: "qcow2"}}}
		if err := writeManifest(stage, man); err != nil {
			t.Fatal(err)
		}
		dst := filepath.Join(out, ArchiveName(api.GuestQEMU, 100, time.Now(), comp))
		size, err := writeArchive(context.Background(), stage, []string{"disks"}, dst, comp)
		if err != nil || size == 0 {
			t.Fatalf("%s: write: %v", comp, err)
		}
		got, err := ReadManifest(context.Background(), dst)
		if err != nil || got.VM == nil || got.VM.Name != "x" || len(got.Files) != 1 {
			t.Fatalf("%s: manifest %+v %v", comp, got, err)
		}
		x := t.TempDir()
		if err := extractArchive(context.Background(), dst, x); err != nil {
			t.Fatalf("%s: extract: %v", comp, err)
		}
		if b, _ := os.ReadFile(filepath.Join(x, "disks", "virtio0.qcow2")); string(b) != "disk-data" {
			t.Fatalf("%s: member %q", comp, b)
		}
		if ents, _ := os.ReadDir(out); len(ents) != 1 {
			t.Fatalf("%s: temporary files left: %v", comp, ents)
		}
	}
}

// ---------------------------------------------------------------- notifications

func TestNotifications(t *testing.T) {
	h := newHarness(t)
	var mu sync.Mutex
	var got []map[string]any
	var hdr []string
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b map[string]any
		_ = json.NewDecoder(r.Body).Decode(&b)
		mu.Lock()
		got = append(got, b)
		hdr = append(hdr, r.URL.Path+" "+r.Header.Get("X-Gotify-Key"))
		mu.Unlock()
		if strings.Contains(r.URL.Path, "fail") {
			w.WriteHeader(500)
		}
	}))
	defer hook.Close()

	if code, body := h.do("PUT", "/cluster/notifications", api.NotificationTarget{Type: "webhook", WebhookURL: "ftp://x"}); code != 422 {
		t.Fatalf("bad url: %d %s", code, body)
	}
	if code, body := h.do("PUT", "/cluster/notifications", api.NotificationTarget{Type: "webhook", WebhookURL: hook.URL + "/h", On: []string{"bogus"}}); code != 422 {
		t.Fatalf("bad matcher: %d %s", code, body)
	}
	if code, body := h.do("PUT", "/cluster/notifications", api.NotificationTarget{Type: "webhook", WebhookURL: hook.URL + "/h", On: []string{"backup-failed"}}); code != 200 {
		t.Fatalf("set: %d %s", code, body)
	}
	if code, body := h.do("POST", "/cluster/notifications/test", nil); code != 200 || !strings.Contains(string(body), `"sent":true`) {
		t.Fatalf("test: %d %s", code, body)
	}
	// Matcher: backup-ok is not in "on"; backup-failed is.
	ctx := context.Background()
	for _, st := range []string{"OK", "boom"} {
		b, _ := json.Marshal(api.Task{UPID: "UPID:n1:1:1:vzdump:100:root@pam:", Node: "n1", Type: "vzdump", ID: "100", ExitStatus: st})
		if ev, ok := h.m.ntf.fromEvent(api.Event{Type: "task.end", Node: "n1", Data: b}); ok {
			h.m.ntf.notify(ctx, ev)
		}
	}
	mu.Lock()
	if len(got) != 2 || got[0]["event"] != "test" || got[1]["event"] != "backup-failed" || !strings.Contains(got[1]["message"].(string), "boom") {
		t.Fatalf("webhook calls %v", got)
	}
	mu.Unlock()
	// Gotify: token is write-only and kept on "**********".
	if code, body := h.do("PUT", "/cluster/notifications", api.NotificationTarget{Type: "gotify", GotifyURL: hook.URL + "/g", GotifyToken: "s3cret", On: []string{"updates"}}); code != 200 {
		t.Fatalf("gotify: %d %s", code, body)
	}
	_, body := h.do("GET", "/cluster/notifications", nil)
	if strings.Contains(string(body), "s3cret") || !strings.Contains(string(body), secretMask) {
		t.Fatalf("token leaked: %s", body)
	}
	if code, _ := h.do("PUT", "/cluster/notifications", api.NotificationTarget{Type: "gotify", GotifyURL: hook.URL + "/g", GotifyToken: secretMask, On: []string{"updates", "cluster"}}); code != 200 {
		t.Fatal("update with mask")
	}
	upd, _ := json.Marshal(map[string]any{"count": 3, "new": 1, "affects": []string{"qemu"}})
	if ev, ok := h.m.ntf.fromEvent(api.Event{Type: "node.updates", Node: "n1", Data: upd}); !ok || ev.Severity != "warning" {
		t.Fatalf("updates event %+v", ev)
	} else {
		h.m.ntf.notify(ctx, ev)
	}
	stale, _ := json.Marshal(map[string]any{"count": 3, "new": 0})
	if _, ok := h.m.ntf.fromEvent(api.Event{Type: "node.updates", Node: "n1", Data: stale}); ok {
		t.Fatal("no notification for an unchanged update list")
	}
	mu.Lock()
	if len(hdr) != 3 || hdr[2] != "/g/message s3cret" {
		t.Fatalf("gotify call %v", hdr)
	}
	mu.Unlock()
	// A failing target reports the error in the test result.
	if code, body := h.do("POST", "/cluster/notifications/test", api.NotificationTarget{Type: "webhook", WebhookURL: hook.URL + "/fail"}); code != 200 || !strings.Contains(string(body), `"sent":false`) {
		t.Fatalf("failing test: %d %s", code, body)
	}
	// sendmail without an MTA fails clearly.
	h.m.ntf.sendmail = []string{"/nonexistent/sendmail"}
	if err := h.m.ntf.send(ctx, api.NotificationTarget{Type: "sendmail", MailTo: "a@b"}, api.Notification{Event: "test"}); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("sendmail: %v", err)
	}
}
