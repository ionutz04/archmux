// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

//go:build root

// Root tests (docs/WORKPLAN.md §1.3): run as root with ARCHMOX_IT=1, e.g.
//
//	go test -c -tags 'integration root' -o /tmp/amxtest-storage.test ./internal/storage
//	cd internal/storage && sudo ARCHMOX_IT=1 /tmp/amxtest-storage.test -test.v
//
// They only touch /var/lib/archmox-test/amxtest-*, loop devices they
// create, the VG "amxtestvg" and mount units below the test directory.
package storage

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"archmox.dev/archmox/internal/api"
)

const testRoot = "/var/lib/archmox-test"

func rootEnv(t *testing.T) {
	t.Helper()
	if os.Getenv("ARCHMOX_IT") == "" || os.Geteuid() != 0 {
		t.Skip("root test: needs ARCHMOX_IT=1 and root")
	}
}

// testDir creates /var/lib/archmox-test/amxtest-<name> and removes it
// (and the parent if empty) at cleanup. Btrfs subvolumes below must be
// deleted by the test itself.
func testDir(t *testing.T, name string) string {
	t.Helper()
	dir := filepath.Join(testRoot, "amxtest-"+name)
	if err := os.MkdirAll(testRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); err == nil {
		t.Fatalf("%s exists (leftover of a failed run?); remove it first", dir)
	}
	t.Cleanup(func() {
		os.RemoveAll(dir)
		os.Remove(testRoot)
	})
	return dir
}

func sh(t *testing.T, name string, args ...string) string {
	t.Helper()
	out, err := run(context.Background(), name, args...)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

func TestRootDirNoCoWOnBtrfs(t *testing.T) {
	rootEnv(t)
	needTool(t, "qemu-img")
	ctx := context.Background()
	if !isBtrfs("/var/lib") {
		t.Skip("/var/lib is not btrfs")
	}
	base := testDir(t, "dir")
	cfg := &api.StorageConfig{ID: "amxtest-dir", Type: api.StorageDir, Path: base,
		Content: []api.ContentType{api.ContentImages, api.ContentISO}} // nocow: auto
	p, _ := PluginFor(api.StorageDir)
	if err := p.Activate(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	if out := sh(t, "lsattr", "-d", filepath.Join(base, "images")); !strings.Contains(strings.Fields(out)[0], "C") {
		t.Fatalf("images/ lacks +C: %s", out)
	}
	v, err := p.Alloc(ctx, cfg, 9001, "", 32<<20, "qcow2")
	if err != nil {
		t.Fatal(err)
	}
	path, _, _ := p.Path(ctx, cfg, v)
	if ok, _ := HasNoCoW(ctx, path); !ok {
		t.Fatal("new qcow2 did not inherit nodatacow")
	}
	if err := p.Resize(ctx, cfg, v, 64<<20); err != nil {
		t.Fatal(err)
	}
	if err := p.Snapshot(ctx, cfg, v, "s1"); err != nil {
		t.Fatal(err)
	}
	if err := p.SnapshotRollback(ctx, cfg, v, "s1"); err != nil {
		t.Fatal(err)
	}
	if err := p.SnapshotDelete(ctx, cfg, v, "s1"); err != nil {
		t.Fatal(err)
	}
	c, err := p.Clone(ctx, cfg, v, 9002, false)
	if err != nil {
		t.Fatal(err)
	}
	l, err := p.Clone(ctx, cfg, v, 9003, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range []string{l, c, v} {
		if err := p.Free(ctx, cfg, x); err != nil {
			t.Fatal(err)
		}
	}

	// An existing, non-empty images/ is never converted.
	base2 := testDir(t, "dir2")
	os.MkdirAll(filepath.Join(base2, "images"), 0o755)
	os.WriteFile(filepath.Join(base2, "images", "old.qcow2"), []byte("x"), 0o644)
	cfg2 := &api.StorageConfig{ID: "amxtest-dir2", Type: api.StorageDir, Path: base2, Content: []api.ContentType{api.ContentImages}}
	if err := p.Activate(ctx, cfg2); err != nil {
		t.Fatal(err)
	}
	if ok, _ := HasNoCoW(ctx, filepath.Join(base2, "images")); ok {
		t.Fatal("+C set on a non-empty images/")
	}
}

// subvolumes returns the btrfs subvolumes below dir (inode 256 marks a
// subvolume root).
func subvolumes(t *testing.T, dir string) []string {
	var res []string
	filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil || !d.IsDir() || p == dir {
			return nil
		}
		if fi, err := d.Info(); err == nil {
			if st, ok := fi.Sys().(*syscall.Stat_t); ok && st.Ino == 256 {
				res = append(res, filepath.Base(p))
			}
		}
		return nil
	})
	return res
}

func TestRootBtrfs(t *testing.T) {
	rootEnv(t)
	needTool(t, "btrfs")
	ctx := context.Background()
	if !isBtrfs("/var/lib") {
		t.Skip("/var/lib is not btrfs")
	}
	base := testDir(t, "btrfs")
	cfg := &api.StorageConfig{ID: "amxtest-btrfs", Type: api.StorageBtrfs, Path: base,
		Content: []api.ContentType{api.ContentImages, api.ContentRootdir}}
	p, _ := PluginFor(api.StorageBtrfs)
	if err := p.Validate(cfg); err != nil {
		t.Fatal(err)
	}
	if err := p.Activate(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	var created []string
	t.Cleanup(func() { // delete leftovers if the test failed midway
		m, _ := filepath.Glob(filepath.Join(base, "images", "*", "*"))
		for _, s := range m {
			if st, err := os.Stat(s); err == nil && st.IsDir() {
				exec.Command("btrfs", "subvolume", "delete", s).Run()
			}
		}
	})
	if _, err := p.Alloc(ctx, cfg, 9001, "", 1<<20, "qcow2"); err == nil {
		t.Fatal("qcow2 accepted on btrfs storage")
	}
	v, err := p.Alloc(ctx, cfg, 9001, "", 16<<20, "")
	if err != nil || v != "9001/vm-9001-disk-0.raw" {
		t.Fatalf("alloc %q %v", v, err)
	}
	created = append(created, v)
	path, format, _ := p.Path(ctx, cfg, v)
	if format != "raw" || path != filepath.Join(base, "images/9001/vm-9001-disk-0/disk.raw") {
		t.Fatalf("path %s %s", path, format)
	}
	if subs := subvolumes(t, filepath.Join(base, "images/9001")); !slices.Equal(subs, []string{"vm-9001-disk-0"}) {
		t.Fatalf("subvolumes %v", subs)
	}
	write := func(s string) {
		f, err := os.OpenFile(path, os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		f.WriteAt([]byte(s), 4096)
		f.Close()
	}
	read := func() string {
		b := make([]byte, 6)
		f, _ := os.Open(path)
		defer f.Close()
		f.ReadAt(b, 4096)
		return string(b)
	}
	write("before")
	if err := p.Snapshot(ctx, cfg, v, "s1"); err != nil {
		t.Fatal(err)
	}
	write("after!")
	if err := p.SnapshotRollback(ctx, cfg, v, "s1"); err != nil {
		t.Fatal(err)
	}
	if got := read(); got != "before" {
		t.Fatalf("rollback: read %q", got)
	}
	fp := p.(*filePlugin)
	if s, _ := fp.SnapshotList(ctx, cfg, v); !slices.Equal(s, []string{"s1"}) {
		t.Fatalf("snapshots %v", s)
	}
	if err := p.Resize(ctx, cfg, v, 32<<20); err != nil {
		t.Fatal(err)
	}
	lc, err := p.Clone(ctx, cfg, v, 9002, true)
	if err != nil {
		t.Fatal(err)
	}
	fc, err := p.Clone(ctx, cfg, v, 9003, false)
	if err != nil {
		t.Fatal(err)
	}
	if i, err := p.Info(ctx, cfg, fc); err != nil || i.Size != 32<<20 {
		t.Fatalf("clone info %+v %v", i, err)
	}
	rd, err := p.Alloc(ctx, cfg, 9001, "", 0, "subvol")
	if err != nil || rd != "9001/subvol-9001-disk-1" {
		t.Fatalf("rootdir alloc %q %v", rd, err)
	}
	rdPath, f, _ := p.Path(ctx, cfg, rd)
	if f != "subvol" {
		t.Fatalf("rootdir format %s", f)
	}
	os.WriteFile(filepath.Join(rdPath, "etc-hostname"), []byte("one"), 0o644)
	if err := p.Snapshot(ctx, cfg, rd, "pre"); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(rdPath, "etc-hostname"), []byte("two"), 0o644)
	if err := p.SnapshotRollback(ctx, cfg, rd, "pre"); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(rdPath, "etc-hostname")); string(b) != "one" {
		t.Fatalf("rootdir rollback: %q", b)
	}
	list, err := p.List(ctx, cfg, "", 0)
	if err != nil || !slices.Equal(volnames(list), []string{"amxtest-btrfs:9001/subvol-9001-disk-1", "amxtest-btrfs:9001/vm-9001-disk-0.raw",
		"amxtest-btrfs:9002/vm-9002-disk-0.raw", "amxtest-btrfs:9003/vm-9003-disk-0.raw"}) {
		t.Fatalf("list %v %v", volnames(list), err)
	}
	for _, x := range []string{lc, fc, rd, v} {
		if err := p.Free(ctx, cfg, x); err != nil {
			t.Fatalf("free %s: %v", x, err)
		}
	}
	if subs := subvolumes(t, base); len(subs) != 0 {
		t.Fatalf("subvolumes left: %v", subs)
	}
}

// loopDevice creates a sparse file and attaches it; detached at cleanup.
func loopDevice(t *testing.T, dir string, size int64) string {
	t.Helper()
	os.MkdirAll(dir, 0o755)
	img := filepath.Join(dir, "disk.img")
	f, err := os.Create(img)
	if err != nil {
		t.Fatal(err)
	}
	f.Truncate(size)
	f.Close()
	dev := strings.TrimSpace(sh(t, "losetup", "-f", "--show", img))
	t.Cleanup(func() {
		exec.Command("losetup", "-d", dev).Run()
	})
	return dev
}

const testVG = "amxtestvg"

func TestRootLVMThin(t *testing.T) {
	rootEnv(t)
	needTool(t, "lvcreate")
	needTool(t, "qemu-img")
	ctx := context.Background()
	dir := testDir(t, "lvm")
	dev := loopDevice(t, dir, 2<<30)
	if exec.Command("vgs", testVG).Run() == nil {
		t.Fatalf("VG %s already exists", testVG)
	}
	sh(t, "pvcreate", "-q", "-y", dev)
	sh(t, "vgcreate", "-q", testVG, dev)
	t.Cleanup(func() {
		exec.Command("vgremove", "-f", "-y", testVG).Run()
		exec.Command("pvremove", "-f", "-y", dev).Run()
	})
	sh(t, "lvcreate", "-q", "-y", "--type", "thin-pool", "-L", "1g", "-n", "pool", testVG)

	cfg := &api.StorageConfig{ID: "amxtest-thin", Type: api.StorageLVMThin, VGName: testVG, ThinPool: "pool",
		Content: []api.ContentType{api.ContentImages, api.ContentRootdir}}
	p, _ := PluginFor(api.StorageLVMThin)
	if err := p.Validate(cfg); err != nil {
		t.Fatal(err)
	}
	if err := p.Activate(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	st, err := p.Status(ctx, cfg)
	if err != nil || !st.Active || st.Total < 1<<30 {
		t.Fatalf("status %+v %v", st, err)
	}
	v, err := p.Alloc(ctx, cfg, 9001, "", 64<<20, "")
	if err != nil || v != "vm-9001-disk-0" {
		t.Fatalf("alloc %q %v", v, err)
	}
	path, format, err := p.Path(ctx, cfg, v)
	if err != nil || format != "raw" || path != "/dev/"+testVG+"/"+v {
		t.Fatalf("path %s %s %v", path, format, err)
	}
	write := func(s string) {
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_SYNC, 0)
		if err != nil {
			t.Fatal(err)
		}
		f.WriteAt([]byte(s), 0)
		f.Close()
	}
	read := func() string {
		b := make([]byte, 6)
		f, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		f.ReadAt(b, 0)
		return string(b)
	}
	write("before")
	if err := p.Snapshot(ctx, cfg, v, "s1"); err != nil {
		t.Fatal(err)
	}
	write("after!")
	if err := p.SnapshotRollback(ctx, cfg, v, "s1"); err != nil {
		t.Fatal(err)
	}
	if path, _, err = p.Path(ctx, cfg, v); err != nil {
		t.Fatal(err)
	}
	if got := read(); got != "before" {
		t.Fatalf("rollback read %q", got)
	}
	if err := p.Resize(ctx, cfg, v, 128<<20); err != nil {
		t.Fatal(err)
	}
	lc, err := p.Clone(ctx, cfg, v, 9002, true)
	if err != nil || lc != "vm-9002-disk-0" {
		t.Fatalf("linked clone %q %v", lc, err)
	}
	fc, err := p.Clone(ctx, cfg, v, 9003, false)
	if err != nil {
		t.Fatal(err)
	}
	if i, err := p.Info(ctx, cfg, fc); err != nil || i.Size != 128<<20 {
		t.Fatalf("full clone %+v %v", i, err)
	}
	rd, err := p.Alloc(ctx, cfg, 9004, "", 64<<20, "subvol")
	if err != nil {
		t.Fatal(err)
	}
	rp, _, _ := p.Path(ctx, cfg, rd)
	if out := sh(t, "blkid", "-o", "value", "-s", "TYPE", rp); strings.TrimSpace(out) != "ext4" {
		t.Fatalf("rootdir fs %q", out)
	}
	if l, _ := p.List(ctx, cfg, api.ContentRootdir, 0); len(l) != 1 || l[0].VolID != "amxtest-thin:"+rd {
		t.Fatalf("rootdir list %v", volnames(l))
	}
	if l, _ := p.List(ctx, cfg, api.ContentImages, 0); len(l) != 3 {
		t.Fatalf("images list %v", volnames(l))
	}
	if err := p.SnapshotDelete(ctx, cfg, v, "s1"); err != nil {
		t.Fatal(err)
	}
	for _, x := range []string{lc, fc, rd, v} {
		if err := p.Free(ctx, cfg, x); err != nil {
			t.Fatalf("free %s: %v", x, err)
		}
	}
	if l, _ := p.List(ctx, cfg, "", 0); len(l) != 0 {
		t.Fatalf("volumes left %v", volnames(l))
	}
}

// TestRootMountNamespace mounts a tmpfs through a transient systemd unit
// from a process in a private mount namespace (like archmoxd under
// ProtectSystem=full) and checks the mount is visible in the host
// namespace, where libvirt/QEMU live.
func TestRootMountNamespace(t *testing.T) {
	if where := os.Getenv("AMXTEST_MOUNT_HELPER"); where != "" {
		// Child: runs inside `unshare -m --propagation slave`.
		if err := MountTransient(context.Background(), "tmpfs", where, "tmpfs", "size=16m,mode=0755", "archmox test mount"); err != nil {
			t.Fatal(err)
		}
		return
	}
	rootEnv(t)
	needTool(t, "unshare")
	dir := testDir(t, "mnt")
	where := filepath.Join(dir, "m")
	t.Cleanup(func() { UnmountTransient(context.Background(), where) })
	cmd := exec.Command("unshare", "-m", "--propagation", "slave", os.Args[0], "-test.run", "^TestRootMountNamespace$", "-test.v")
	cmd.Env = append(os.Environ(), "AMXTEST_MOUNT_HELPER="+where)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("helper: %v\n%s", err, out)
	}
	// We are in the host namespace: the mount made by systemd must be here.
	out, err := exec.Command("findmnt", "-n", "-o", "FSTYPE", where).Output()
	if err != nil || strings.TrimSpace(string(out)) != "tmpfs" {
		t.Fatalf("mount not visible in the host namespace: %q %v", out, err)
	}
	if out := sh(t, "systemctl", "is-active", MountUnitName(where)); strings.TrimSpace(out) != "active" {
		t.Fatalf("unit state %q", out)
	}
	// Idempotent: a second activation is a no-op.
	if err := MountTransient(context.Background(), "tmpfs", where, "tmpfs", "size=16m", "archmox test mount"); err != nil {
		t.Fatal(err)
	}
	if err := UnmountTransient(context.Background(), where); err != nil {
		t.Fatal(err)
	}
	if ok, _ := isMountPoint(where); ok {
		t.Fatal("still mounted after UnmountTransient")
	}
}

// TestRootNFS needs nfs-utils and a local export; it is skipped otherwise
// (the transient mount mechanism is covered by TestRootMountNamespace).
func TestRootNFS(t *testing.T) {
	rootEnv(t)
	server := os.Getenv("AMXTEST_NFS_SERVER") // e.g. "127.0.0.1"
	export := os.Getenv("AMXTEST_NFS_EXPORT") // e.g. "/srv/amxtest-export"
	if !have("mount.nfs") || server == "" || export == "" {
		t.Skip("needs nfs-utils and AMXTEST_NFS_SERVER/AMXTEST_NFS_EXPORT")
	}
	ctx := context.Background()
	dir := testDir(t, "nfs")
	cfg := &api.StorageConfig{ID: "amxtest-nfs", Type: api.StorageNFS, Server: server, Export: export, Path: dir,
		Content: []api.ContentType{api.ContentImages, api.ContentISO}}
	p, _ := PluginFor(api.StorageNFS)
	if err := p.Validate(cfg); err != nil {
		t.Fatal(err)
	}
	if err := p.Activate(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { p.Deactivate(ctx, cfg) })
	if out, err := exec.Command("findmnt", "-n", "-o", "FSTYPE", dir).Output(); err != nil || !strings.HasPrefix(strings.TrimSpace(string(out)), "nfs") {
		t.Fatalf("nfs not mounted: %q %v", out, err)
	}
	v, err := p.Alloc(ctx, cfg, 9001, "", 16<<20, "qcow2")
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Free(ctx, cfg, v); err != nil {
		t.Fatal(err)
	}
}

func TestRootDiskGuardsOnHost(t *testing.T) {
	rootEnv(t)
	m := NewModule()
	ctx := context.Background()
	src, err := exec.Command("findmnt", "-n", "-o", "SOURCE", "/").Output()
	if err != nil {
		t.Fatal(err)
	}
	// Every whole disk of this host that holds the root fs must be refused.
	devs, err := readBlockDevs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	root := strings.TrimSpace(strings.Split(string(src), "[")[0])
	found := false
	for _, d := range devs {
		holds := false
		d.walk(func(x blockDev) {
			if x.Path == root || slices.Contains(x.mounts(), "/") {
				holds = true
			}
		})
		if !holds {
			continue
		}
		found = true
		for _, op := range []string{"wipe", "initgpt", "lvmthin", "directory"} {
			r := DiskOpRequest{Disk: d.Path, Confirm: d.Path, Name: "amxtest"}
			if _, err := m.checkDiskOp(ctx, op, &r); !api.IsCode(err, api.CodeConflict) {
				t.Errorf("%s of root disk %s not refused: %v", op, d.Path, err)
			}
		}
	}
	if !found {
		t.Fatal("root disk not found in lsblk output")
	}
}

// TestRootDiskOpsOnLoop runs the destructive operations against a loop
// device (allowed only through the test-only allowLoop switch).
func TestRootDiskOpsOnLoop(t *testing.T) {
	rootEnv(t)
	needTool(t, "pvcreate")
	ctx := context.Background()
	dir := testDir(t, "diskops")
	dev := loopDevice(t, dir, 512<<20)
	m := NewModule()
	m.allowLoop = true
	lg := testLogger{t}
	if err := m.runDiskOp(ctx, "initgpt", DiskOpRequest{Disk: dev, Confirm: dev}, lg); err != nil {
		t.Fatal(err)
	}
	if out := sh(t, "blkid", "-o", "value", "-s", "PTTYPE", dev); strings.TrimSpace(out) != "gpt" {
		t.Fatalf("partition table %q", out)
	}
	if err := m.runDiskOp(ctx, "lvmthin", DiskOpRequest{Disk: dev, Confirm: dev, Name: "amxtestdisk"}, lg); !api.IsCode(err, api.CodeConflict) {
		t.Fatalf("lvmthin on a disk with a partition table: %v", err)
	}
	if err := m.runDiskOp(ctx, "wipe", DiskOpRequest{Disk: dev, Confirm: dev}, lg); err != nil {
		t.Fatal(err)
	}
	if out, _ := exec.Command("blkid", "-p", dev).Output(); len(bytes.TrimSpace(out)) != 0 {
		t.Fatalf("signatures left after wipe: %s", out)
	}
	t.Cleanup(func() {
		exec.Command("vgremove", "-f", "-y", "amxtestdisk").Run()
		exec.Command("pvremove", "-f", "-y", dev).Run()
	})
	if err := m.runDiskOp(ctx, "lvmthin", DiskOpRequest{Disk: dev, Confirm: dev, Name: "amxtestdisk"}, lg); err != nil {
		t.Fatal(err)
	}
	if out := sh(t, "lvs", "--noheadings", "-o", "lv_name,segtype", "amxtestdisk"); !strings.Contains(out, "thin-pool") {
		t.Fatalf("no thin pool: %s", out)
	}
	if err := m.runDiskOp(ctx, "wipe", DiskOpRequest{Disk: dev, Confirm: dev}, lg); !api.IsCode(err, api.CodeConflict) {
		t.Fatalf("wipe of a disk with an active VG not refused: %v", err)
	}
}

type testLogger struct{ t *testing.T }

func (l testLogger) Printf(f string, a ...any) { l.t.Logf(f, a...) }
func (l testLogger) Progress(float64)          {}
