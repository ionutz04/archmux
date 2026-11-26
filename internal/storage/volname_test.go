// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package storage

import (
	"testing"

	"archmox.dev/archmox/internal/api"
)

func TestParseFileVolname(t *testing.T) {
	ok := []struct {
		in      string
		content api.ContentType
		rel     string
		format  string
		vmid    api.VMID
	}{
		{"100/vm-100-disk-0.qcow2", api.ContentImages, "images/100/vm-100-disk-0.qcow2", "qcow2", 100},
		{"100/base-100-disk-1.raw", api.ContentImages, "images/100/base-100-disk-1.raw", "raw", 100},
		{"100/vm-100-cloudinit.qcow2", api.ContentImages, "images/100/vm-100-cloudinit.qcow2", "qcow2", 100},
		{"101/subvol-101-disk-0", api.ContentRootdir, "images/101/subvol-101-disk-0", "subvol", 101},
		{"iso/debian-13.iso", api.ContentISO, "template/iso/debian-13.iso", "iso", 0},
		{"vztmpl/alpine-3.22.tar.xz", api.ContentVZTmpl, "template/cache/alpine-3.22.tar.xz", "xz", 0},
		{"backup/vzdump-qemu-100-2026_11_26-10_00_00.tar.zst", api.ContentBackup, "dump/vzdump-qemu-100-2026_11_26-10_00_00.tar.zst", "zst", 0},
		{"snippets/user.yaml", api.ContentSnippets, "snippets/user.yaml", "yaml", 0},
		{"import/disk.qcow2", api.ContentImport, "import/disk.qcow2", "qcow2", 0},
		{"ubuntu2204.qcow2", api.ContentImages, "ubuntu2204.qcow2", "qcow2", 0},
		{"seed.iso", api.ContentISO, "seed.iso", "iso", 0},
		{"disk.img", api.ContentImages, "disk.img", "raw", 0},
	}
	for _, c := range ok {
		v, err := parseFileVolname(c.in)
		if err != nil {
			t.Errorf("%s: %v", c.in, err)
			continue
		}
		if v.Content != c.content || v.Rel != c.rel || v.Format != c.format || v.VMID != c.vmid {
			t.Errorf("%s: got %+v", c.in, v)
		}
	}
	bad := []string{
		"", "/abs", "../x.qcow2", "100/../etc/passwd", "iso/../../x.iso", "100//vm-100-disk-0.qcow2",
		"100/vm-101-disk-0.qcow2", // vmid mismatch
		"100/vm-100-disk-0.txt", "99/vm-99-disk-0.qcow2", "0100/vm-100-disk-0.qcow2",
		"iso/x.qcow2", "vztmpl/x.iso", "notes.txt", "a/b/c", "iso/.hidden.iso", "x\\y.iso",
		"101/subvol-101-disk-0@snap",
	}
	for _, in := range bad {
		if v, err := parseFileVolname(in); err == nil {
			t.Errorf("%q: want error, got %+v", in, v)
		}
	}
}

func TestParseSize(t *testing.T) {
	cases := map[string]int64{"1024": 1024, "4K": 4096, "32G": 32 << 30, "1.5G": 3 << 29, "512MiB": 512 << 20, "1T": 1 << 40, "10M": 10 << 20}
	for in, want := range cases {
		got, err := ParseSize(in)
		if err != nil || got != want {
			t.Errorf("%s: %d %v, want %d", in, got, err, want)
		}
	}
	for _, in := range []string{"", "G", "-1G", "abc", "0"} {
		if _, err := ParseSize(in); err == nil {
			t.Errorf("%q: want error", in)
		}
	}
}

func TestNextDiskIndex(t *testing.T) {
	names := []string{"vm-100-disk-0.qcow2", "vm-100-disk-2.raw", "subvol-100-disk-1", "vm-100-cloudinit.qcow2", "vm-1000-disk-3.qcow2"}
	if n := nextDiskIndex(names, 100); n != 3 {
		t.Fatalf("next = %d", n)
	}
	if n := nextDiskIndex(nil, 100); n != 0 {
		t.Fatalf("empty next = %d", n)
	}
}

func TestVolnameForPath(t *testing.T) {
	local := &api.StorageConfig{ID: "local", Type: api.StorageDir, Path: "/var/lib/archmox/storage/local"}
	libvirt := &api.StorageConfig{ID: "libvirt-images", Type: api.StorageDir, Path: "/var/lib/libvirt/images"}
	bt := &api.StorageConfig{ID: "bt", Type: api.StorageBtrfs, Path: "/srv/bt"}
	nfs := &api.StorageConfig{ID: "nas", Type: api.StorageNFS, Server: "nas", Export: "/x"}
	lvm := &api.StorageConfig{ID: "thin", Type: api.StorageLVMThin, VGName: "vg-a", ThinPool: "data"}
	cases := []struct {
		cfg  *api.StorageConfig
		path string
		want string
	}{
		{libvirt, "/var/lib/libvirt/images/ubuntu2204.qcow2", "ubuntu2204.qcow2"},
		{libvirt, "/var/lib/libvirt/images/ubuntu2204-seed.iso", "ubuntu2204-seed.iso"},
		{libvirt, "/var/lib/libvirt/images/sub/x.qcow2", ""},
		{libvirt, "/var/lib/libvirt/imagesX/x.qcow2", ""},
		{local, "/var/lib/archmox/storage/local/images/100/vm-100-disk-0.qcow2", "100/vm-100-disk-0.qcow2"},
		{local, "/var/lib/archmox/storage/local/template/iso/a.iso", "iso/a.iso"},
		{local, "/var/lib/archmox/storage/local/template/cache/a.tar.zst", "vztmpl/a.tar.zst"},
		{local, "/var/lib/archmox/storage/local/dump/vzdump-qemu-100-x.tar.zst", "backup/vzdump-qemu-100-x.tar.zst"},
		{local, "/var/lib/archmox/storage/local/images/100/notes.txt", ""},
		{bt, "/srv/bt/images/100/vm-100-disk-0/disk.raw", "100/vm-100-disk-0.raw"},
		{bt, "/srv/bt/top.qcow2", ""}, // top-level files only on dir storage
		{nfs, "/mnt/archmox/nas/images/100/vm-100-disk-1.qcow2", "100/vm-100-disk-1.qcow2"},
		{lvm, "/dev/vg-a/vm-100-disk-0", "vm-100-disk-0"},
		{lvm, "/dev/mapper/vg--a-vm--100--disk--0", "vm-100-disk-0"},
		{lvm, "/dev/vg-a/data", ""},
	}
	for _, c := range cases {
		got, _ := volnameForPath(c.cfg, c.path)
		if got != c.want {
			t.Errorf("%s %s: got %q want %q", c.cfg.ID, c.path, got, c.want)
		}
	}
}

func TestParseShowmount(t *testing.T) {
	got := parseShowmount("/srv/nfs   192.168.1.0/24\n/export/a  *\n\n")
	if len(got) != 2 || got[0].Path != "/srv/nfs" || got[0].Options != "192.168.1.0/24" || got[1].Path != "/export/a" {
		t.Fatalf("%+v", got)
	}
}

func TestUnescapeMount(t *testing.T) {
	if s := unescapeMount(`/mnt/a\040b`); s != "/mnt/a b" {
		t.Fatal(s)
	}
}
