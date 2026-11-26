// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package storage_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"archmox.dev/archmox/internal/access"
	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/apply"
	"archmox.dev/archmox/internal/auth"
	"archmox.dev/archmox/internal/config"
	"archmox.dev/archmox/internal/server"
	"archmox.dev/archmox/internal/storage"
	"archmox.dev/archmox/internal/store"
	"archmox.dev/archmox/internal/tasks"
)

type env struct {
	t   *testing.T
	srv *server.Server
	tm  *tasks.LocalManager
	st  store.Store
	mod *storage.Module
	reg *apply.Registry
	dir string
}

func setup(t *testing.T) *env {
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
	mod := storage.NewModule()
	reg := apply.NewRegistry()
	srv := server.New(&server.Deps{Config: cfg, Node: "n1", Store: st, Tasks: tm, RBAC: acc, Apply: reg,
		Log: slog.New(slog.DiscardHandler)}, acc, mod)
	if err := srv.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	return &env{t: t, srv: srv, tm: tm, st: st, mod: mod, reg: reg, dir: t.TempDir()}
}

// do sends body (JSON-encoded unless it is an io.Reader) as root.
func (e *env) do(method, path string, body any, ctype string, out any) int {
	e.t.Helper()
	var rd io.Reader
	switch b := body.(type) {
	case nil:
	case io.Reader:
		rd = b
	case string:
		rd = strings.NewReader(b)
		ctype = "application/json"
	default:
		j, _ := json.Marshal(b)
		rd = bytes.NewReader(j)
		ctype = "application/json"
	}
	req := httptest.NewRequest(method, "/api/v1"+path, rd)
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	req = req.WithContext(server.WithConnInfo(req.Context(), auth.ConnInfo{PeerUID: 0}))
	rec := httptest.NewRecorder()
	e.srv.Handler().ServeHTTP(rec, req)
	if out != nil && rec.Code < 300 {
		if err := json.Unmarshal(rec.Body.Bytes(), out); err != nil {
			e.t.Fatalf("%s %s: %v: %s", method, path, err, rec.Body)
		}
	}
	if rec.Code >= 400 {
		e.t.Logf("%s %s -> %d %s", method, path, rec.Code, strings.TrimSpace(rec.Body.String()))
	}
	return rec.Code
}

// task runs an endpoint returning a task and waits for it.
func (e *env) task(method, path string, body any, ctype string) api.Task {
	e.t.Helper()
	var ref api.TaskRef
	if c := e.do(method, path, body, ctype, &ref); c != http.StatusAccepted {
		e.t.Fatalf("%s %s: status %d", method, path, c)
	}
	tk, err := e.tm.Wait(context.Background(), ref.UPID)
	if err != nil {
		e.t.Fatal(err)
	}
	return tk
}

func (e *env) createDir(id string) string {
	e.t.Helper()
	p := filepath.Join(e.dir, id)
	body := map[string]any{"storage": id, "type": "dir", "path": p, "nocow": false,
		"content": []string{"images", "rootdir", "iso", "vztmpl", "snippets", "import"}}
	if c := e.do("POST", "/storage", body, "", nil); c != 200 {
		e.t.Fatalf("create storage %s: %d", id, c)
	}
	return p
}

func TestStorageDefinitionsAPI(t *testing.T) {
	e := setup(t)
	path := e.createDir("st1")
	if c := e.do("POST", "/storage", map[string]any{"storage": "st1", "type": "dir", "path": path, "content": []string{"iso"}}, "", nil); c != 409 {
		t.Fatalf("duplicate create: %d", c)
	}
	if c := e.do("POST", "/storage", map[string]any{"storage": "bad", "type": "dir", "path": "rel", "content": []string{"iso"}}, "", nil); c != 422 {
		t.Fatalf("invalid create: %d", c)
	}
	if c := e.do("POST", "/storage", map[string]any{"storage": "x", "type": "nope", "content": []string{"iso"}}, "", nil); c != 422 {
		t.Fatalf("unknown type: %d", c)
	}
	var list []api.StorageConfig
	if c := e.do("GET", "/storage", nil, "", &list); c != 200 || len(list) != 1 || list[0].ID != "st1" || list[0].Digest == "" {
		t.Fatalf("list: %d %+v", c, list)
	}
	var upd storage.UpdateResult
	if c := e.do("PUT", "/storage/st1", map[string]any{"digest": "ffff", "content": []string{"iso"}}, "", nil); c != 409 {
		t.Fatalf("digest mismatch: %d", c)
	}
	if c := e.do("PUT", "/storage/st1", map[string]any{"digest": list[0].Digest, "content": []string{"images", "iso"}, "format": "raw"}, "", &upd); c != 200 || !upd.Changed {
		t.Fatalf("update: %d %+v", c, upd)
	}
	if c := e.do("PUT", "/storage/st1", map[string]any{"content": []string{"images", "iso"}}, "", &upd); c != 200 || upd.Changed {
		t.Fatalf("unchanged update: %d %+v", c, upd)
	}
	if c := e.do("PUT", "/storage/st1", map[string]any{"delete": []string{"format"}}, "", &upd); c != 200 || !upd.Changed {
		t.Fatalf("delete field: %d %+v", c, upd)
	}
	if c := e.do("PUT", "/storage/st1", map[string]any{"type": "nfs"}, "", nil); c != 400 {
		t.Fatalf("type change: %d", c)
	}
	if c := e.do("PUT", "/storage/st1", map[string]any{"bogus": 1}, "", nil); c != 400 {
		t.Fatalf("unknown field: %d", c)
	}
	var got api.StorageConfig
	if c := e.do("GET", "/storage/st1", nil, "", &got); c != 200 || got.Format != "" || len(got.Content) != 2 {
		t.Fatalf("get: %d %+v", c, got)
	}
	var sts []api.StorageStatus
	if c := e.do("GET", "/nodes/n1/storage?content=images", nil, "", &sts); c != 200 || len(sts) != 1 || !sts[0].Active || sts[0].Total == 0 {
		t.Fatalf("node status: %d %+v", c, sts)
	}
	if c := e.do("GET", "/nodes/n1/storage?content=backup", nil, "", &sts); c != 200 || len(sts) != 0 {
		t.Fatalf("content filter: %d %+v", c, sts)
	}

	// A guest referencing the storage blocks removal of the definition.
	guest := `{"vmid":9001,"disks":{"virtio0":{"volume":"st1:9001/vm-9001-disk-0.qcow2"}}}`
	if _, err := e.st.Put(context.Background(), store.KeyVM(9001), []byte(guest), store.MustNotExist); err != nil {
		t.Fatal(err)
	}
	if c := e.do("DELETE", "/storage/st1", nil, "", nil); c != 409 {
		t.Fatalf("delete referenced storage: %d", c)
	}
	e.st.Delete(context.Background(), store.KeyVM(9001), store.AnyRevision)
	if c := e.do("DELETE", "/storage/st1", nil, "", nil); c != 204 {
		t.Fatalf("delete: %d", c)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("data removed with definition: %v", err)
	}
}

func TestVolumeAPI(t *testing.T) {
	needQemuImg(t)
	e := setup(t)
	e.createDir("st1")
	var res map[string]string
	if c := e.do("POST", "/nodes/n1/storage/st1/content", map[string]any{"vmid": 9001, "size": "16M"}, "", &res); c != 200 || res["volid"] != "st1:9001/vm-9001-disk-0.qcow2" {
		t.Fatalf("alloc: %d %v", c, res)
	}
	volid := res["volid"]
	if c := e.do("POST", "/nodes/n1/storage/st1/content", map[string]any{"vmid": 9001, "size": 1048576, "format": "raw"}, "", &res); c != 200 || res["volid"] != "st1:9001/vm-9001-disk-1.raw" {
		t.Fatalf("alloc numeric size: %d %v", c, res)
	}
	var vols []api.Volume
	if c := e.do("GET", "/nodes/n1/storage/st1/content?content=images&vmid=9001", nil, "", &vols); c != 200 || len(vols) != 2 || vols[0].Size != 16<<20 {
		t.Fatalf("content: %d %+v", c, vols)
	}
	var vol api.Volume
	if c := e.do("GET", "/nodes/n1/storage/st1/content/"+url.PathEscape(volid), nil, "", &vol); c != 200 || vol.VolID != volid {
		t.Fatalf("get volume by volid: %d %+v", c, vol)
	}
	if c := e.do("GET", "/nodes/n1/storage/st1/content/"+url.PathEscape("9001/vm-9001-disk-1.raw"), nil, "", &vol); c != 200 || vol.Format != "raw" {
		t.Fatalf("get volume by volname: %d %+v", c, vol)
	}
	if c := e.do("GET", "/nodes/n1/storage/st1/content/"+url.PathEscape("other:9001/vm-9001-disk-1.raw"), nil, "", nil); c != 400 {
		t.Fatalf("foreign storage volid: %d", c)
	}
	var upd storage.UpdateResult
	if c := e.do("PUT", "/nodes/n1/storage/st1/content/"+url.PathEscape(volid), map[string]any{"notes": "hello"}, "", &upd); c != 200 || !upd.Changed {
		t.Fatalf("volume notes: %d %+v", c, upd)
	}
	// referenced by a guest -> 409
	guest := `{"vmid":9001,"disks":{"virtio0":{"volume":"` + volid + `"}}}`
	e.st.Put(context.Background(), store.KeyVM(9001), []byte(guest), store.MustNotExist)
	if c := e.do("DELETE", "/nodes/n1/storage/st1/content/"+url.PathEscape(volid), nil, "", nil); c != 409 {
		t.Fatalf("delete referenced volume: %d", c)
	}
	e.st.Delete(context.Background(), store.KeyVM(9001), store.AnyRevision)
	if tk := e.task("DELETE", "/nodes/n1/storage/st1/content/"+url.PathEscape(volid), nil, ""); tk.Status != api.TaskOK {
		t.Fatalf("delete task: %+v", tk)
	}
	if c := e.do("GET", "/nodes/n1/storage/st1/content/"+url.PathEscape(volid), nil, "", nil); c != 404 {
		t.Fatalf("volume still there: %d", c)
	}
	if c := e.do("POST", "/nodes/n1/storage/st1/content", map[string]any{"vmid": 1, "size": "1M"}, "", nil); c != 422 {
		t.Fatalf("bad vmid: %d", c)
	}
}

func needQemuImg(t *testing.T) {
	if _, err := os.Stat("/usr/bin/qemu-img"); err != nil {
		t.Skip("qemu-img not installed")
	}
}

func multipartBody(t *testing.T, fields map[string]string, file string, data []byte) (io.Reader, string) {
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	for k, v := range fields {
		w.WriteField(k, v)
	}
	fw, err := w.CreateFormFile("filename", file)
	if err != nil {
		t.Fatal(err)
	}
	fw.Write(data)
	w.Close()
	return &buf, w.FormDataContentType()
}

func leftovers(t *testing.T, dir string) []string {
	m, _ := filepath.Glob(filepath.Join(dir, ".archmox-upload-*"))
	return m
}

func TestUpload(t *testing.T) {
	e := setup(t)
	base := e.createDir("st1")
	data := make([]byte, 10<<20)
	rand.Read(data)
	sum := sha256.Sum256(data)
	good := hex.EncodeToString(sum[:])

	body, ct := multipartBody(t, map[string]string{"content": "iso", "checksum": good, "checksum_algorithm": "sha256"}, "test.iso", data)
	if tk := e.task("POST", "/nodes/n1/storage/st1/upload", body, ct); tk.Status != api.TaskOK {
		t.Fatalf("upload: %+v", tk)
	}
	got, err := os.ReadFile(filepath.Join(base, "template/iso/test.iso"))
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("uploaded file differs: %v", err)
	}
	// same name again -> conflict, nothing left behind
	body, ct = multipartBody(t, map[string]string{"content": "iso"}, "test.iso", data)
	if c := e.do("POST", "/nodes/n1/storage/st1/upload", body, ct, nil); c != 409 {
		t.Fatalf("duplicate upload: %d", c)
	}
	// wrong checksum -> task error, no file
	body, ct = multipartBody(t, map[string]string{"content": "iso", "checksum": strings.Repeat("0", 64)}, "bad.iso", data)
	if tk := e.task("POST", "/nodes/n1/storage/st1/upload", body, ct); tk.Status != api.TaskError || !strings.Contains(tk.ExitStatus, "checksum mismatch") {
		t.Fatalf("bad checksum: %+v", tk)
	}
	if _, err := os.Stat(filepath.Join(base, "template/iso/bad.iso")); !os.IsNotExist(err) {
		t.Fatalf("bad upload left a file: %v", err)
	}
	// content after the file part, wrong extension
	body, ct = multipartBody(t, map[string]string{"content": "vztmpl"}, "x.iso", data[:10])
	if c := e.do("POST", "/nodes/n1/storage/st1/upload", body, ct, nil); c != 400 {
		t.Fatalf("bad extension: %d", c)
	}
	if l := leftovers(t, base); len(l) != 0 {
		t.Fatalf("temp files left: %v", l)
	}
	var vols []api.Volume
	if c := e.do("GET", "/nodes/n1/storage/st1/content?content=iso", nil, "", &vols); c != 200 || len(vols) != 1 || vols[0].VolID != "st1:iso/test.iso" || vols[0].Size != 10<<20 {
		t.Fatalf("iso listing: %+v", vols)
	}
}

func TestDownloadURL(t *testing.T) {
	e := setup(t)
	base := e.createDir("st1")
	payload := []byte("not really a tarball")
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/t.tar.zst" {
			http.NotFound(w, r)
			return
		}
		w.Write(payload)
	}))
	defer hs.Close()
	sum := sha256.Sum256(payload)
	req := map[string]any{"url": hs.URL + "/t.tar.zst", "filename": "t.tar.zst", "content": "vztmpl", "checksum": hex.EncodeToString(sum[:])}
	if tk := e.task("POST", "/nodes/n1/storage/st1/download-url", req, ""); tk.Status != api.TaskOK {
		t.Fatalf("download: %+v", tk)
	}
	if b, _ := os.ReadFile(filepath.Join(base, "template/cache/t.tar.zst")); !bytes.Equal(b, payload) {
		t.Fatal("downloaded content differs")
	}
	req = map[string]any{"url": hs.URL + "/missing", "filename": "m.tar.zst", "content": "vztmpl"}
	if tk := e.task("POST", "/nodes/n1/storage/st1/download-url", req, ""); tk.Status != api.TaskError {
		t.Fatalf("404 download: %+v", tk)
	}
	if _, err := os.Stat(filepath.Join(base, "template/cache/m.tar.zst")); !os.IsNotExist(err) {
		t.Fatal("failed download left a file")
	}
	if c := e.do("POST", "/nodes/n1/storage/st1/download-url", map[string]any{"url": "file:///etc/passwd", "filename": "p.iso", "content": "iso"}, "", nil); c != 422 {
		t.Fatalf("file URL: %d", c)
	}
	if l := leftovers(t, base); len(l) != 0 {
		t.Fatalf("temp files left: %v", l)
	}
}

// A "local" storage seeded before "import" was a default gets it appended
// once; a content list the admin changed is left alone.
func TestSeedDefaultsMigratesLocalContent(t *testing.T) {
	legacy := []api.ContentType{api.ContentImages, api.ContentRootdir, api.ContentISO, api.ContentVZTmpl, api.ContentBackup, api.ContentSnippets}
	for _, tc := range []struct {
		name    string
		content []api.ContentType
		want    []api.ContentType
	}{
		{"old default", legacy, storage.DefaultContent()},
		{"admin trimmed", []api.ContentType{api.ContentImages, api.ContentISO}, []api.ContentType{api.ContentImages, api.ContentISO}},
		{"admin reordered", []api.ContentType{api.ContentRootdir, api.ContentImages, api.ContentISO, api.ContentVZTmpl, api.ContentBackup, api.ContentSnippets}, []api.ContentType{api.ContentRootdir, api.ContentImages, api.ContentISO, api.ContentVZTmpl, api.ContentBackup, api.ContentSnippets}},
		{"already migrated", storage.DefaultContent(), storage.DefaultContent()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := setup(t)
			ctx := context.Background()
			b, _ := json.Marshal(api.StorageConfig{ID: "local", Type: api.StorageDir, Path: "/var/lib/archmox/storage/local", Content: tc.content})
			if _, err := e.st.Put(ctx, store.KeyStorage("local"), b, store.MustNotExist); err != nil {
				t.Fatal(err)
			}
			m := e.mod.Local()
			for i := 0; i < 2; i++ { // idempotent: the second start changes nothing
				if err := m.SeedDefaults(ctx, "/elsewhere"); err != nil {
					t.Fatal(err)
				}
				got, err := m.Get(ctx, "local")
				if err != nil || !slices.Equal(got.Content, tc.want) || got.Path != "/var/lib/archmox/storage/local" {
					t.Fatalf("start %d: %+v %v, want content %v", i+1, got, err, tc.want)
				}
			}
			if l, _ := m.List(ctx); len(l) != 1 {
				t.Fatalf("storages: %+v", l)
			}
		})
	}
	// A declared (apply-owned) "local" keeps what its owner declared.
	{
		e := setup(t)
		ctx := context.Background()
		b, _ := json.Marshal(api.StorageConfig{ID: "local", Type: api.StorageDir, Path: "/srv/l", Content: legacy, ManagedBy: "config"})
		if _, err := e.st.Put(ctx, store.KeyStorage("local"), b, store.MustNotExist); err != nil {
			t.Fatal(err)
		}
		if err := e.mod.Local().SeedDefaults(ctx, "/elsewhere"); err != nil {
			t.Fatal(err)
		}
		if got, _ := e.mod.Local().Get(ctx, "local"); !slices.Equal(got.Content, legacy) {
			t.Fatalf("config-owned local migrated: %+v", got.Content)
		}
	}
	// Only "local" is migrated; another storage with the old list is not.
	e := setup(t)
	ctx := context.Background()
	b, _ := json.Marshal(api.StorageConfig{ID: "data", Type: api.StorageDir, Path: "/srv/data", Content: legacy})
	if _, err := e.st.Put(ctx, store.KeyStorage("data"), b, store.MustNotExist); err != nil {
		t.Fatal(err)
	}
	m := e.mod.Local()
	if err := m.SeedDefaults(ctx, "/elsewhere"); err != nil {
		t.Fatal(err)
	}
	if got, _ := m.Get(ctx, "data"); !slices.Equal(got.Content, legacy) {
		t.Fatalf("data migrated: %+v", got.Content)
	}
	if _, err := m.Get(ctx, "local"); !api.IsCode(err, api.CodeNotFound) {
		t.Fatalf("local created next to an existing storage: %v", err)
	}
}

func TestManagerEnsureFindByPathSeed(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	m := e.mod.Local()
	if err := m.SeedDefaults(ctx, "/var/lib/archmox-x/storage/local"); err != nil {
		t.Fatal(err)
	}
	local, err := m.Get(ctx, "local")
	if err != nil || local.Type != api.StorageDir || !slices.Equal(local.Content, storage.DefaultContent()) || !slices.Contains(local.Content, api.ContentImport) {
		t.Fatalf("seeded local: %+v %v", local, err)
	}
	m.SeedDefaults(ctx, "/elsewhere") // second start: no change
	if l, _ := m.List(ctx); len(l) != 1 || l[0].Path != "/var/lib/archmox-x/storage/local" {
		t.Fatalf("reseeded: %+v", l)
	}
	f := false
	lv := api.StorageConfig{ID: "libvirt-images", Type: api.StorageDir, Path: "/var/lib/libvirt/images", NoCoW: &f,
		Content: []api.ContentType{api.ContentImages, api.ContentISO}}
	if err := m.Ensure(ctx, lv); err != nil {
		t.Fatal(err)
	}
	before, _ := m.Get(ctx, "libvirt-images")
	if err := m.Ensure(ctx, lv); err != nil {
		t.Fatal(err)
	}
	if after, _ := m.Get(ctx, "libvirt-images"); after.Digest != before.Digest {
		t.Fatal("Ensure rewrote an unchanged definition")
	}
	volid, ok, err := m.FindByPath(ctx, "/var/lib/libvirt/images/ubuntu2204.qcow2")
	if err != nil || !ok || volid != "libvirt-images:ubuntu2204.qcow2" {
		t.Fatalf("FindByPath: %q %v %v", volid, ok, err)
	}
	if _, ok, _ := m.FindByPath(ctx, "/srv/other/disk.qcow2"); ok {
		t.Fatal("FindByPath matched a path outside all storages")
	}
	p, f2, err := m.Path(ctx, "path:/srv/other/disk.qcow2")
	if err != nil || p != "/srv/other/disk.qcow2" || f2 != "qcow2" {
		t.Fatalf("path volid: %s %s %v", p, f2, err)
	}
}

func TestApplyReconciler(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	rc, ok := e.reg.Get("storage")
	if !ok {
		t.Fatal("storage reconciler not registered")
	}
	p := filepath.Join(e.dir, "a")
	desired := []json.RawMessage{json.RawMessage(`{"storage":"a","type":"dir","path":"` + p + `","content":["iso"]}`)}
	ch, err := rc.Plan(ctx, desired, "config", false)
	if err != nil || len(ch) != 1 || ch[0].Action != "create" {
		t.Fatalf("plan create: %+v %v", ch, err)
	}
	if err := rc.Apply(ctx, ch, desired, "config", t.Logf); err != nil {
		t.Fatal(err)
	}
	if ch, _ = rc.Plan(ctx, desired, "config", false); len(ch) != 1 || ch[0].Action != "noop" {
		t.Fatalf("second plan: %+v", ch)
	}
	desired = []json.RawMessage{json.RawMessage(`{"storage":"a","content":["iso","snippets"]}`)}
	ch, err = rc.Plan(ctx, desired, "config", false)
	if err != nil || len(ch) != 1 || ch[0].Action != "update" || ch[0].Fields["content"] == "" {
		t.Fatalf("plan update: %+v %v", ch, err)
	}
	if err := rc.Apply(ctx, ch, desired, "config", t.Logf); err != nil {
		t.Fatal(err)
	}
	got, _ := e.mod.Local().Get(ctx, "a")
	if len(got.Content) != 2 || got.Path != p || got.ManagedBy != "config" {
		t.Fatalf("after update: %+v", got)
	}
	// prune: only definitions owned by the same owner are removed
	e.createDir("manual")
	ch, _ = rc.Plan(ctx, nil, "ansible", true)
	if len(ch) != 0 {
		t.Fatalf("prune by other owner: %+v", ch)
	}
	ch, _ = rc.Plan(ctx, nil, "config", true)
	if len(ch) != 1 || ch[0].ID != "a" || ch[0].Action != "delete" {
		t.Fatalf("prune plan: %+v", ch)
	}
	if err := rc.Apply(ctx, ch, nil, "config", t.Logf); err != nil {
		t.Fatal(err)
	}
	if _, err := e.mod.Local().Get(ctx, "a"); !api.IsCode(err, api.CodeNotFound) {
		t.Fatalf("pruned storage still present: %v", err)
	}
}
