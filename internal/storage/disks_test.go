// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package storage

import (
	"context"
	"encoding/json"
	"os"
	"testing"

	"archmox.dev/archmox/internal/api"
)

// fakeDisks serves the omarchyhq lsblk fixture plus synthetic disks.
func fakeDisks(t *testing.T) {
	t.Helper()
	b, err := os.ReadFile("testdata/lsblk-omarchyhq.json")
	if err != nil {
		t.Fatal(err)
	}
	var r struct {
		Blockdevices []blockDev `json:"blockdevices"`
	}
	if err := json.Unmarshal(b, &r); err != nil {
		t.Fatal(err)
	}
	r.Blockdevices = append(r.Blockdevices,
		blockDev{Name: "sdb", Path: "/dev/sdb", Type: "disk", Size: 1 << 40, Rota: true, Tran: "sata", Model: "HDD"},
		blockDev{Name: "sdc", Path: "/dev/sdc", Type: "disk", Size: 1 << 30, Tran: "usb", Children: []blockDev{
			{Name: "sdc1", Path: "/dev/sdc1", Type: "part", FSType: "ext4"}}},
		blockDev{Name: "sdd", Path: "/dev/sdd", Type: "disk", Size: 1 << 30, Children: []blockDev{
			{Name: "sdd1", Path: "/dev/sdd1", Type: "part", FSType: "LVM2_member", Children: []blockDev{
				{Name: "vg-lv", Path: "/dev/mapper/vg-lv", Type: "lvm"}}}}},
		blockDev{Name: "loop7", Path: "/dev/loop7", Type: "loop", Size: 1 << 30},
	)
	out, _ := json.Marshal(r)
	old := lsblkJSON
	lsblkJSON = func(context.Context) ([]byte, error) { return out, nil }
	t.Cleanup(func() { lsblkJSON = old })
}

func TestListDisks(t *testing.T) {
	fakeDisks(t)
	disks, err := ListDisks(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]DiskInfo{}
	for _, d := range disks {
		got[d.DevPath] = d
	}
	if len(disks) != 4 { // zram0 and loop7 are not disks
		t.Fatalf("disks: %+v", disks)
	}
	if d := got["/dev/nvme0n1"]; d.Type != "nvme" || d.Used != "mounted" || d.Model != "Samsung SSD 990 PRO 4TB" {
		t.Fatalf("nvme: %+v", d)
	}
	if d := got["/dev/sdb"]; d.Type != "hdd" || d.Used != "" {
		t.Fatalf("sdb: %+v", d)
	}
	if d := got["/dev/sdc"]; d.Type != "usb" || d.Used != "partitions" {
		t.Fatalf("sdc: %+v", d)
	}
	if d := got["/dev/sdd"]; d.Used != "LVM" {
		t.Fatalf("sdd: %+v", d)
	}
}

func TestDiskOpGuards(t *testing.T) {
	fakeDisks(t)
	m := NewModule()
	ctx := context.Background()
	cases := []struct {
		op   string
		req  DiskOpRequest
		code string
	}{
		{"wipe", DiskOpRequest{Disk: "/dev/nvme0n1", Confirm: "/dev/nvme0n1"}, api.CodeConflict},       // root disk, mounted
		{"wipe", DiskOpRequest{Disk: "/dev/nvme0n1p8", Confirm: "/dev/nvme0n1p8"}, api.CodeBadRequest}, // not a whole disk
		{"wipe", DiskOpRequest{Disk: "/dev/sdb", Confirm: "/dev/sda"}, api.CodeValidation},
		{"wipe", DiskOpRequest{Disk: "/dev/sdd", Confirm: "/dev/sdd"}, api.CodeConflict}, // active LVM
		{"wipe", DiskOpRequest{Disk: "/dev/loop7", Confirm: "/dev/loop7"}, api.CodeBadRequest},
		{"wipe", DiskOpRequest{Disk: "/dev/zram0", Confirm: "/dev/zram0"}, api.CodeConflict}, // active swap
		{"initgpt", DiskOpRequest{Disk: "/dev/sdc", Confirm: "/dev/sdc"}, api.CodeConflict},  // not empty
		{"directory", DiskOpRequest{Disk: "/dev/sdb", Confirm: "/dev/sdb", Name: "Bad Name"}, api.CodeValidation},
		{"format", DiskOpRequest{Disk: "/dev/sdb", Confirm: "/dev/sdb"}, api.CodeNotFound},
		{"wipe", DiskOpRequest{Disk: "/dev/sdx", Confirm: "/dev/sdx"}, api.CodeNotFound},
	}
	for _, c := range cases {
		r := c.req
		if _, err := m.checkDiskOp(ctx, c.op, &r); !api.IsCode(err, c.code) {
			t.Errorf("%s %s: got %v, want %s", c.op, c.req.Disk, err, c.code)
		}
	}
	for _, op := range []string{"wipe", "initgpt"} {
		r := DiskOpRequest{Disk: "/dev/sdb", Confirm: "/dev/sdb"}
		if _, err := m.checkDiskOp(ctx, op, &r); err != nil {
			t.Errorf("%s of unused disk refused: %v", op, err)
		}
	}
	r := DiskOpRequest{Disk: "/dev/sdc", Confirm: "/dev/sdc"}
	if _, err := m.checkDiskOp(ctx, "wipe", &r); err != nil {
		t.Errorf("wipe of an unmounted partitioned disk refused: %v", err)
	}
	m.allowLoop = true
	r = DiskOpRequest{Disk: "/dev/loop7", Confirm: "/dev/loop7"}
	if _, err := m.checkDiskOp(ctx, "wipe", &r); err != nil {
		t.Errorf("loop with allowLoop: %v", err)
	}
}
