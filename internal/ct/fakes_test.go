// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package ct

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/storage"
)

// fakeStorage is a directory-backed storage.Manager for tests (WP-storage
// provides the real one). Every storage ID maps to <base>/<id>. Layout:
//
//	vztmpl   <id>:vztmpl/<file>                  -> <base>/<id>/template/cache/<file>
//	subvol   <id>:<vmid>/subvol-<vmid>-disk-<n>   -> directory
//	raw      <id>:<vmid>/vm-<vmid>-disk-<n>.raw   -> sparse file
//
// Snapshots copy the volume (cp -a) to "<path>@<snap>".
type fakeStorage struct {
	Base     string
	Types    map[string]api.StorageType // default dir
	NoSnap   bool
	mu       sync.Mutex
	freed    []string
	snapshot []string
}

var _ storage.Manager = (*fakeStorage)(nil)

func (f *fakeStorage) Get(ctx context.Context, id string) (*api.StorageConfig, error) {
	t := api.StorageDir
	if x, ok := f.Types[id]; ok {
		t = x
	}
	return &api.StorageConfig{ID: id, Type: t, Path: filepath.Join(f.Base, id),
		Content: []api.ContentType{api.ContentRootdir, api.ContentImages, api.ContentVZTmpl}}, nil
}

func (f *fakeStorage) List(ctx context.Context) ([]api.StorageConfig, error) { return nil, nil }
func (f *fakeStorage) Ensure(ctx context.Context, cfg api.StorageConfig) error {
	return nil
}

func (f *fakeStorage) Path(ctx context.Context, volid string) (string, string, error) {
	v, err := api.ParseVolID(volid)
	if err != nil {
		return "", "", err
	}
	if v.Storage == api.PathStorage {
		return v.Name, "raw", nil
	}
	if rest, ok := strings.CutPrefix(v.Name, "vztmpl/"); ok {
		return filepath.Join(f.Base, v.Storage, "template", "cache", rest), "tar", nil
	}
	p := filepath.Join(f.Base, v.Storage, "private", v.Name)
	if strings.HasSuffix(v.Name, ".raw") {
		return p, "raw", nil
	}
	return p, "subvol", nil
}

func (f *fakeStorage) nextName(storageID string, vmid api.VMID, format string) string {
	for n := 0; ; n++ {
		name := fmt.Sprintf("%d/subvol-%d-disk-%d", vmid, vmid, n)
		if format == "raw" {
			name = fmt.Sprintf("%d/vm-%d-disk-%d.raw", vmid, vmid, n)
		}
		p, _, _ := f.Path(context.Background(), storageID+":"+name)
		if _, err := os.Stat(p); os.IsNotExist(err) {
			return name
		}
	}
}

func (f *fakeStorage) Alloc(ctx context.Context, st string, vmid api.VMID, name string, size int64, format string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if name == "" {
		name = f.nextName(st, vmid, format)
	}
	volid := st + ":" + name
	p, _, _ := f.Path(ctx, volid)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return "", err
	}
	if format == "raw" {
		fh, err := os.Create(p)
		if err != nil {
			return "", err
		}
		defer fh.Close()
		return volid, fh.Truncate(size)
	}
	return volid, os.Mkdir(p, 0o755)
}

func (f *fakeStorage) Free(ctx context.Context, volid string) error {
	p, _, err := f.Path(ctx, volid)
	if err != nil {
		return err
	}
	f.mu.Lock()
	f.freed = append(f.freed, volid)
	f.mu.Unlock()
	matches, _ := filepath.Glob(p + "@*")
	for _, m := range matches {
		_ = os.RemoveAll(m)
	}
	return os.RemoveAll(p)
}

func (f *fakeStorage) Resize(ctx context.Context, volid string, size int64) error {
	p, format, _ := f.Path(ctx, volid)
	if format == "raw" {
		return os.Truncate(p, size)
	}
	return nil
}

func (f *fakeStorage) Size(ctx context.Context, volid string) (int64, error) {
	p, format, _ := f.Path(ctx, volid)
	if format == "raw" {
		st, err := os.Stat(p)
		if err != nil {
			return 0, err
		}
		return st.Size(), nil
	}
	return 0, nil
}

func cpA(src, dst string) error {
	out, err := exec.Command("cp", "-a", "--reflink=auto", src, dst).CombinedOutput()
	if err != nil {
		return fmt.Errorf("cp: %v: %s", err, out)
	}
	return nil
}

func (f *fakeStorage) Snapshot(ctx context.Context, volid, snap string) error {
	p, _, _ := f.Path(ctx, volid)
	f.mu.Lock()
	f.snapshot = append(f.snapshot, volid+"@"+snap)
	f.mu.Unlock()
	return cpA(p, p+"@"+snap)
}

func (f *fakeStorage) SnapshotRollback(ctx context.Context, volid, snap string) error {
	p, _, _ := f.Path(ctx, volid)
	if _, err := os.Stat(p + "@" + snap); err != nil {
		return api.NotFound("snapshot %s", snap)
	}
	if err := os.RemoveAll(p); err != nil {
		return err
	}
	return cpA(p+"@"+snap, p)
}

func (f *fakeStorage) SnapshotDelete(ctx context.Context, volid, snap string) error {
	p, _, _ := f.Path(ctx, volid)
	return os.RemoveAll(p + "@" + snap)
}

func (f *fakeStorage) Clone(ctx context.Context, volid string, newVMID api.VMID, linked bool, target string) (string, error) {
	v, _ := api.ParseVolID(volid)
	src, format, _ := f.Path(ctx, volid)
	st := v.Storage
	if target != "" {
		st = target
	}
	f.mu.Lock()
	name := f.nextName(st, newVMID, format)
	f.mu.Unlock()
	nv := st + ":" + name
	dst, _, _ := f.Path(ctx, nv)
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return "", err
	}
	return nv, cpA(src, dst)
}

func (f *fakeStorage) Features(ctx context.Context, volid string) (storage.Features, error) {
	return storage.Features{Snapshot: !f.NoSnap, Clone: true, LinkedClone: true, Resize: true}, nil
}

func (f *fakeStorage) FindByPath(ctx context.Context, path string) (string, bool, error) {
	return "", false, nil
}
