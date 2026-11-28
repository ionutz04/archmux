// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package vm

import (
	"context"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"archmox.dev/archmox/internal/api"
)

func aclBlob(entries ...[3]uint32) []byte {
	b := binary.LittleEndian.AppendUint32(nil, aclXattrV2)
	for _, e := range entries {
		b = binary.LittleEndian.AppendUint16(b, uint16(e[0]))
		b = binary.LittleEndian.AppendUint16(b, uint16(e[1]))
		b = binary.LittleEndian.AppendUint32(b, e[2])
	}
	return b
}

func TestParseACLSearch(t *testing.T) {
	const uid = 956
	owner, group, other := [3]uint32{0x01, 7, 0xffffffff}, [3]uint32{0x04, 0, 0xffffffff}, [3]uint32{0x20, 0, 0xffffffff}
	cases := []struct {
		name string
		b    []byte
		want bool
	}{
		{"user x, mask x", aclBlob(owner, [3]uint32{aclTagUser, 1, uid}, group, [3]uint32{aclTagMask, 1, 0xffffffff}, other), true},
		{"user x, mask cleared by chmod 0700", aclBlob(owner, [3]uint32{aclTagUser, 1, uid}, group, [3]uint32{aclTagMask, 0, 0xffffffff}, other), false},
		{"other uid", aclBlob(owner, [3]uint32{aclTagUser, 1, 1000}, group, [3]uint32{aclTagMask, 1, 0xffffffff}, other), false},
		{"user without x", aclBlob(owner, [3]uint32{aclTagUser, 4, uid}, group, [3]uint32{aclTagMask, 7, 0xffffffff}, other), false},
		{"wrong version", append([]byte{1, 0, 0, 0}, aclBlob([3]uint32{aclTagUser, 1, uid})[4:]...), false},
		{"empty", nil, false},
	}
	for _, c := range cases {
		if got := parseACLSearch(c.b, uid); got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}

func TestQEMUConfValue(t *testing.T) {
	p := filepath.Join(t.TempDir(), "qemu.conf")
	conf := "# user = \"commented\"\n#user=\"x\"\nuser = \"+956\"\ngroup = \"kvm\"\n  dynamic_ownership = 1\n"
	if err := os.WriteFile(p, []byte(conf), 0o600); err != nil {
		t.Fatal(err)
	}
	if v := qemuConfValue(p, "user"); v != "+956" {
		t.Errorf("user = %q", v)
	}
	if v := qemuConfValue(p, "dynamic_ownership"); v != "1" {
		t.Errorf("dynamic_ownership = %q", v)
	}
	if v := qemuConfValue(filepath.Join(t.TempDir(), "missing"), "user"); v != "" {
		t.Errorf("missing file: %q", v)
	}
}

type fakeACL struct {
	set  []string
	have map[string]bool
}

func testAccess(t *testing.T, uid int, f *fakeACL) *qemuAccess {
	t.Helper()
	return &qemuAccess{
		confPath: filepath.Join(t.TempDir(), "qemu.conf"), // absent: candidates are tried
		lookupUser: func(name string) (int, int, error) {
			if name == "libvirt-qemu" {
				return uid, uid, nil
			}
			return 0, 0, errors.New("unknown user")
		},
		setfacl: func(_ context.Context, _ int, dir string) error {
			f.set = append(f.set, dir)
			f.have[dir] = true
			return nil
		},
		hasACL: func(dir string, _ int) bool { return f.have[dir] },
	}
}

func TestGrantSearchOnPrivateParents(t *testing.T) {
	root := t.TempDir()
	private := filepath.Join(root, "archmox")             // like /var/lib/archmox, 0700
	images := filepath.Join(private, "storage", "images") // 0755 below it
	for _, d := range []string{private, images} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(private, 0o700); err != nil {
		t.Fatal(err)
	}
	disk := filepath.Join(images, "210", "vm-210-disk-0.qcow2") // parent missing: skipped, not an error
	iso := filepath.Join(images, "vm-210-cloudinit.iso")

	f := &fakeACL{have: map[string]bool{}}
	a := testAccess(t, 4242, f)
	if err := a.grant(context.Background(), []string{disk, iso, "/dev/vg/lv", "", "relative/x"}, nopLogger{}); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(f.set, private) {
		t.Errorf("no ACL on the 0700 parent %s; set on %v", private, f.set)
	}
	for _, d := range f.set {
		fi, err := os.Stat(d)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm()&0o001 != 0 {
			t.Errorf("ACL set on %s although others can search it", d)
		}
		if slices.Contains([]string{images, filepath.Dir(images)}, d) {
			t.Errorf("ACL set on searchable %s", d)
		}
	}
	if n := len(f.set); n != len(slices.Compact(slices.Sorted(slices.Values(f.set)))) {
		t.Errorf("a directory was granted twice: %v", f.set)
	}

	// Second start: the ACL is effective, nothing to do.
	f.set = nil
	if err := a.grant(context.Background(), []string{iso}, nopLogger{}); err != nil {
		t.Fatal(err)
	}
	if len(f.set) != 0 {
		t.Errorf("ACL set again: %v", f.set)
	}
}

func TestGrantSkips(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "p")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "disk.qcow2")

	f := &fakeACL{have: map[string]bool{}}
	if err := testAccess(t, 0, f).grant(context.Background(), []string{path}, nopLogger{}); err != nil || len(f.set) != 0 {
		t.Errorf("QEMU as root: err %v, set %v", err, f.set)
	}
	a := testAccess(t, 4242, f)
	a.lookupUser = func(string) (int, int, error) { return 0, 0, errors.New("unknown user") }
	if err := a.grant(context.Background(), []string{path}, nopLogger{}); err != nil || len(f.set) != 0 {
		t.Errorf("unknown QEMU user: err %v, set %v", err, f.set)
	}
	var nilAccess *qemuAccess
	if err := nilAccess.grant(context.Background(), []string{path}, nopLogger{}); err != nil {
		t.Errorf("nil access: %v", err)
	}
	// The directory owner needs no ACL.
	a = testAccess(t, os.Getuid(), f)
	if err := a.grant(context.Background(), []string{path}, nopLogger{}); err != nil || slices.Contains(f.set, dir) {
		t.Errorf("owner: err %v, set %v", err, f.set)
	}
}

func TestGrantSetfaclError(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "p")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	a := testAccess(t, 4242, &fakeACL{have: map[string]bool{}})
	a.setfacl = func(context.Context, int, string) error { return errors.New("setfacl: not found") }
	if err := a.grant(context.Background(), []string{filepath.Join(dir, "d.qcow2")}, nopLogger{}); err == nil {
		t.Fatal("expected an error")
	}
}

func TestQEMUUserFromConf(t *testing.T) {
	a := testAccess(t, 4242, &fakeACL{have: map[string]bool{}})
	if err := os.WriteFile(a.confPath, []byte("user = \"+77\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	a.lookupUser = func(name string) (int, int, error) {
		if name == "+77" {
			return 77, 78, nil
		}
		return 0, 0, errors.New("unexpected lookup " + name)
	}
	if uid, gid, name, ok := a.qemuUser(); !ok || uid != 77 || gid != 78 || name != "+77" {
		t.Errorf("got %d %d %q %v", uid, gid, name, ok)
	}
}

func TestDiskPaths(t *testing.T) {
	cfg := &api.VMConfig{
		Disks: map[string]api.DiskConfig{
			"virtio0": {Volume: "teststore:210/vm-210-disk-0.qcow2"},
			"scsi0":   {Volume: "teststore:210/vm-210-cloudinit.iso", Media: "cdrom"},
			"sata0":   {Volume: "none", Media: "cdrom"},
			"sata1":   {Volume: "cdrom", Media: "cdrom"},
			"virtio1": {Volume: "path:/dev/vg/lv"},
		},
		EFIDisk: &api.DiskConfig{Volume: "teststore:210/vm-210-efivars.raw"},
	}
	got := slices.Sorted(slices.Values(diskPaths(cfg, testEnv())))
	want := []string{
		"/var/lib/archmox-test/210/vm-210-cloudinit.iso",
		"/var/lib/archmox-test/210/vm-210-disk-0.qcow2",
		"/var/lib/archmox-test/210/vm-210-efivars.raw",
	}
	if !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}
