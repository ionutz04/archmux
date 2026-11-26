// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package storage

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"archmox.dev/archmox/internal/api"
)

func needTool(t *testing.T, name string) {
	t.Helper()
	if !have(name) {
		t.Skipf("%s not installed", name)
	}
}

func dirCfg(t *testing.T, base string) *api.StorageConfig {
	f := false
	return &api.StorageConfig{ID: "t", Type: api.StorageDir, Path: base, NoCoW: &f,
		Content: []api.ContentType{api.ContentImages, api.ContentRootdir, api.ContentISO, api.ContentVZTmpl, api.ContentBackup, api.ContentSnippets}}
}

func volnames(vs []api.Volume) []string {
	var out []string
	for _, v := range vs {
		out = append(out, v.VolID)
	}
	return out
}

func TestDirPluginCycle(t *testing.T) {
	needTool(t, "qemu-img")
	ctx := context.Background()
	p, _ := PluginFor(api.StorageDir)
	base := filepath.Join(t.TempDir(), "st")
	cfg := dirCfg(t, base)
	if err := p.Validate(cfg); err != nil {
		t.Fatal(err)
	}
	if err := p.Activate(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{"images", "template/iso", "template/cache", "dump", "snippets"} {
		if st, err := os.Stat(filepath.Join(base, d)); err != nil || !st.IsDir() {
			t.Fatalf("layout dir %s missing: %v", d, err)
		}
	}
	st, err := p.Status(ctx, cfg)
	if err != nil || !st.Active || st.Total == 0 {
		t.Fatalf("status %+v %v", st, err)
	}

	v0, err := p.Alloc(ctx, cfg, 9001, "", 64<<20, "")
	if err != nil || v0 != "9001/vm-9001-disk-0.qcow2" {
		t.Fatalf("alloc: %q %v", v0, err)
	}
	v1, err := p.Alloc(ctx, cfg, 9001, "", 32<<20, "raw")
	if err != nil || v1 != "9001/vm-9001-disk-1.raw" {
		t.Fatalf("alloc raw: %q %v", v1, err)
	}
	if _, err := p.Alloc(ctx, cfg, 9001, "vm-9001-disk-0.qcow2", 1<<20, ""); !api.IsCode(err, api.CodeConflict) {
		t.Fatalf("duplicate name: %v", err)
	}
	if _, err := p.Alloc(ctx, cfg, 9001, "vm-9002-disk-0.qcow2", 1<<20, ""); err == nil {
		t.Fatal("foreign vmid name accepted")
	}
	sv, err := p.Alloc(ctx, cfg, 9001, "", 0, "subvol")
	if err != nil || sv != "9001/subvol-9001-disk-2" {
		t.Fatalf("alloc subvol: %q %v", sv, err)
	}
	path, format, err := p.Path(ctx, cfg, v0)
	if err != nil || format != "qcow2" || path != filepath.Join(base, "images/9001/vm-9001-disk-0.qcow2") {
		t.Fatalf("path %s %s %v", path, format, err)
	}
	if _, f, _ := p.Path(ctx, cfg, sv); f != "subvol" {
		t.Fatalf("subvol format %s", f)
	}

	list, err := p.List(ctx, cfg, api.ContentImages, 0)
	if err != nil || !slices.Equal(volnames(list), []string{"t:" + v0, "t:" + v1}) {
		t.Fatalf("list images: %v %v", volnames(list), err)
	}
	if list[0].Size != 64<<20 || list[0].Format != "qcow2" || list[0].VMID != 9001 || list[1].Size != 32<<20 {
		t.Fatalf("list entries %+v", list)
	}
	if l, _ := p.List(ctx, cfg, api.ContentRootdir, 9001); len(l) != 1 || l[0].VolID != "t:"+sv {
		t.Fatalf("list rootdir %v", volnames(l))
	}

	// resize: grow ok, shrink refused
	if err := p.Resize(ctx, cfg, v0, 128<<20); err != nil {
		t.Fatal(err)
	}
	if err := p.Resize(ctx, cfg, v0, 1<<20); err == nil {
		t.Fatal("shrink accepted")
	}
	if err := p.Resize(ctx, cfg, v1, 48<<20); err != nil {
		t.Fatal(err)
	}
	if i, _ := p.Info(ctx, cfg, v0); i.Size != 128<<20 {
		t.Fatalf("resized qcow2 size %d", i.Size)
	}
	if i, _ := p.Info(ctx, cfg, v1); i.Size != 48<<20 {
		t.Fatalf("resized raw size %d", i.Size)
	}

	// qcow2 internal snapshots
	fp := p.(*filePlugin)
	for _, s := range []string{"s1", "s2"} {
		if err := p.Snapshot(ctx, cfg, v0, s); err != nil {
			t.Fatal(err)
		}
	}
	if err := p.SnapshotRollback(ctx, cfg, v0, "s1"); err != nil {
		t.Fatal(err)
	}
	if err := p.SnapshotDelete(ctx, cfg, v0, "s2"); err != nil {
		t.Fatal(err)
	}
	if s, _ := fp.SnapshotList(ctx, cfg, v0); !slices.Equal(s, []string{"s1"}) {
		t.Fatalf("snapshots %v", s)
	}
	if err := p.Snapshot(ctx, cfg, v1, "s1"); !api.IsCode(err, api.CodeNotSupported) {
		t.Fatalf("raw snapshot: %v", err)
	}
	if err := p.Snapshot(ctx, cfg, v0, "bad name"); err == nil {
		t.Fatal("bad snapshot name accepted")
	}

	// clones
	full, err := p.Clone(ctx, cfg, v0, 9002, false)
	if err != nil || full != "9002/vm-9002-disk-0.qcow2" {
		t.Fatalf("full clone %q %v", full, err)
	}
	linked, err := p.Clone(ctx, cfg, v1, 9003, true)
	if err != nil || linked != "9003/vm-9003-disk-0.qcow2" {
		t.Fatalf("linked clone %q %v", linked, err)
	}
	if i, _ := p.Info(ctx, cfg, linked); i.Parent != v1 || i.Size != 48<<20 {
		t.Fatalf("linked clone info %+v", i)
	}
	if err := p.Free(ctx, cfg, v1); !api.IsCode(err, api.CodeConflict) {
		t.Fatalf("free of a linked-clone base: %v", err)
	}
	svc, err := p.Clone(ctx, cfg, sv, 9004, false)
	if err != nil || svc != "9004/subvol-9004-disk-0" {
		t.Fatalf("subvol clone %q %v", svc, err)
	}
	if f := p.Features(cfg, v0); !f.Snapshot || !f.LinkedClone || !f.SnapshotVMState {
		t.Fatalf("features qcow2 %+v", f)
	}
	if f := p.Features(cfg, v1); f.Snapshot || !f.Resize {
		t.Fatalf("features raw %+v", f)
	}

	// protection and notes
	yes, no, notes := true, false, "golden image"
	if ch, err := fp.SetAttrs(cfg, full, &notes, &yes); err != nil || !ch {
		t.Fatalf("set attrs %v %v", ch, err)
	}
	if i, _ := p.Info(ctx, cfg, full); !i.Protected || i.Notes != notes {
		t.Fatalf("attrs not visible %+v", i)
	}
	if err := p.Free(ctx, cfg, full); !api.IsCode(err, api.CodeConflict) {
		t.Fatalf("free protected: %v", err)
	}
	if _, err := fp.SetAttrs(cfg, full, nil, &no); err != nil {
		t.Fatal(err)
	}

	for _, v := range []string{linked, v1, v0, full, sv, svc} {
		if err := p.Free(ctx, cfg, v); err != nil {
			t.Fatalf("free %s: %v", v, err)
		}
	}
	if err := p.Free(ctx, cfg, v0); !api.IsCode(err, api.CodeNotFound) {
		t.Fatalf("double free: %v", err)
	}
	if ents, _ := os.ReadDir(filepath.Join(base, "images")); len(ents) != 0 {
		t.Fatalf("images/ not empty after free: %v", ents)
	}
}

func TestDirPluginExistingDirUntouched(t *testing.T) {
	ctx := context.Background()
	p, _ := PluginFor(api.StorageDir)
	base := t.TempDir()
	for _, f := range []string{"vm.qcow2", "seed.iso", "notes.txt"} {
		if err := os.WriteFile(filepath.Join(base, f), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cfg := dirCfg(t, base)
	cfg.Content = []api.ContentType{api.ContentImages, api.ContentISO}
	if err := p.Activate(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	ents, _ := os.ReadDir(base)
	if len(ents) != 3 {
		t.Fatalf("activate created entries in an existing directory: %v", ents)
	}
	list, err := p.List(ctx, cfg, "", 0)
	if err != nil || !slices.Equal(volnames(list), []string{"t:seed.iso", "t:vm.qcow2"}) {
		t.Fatalf("top-level listing %v %v", volnames(list), err)
	}
	if path, f, err := p.Path(ctx, cfg, "vm.qcow2"); err != nil || f != "qcow2" || path != filepath.Join(base, "vm.qcow2") {
		t.Fatalf("top-level path %s %s %v", path, f, err)
	}
}

func TestBackupListingByVMID(t *testing.T) {
	ctx := context.Background()
	p, _ := PluginFor(api.StorageDir)
	base := filepath.Join(t.TempDir(), "st")
	cfg := dirCfg(t, base)
	if err := p.Activate(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"vzdump-qemu-100-2026_01_01-00_00_00.tar.zst", "vzdump-lxc-101-2026_01_01-00_00_00.tar.zst"} {
		os.WriteFile(filepath.Join(base, "dump", f), []byte("x"), 0o644)
	}
	l, err := p.List(ctx, cfg, api.ContentBackup, 101)
	if err != nil || len(l) != 1 || l[0].VMID != 101 {
		t.Fatalf("%+v %v", l, err)
	}
}
