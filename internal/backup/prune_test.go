// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package backup

import (
	"fmt"
	"testing"
	"time"

	"archmox.dev/archmox/internal/api"
)

func TestArchiveName(t *testing.T) {
	at := time.Date(2026, 11, 26, 2, 3, 4, 0, time.Local)
	n := ArchiveName(api.GuestQEMU, 9001, at, "zstd")
	if n != "vzdump-qemu-9001-2026_11_26-02_03_04.tar.zst" {
		t.Fatal(n)
	}
	info, ok := ParseArchiveName("teststore:backup/" + n)
	if !ok || info.VMID != 9001 || info.Type != api.GuestQEMU || !info.Time.Equal(at) || info.Compress != "zstd" {
		t.Fatalf("%+v %v", info, ok)
	}
	if _, ok := ParseArchiveName("vzdump-lxc-9101-2026_11_26-02_03_04.tar"); !ok {
		t.Fatal("uncompressed")
	}
	for _, bad := range []string{"vzdump-qemu-1-2026.tar.zst", "foo.tar.zst", "vzdump-qemu-9001-2026_11_26-02_03_04.vma.zst"} {
		if _, ok := ParseArchiveName(bad); ok {
			t.Errorf("%s parsed", bad)
		}
	}
}

// items builds one backup per given "YYYY-MM-DD HH:MM" for VMID 100.
func items(times ...string) []PruneItem {
	var out []PruneItem
	for _, s := range times {
		tm, err := time.ParseInLocation("2006-01-02 15:04", s, time.Local)
		if err != nil {
			panic(err)
		}
		out = append(out, PruneItem{VolID: ArchiveName(api.GuestQEMU, 100, tm, "zstd"), Type: api.GuestQEMU, VMID: 100, Time: tm})
	}
	return out
}

func kept(res []PruneItem) []string {
	var out []string
	for _, r := range res {
		if r.Mark != MarkRemove {
			out = append(out, r.Time.Format("01-02 15:04")+"/"+r.Mark)
		}
	}
	return out
}

func TestPrune(t *testing.T) {
	week := items("2026-11-26 02:00", "2026-11-25 14:00", "2026-11-25 02:00", "2026-11-24 02:00", "2026-11-23 02:00",
		"2026-11-22 02:00", "2026-11-21 02:00", "2026-11-16 02:00", "2026-11-09 02:00", "2026-10-31 02:00", "2026-09-30 02:00")
	cases := []struct {
		name string
		s    api.PruneSettings
		prot []int // indexes marked protected
		want string
	}{
		{"none keeps all", api.PruneSettings{}, nil, "[11-26 02:00/keep 11-25 14:00/keep 11-25 02:00/keep 11-24 02:00/keep 11-23 02:00/keep 11-22 02:00/keep 11-21 02:00/keep 11-16 02:00/keep 11-09 02:00/keep 10-31 02:00/keep 09-30 02:00/keep]"},
		{"last 2", api.PruneSettings{KeepLast: 2}, nil, "[11-26 02:00/keep 11-25 14:00/keep]"},
		{"daily 3", api.PruneSettings{KeepDaily: 3}, nil, "[11-26 02:00/keep 11-25 14:00/keep 11-24 02:00/keep]"},
		{"last 1 + daily 2", api.PruneSettings{KeepLast: 1, KeepDaily: 2}, nil, "[11-26 02:00/keep 11-25 14:00/keep 11-24 02:00/keep]"},
		{"weekly 3", api.PruneSettings{KeepWeekly: 3}, nil, "[11-26 02:00/keep 11-22 02:00/keep 11-09 02:00/keep]"},
		{"daily 2 + monthly 3", api.PruneSettings{KeepDaily: 2, KeepMonthly: 3}, nil, "[11-26 02:00/keep 11-25 14:00/keep 10-31 02:00/keep 09-30 02:00/keep]"},
		{"protected never counts", api.PruneSettings{KeepLast: 1}, []int{0, 5}, "[11-26 02:00/protected 11-25 14:00/keep 11-22 02:00/protected]"},
		{"yearly 1", api.PruneSettings{KeepYearly: 1}, nil, "[11-26 02:00/keep]"},
	}
	for _, c := range cases {
		in := append([]PruneItem(nil), week...)
		for _, i := range c.prot {
			in[i].Protected = true
		}
		got := fmt.Sprint(kept(Prune(in, c.s)))
		if got != c.want {
			t.Errorf("%s:\n got %s\nwant %s", c.name, got, c.want)
		}
	}
}

func TestPrunePerGuest(t *testing.T) {
	a := items("2026-11-26 02:00", "2026-11-25 02:00")
	b := items("2026-11-26 03:00", "2026-11-25 03:00")
	for i := range b {
		b[i].VMID, b[i].Type = 101, api.GuestLXC
		b[i].VolID = ArchiveName(api.GuestLXC, 101, b[i].Time, "zstd")
	}
	res := Prune(append(a, b...), api.PruneSettings{KeepLast: 1})
	n := 0
	for _, r := range res {
		if r.Mark == MarkKeep {
			n++
		}
	}
	if n != 2 {
		t.Fatalf("want one kept per guest, got %+v", res)
	}
}
