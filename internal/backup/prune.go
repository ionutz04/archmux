// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package backup

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"archmox.dev/archmox/internal/api"
)

// Archive names follow vzdump: vzdump-<qemu|lxc>-<vmid>-<YYYY_MM_DD-HH_MM_SS>.tar[.zst|.gz|.lzo]
// (local time of the node that wrote it).
var archiveRe = regexp.MustCompile(`^vzdump-(qemu|lxc)-([0-9]+)-([0-9]{4}_[0-9]{2}_[0-9]{2}-[0-9]{2}_[0-9]{2}_[0-9]{2})\.tar(\.zst|\.gz|\.lzo)?$`)

const archiveTimeLayout = "2006_01_02-15_04_05"

// ArchiveName returns the file name of a new archive.
func ArchiveName(t api.GuestType, vmid api.VMID, at time.Time, compress string) string {
	return fmt.Sprintf("vzdump-%s-%d-%s.tar%s", t, vmid, at.Format(archiveTimeLayout), compressExt(compress))
}

func compressExt(c string) string {
	switch c {
	case "zstd", "":
		return ".zst"
	case "gzip":
		return ".gz"
	case "lzo":
		return ".lzo"
	}
	return ""
}

// ArchiveInfo is what an archive's file name says.
type ArchiveInfo struct {
	Type     api.GuestType
	VMID     api.VMID
	Time     time.Time
	Compress string // zstd gzip lzo none
}

// ParseArchiveName parses a vzdump archive file name (base name or volid).
func ParseArchiveName(name string) (ArchiveInfo, bool) {
	if i := strings.LastIndexByte(name, '/'); i >= 0 {
		name = name[i+1:]
	}
	if i := strings.LastIndexByte(name, ':'); i >= 0 {
		name = name[i+1:]
	}
	m := archiveRe.FindStringSubmatch(name)
	if m == nil {
		return ArchiveInfo{}, false
	}
	vmid, _ := strconv.Atoi(m[2])
	t, err := time.ParseInLocation(archiveTimeLayout, m[3], time.Local)
	if err != nil {
		return ArchiveInfo{}, false
	}
	c := map[string]string{".zst": "zstd", ".gz": "gzip", ".lzo": "lzo", "": "none"}[m[4]]
	return ArchiveInfo{Type: api.GuestType(m[1]), VMID: api.VMID(vmid), Time: t, Compress: c}, true
}

// Prune marks.
const (
	MarkKeep      = "keep"
	MarkRemove    = "remove"
	MarkProtected = "protected"
)

// PruneItem is one backup considered by Prune.
type PruneItem struct {
	VolID     string        `json:"volid"`
	Type      api.GuestType `json:"-"`
	VMID      api.VMID      `json:"-"`
	Time      time.Time     `json:"-"`
	Protected bool          `json:"-"`
	Mark      string        `json:"mark"`
}

// PruneEmpty reports whether no keep option is set (Prune then keeps all).
func PruneEmpty(s api.PruneSettings) bool {
	return s.KeepLast <= 0 && s.KeepHourly <= 0 && s.KeepDaily <= 0 && s.KeepWeekly <= 0 && s.KeepMonthly <= 0 && s.KeepYearly <= 0
}

// Prune marks every item keep, remove or protected with the Proxmox
// Backup Server algorithm, separately per guest (type + VMID): items are
// visited newest first; keep-last keeps the newest N; each other option
// keeps the newest item of each of the latest N periods (hour, day, ISO
// week, month, year) that no earlier option already covered. Protected
// items are never removed and do not count. No option set = keep all.
func Prune(items []PruneItem, s api.PruneSettings) []PruneItem {
	out := append([]PruneItem(nil), items...)
	groups := map[string][]int{}
	for i, it := range out {
		k := fmt.Sprintf("%s/%d", it.Type, it.VMID)
		groups[k] = append(groups[k], i)
	}
	for _, idx := range groups {
		sort.Slice(idx, func(a, b int) bool { return out[idx[a]].Time.After(out[idx[b]].Time) })
		mark := map[int]string{}
		for _, i := range idx {
			if out[i].Protected {
				mark[i] = MarkProtected
			}
		}
		if PruneEmpty(s) {
			for _, i := range idx {
				if mark[i] == "" {
					mark[i] = MarkKeep
				}
			}
		} else {
			sel := func(keep int, id func(PruneItem) string) {
				if keep <= 0 {
					return
				}
				already := map[string]bool{}
				for _, i := range idx {
					if mark[i] == MarkKeep {
						already[id(out[i])] = true
					}
				}
				incl := map[string]bool{}
				for _, i := range idx {
					if mark[i] != "" {
						continue
					}
					k := id(out[i])
					if already[k] || incl[k] {
						continue
					}
					if len(incl) >= keep {
						break
					}
					incl[k] = true
					mark[i] = MarkKeep
				}
			}
			sel(s.KeepLast, func(p PruneItem) string { return p.VolID })
			sel(s.KeepHourly, func(p PruneItem) string { return p.Time.Format("2006-01-02T15") })
			sel(s.KeepDaily, func(p PruneItem) string { return p.Time.Format("2006-01-02") })
			sel(s.KeepWeekly, func(p PruneItem) string { y, w := p.Time.ISOWeek(); return fmt.Sprintf("%d-W%02d", y, w) })
			sel(s.KeepMonthly, func(p PruneItem) string { return p.Time.Format("2006-01") })
			sel(s.KeepYearly, func(p PruneItem) string { return p.Time.Format("2006") })
		}
		for _, i := range idx {
			if mark[i] == "" {
				mark[i] = MarkRemove
			}
			out[i].Mark = mark[i]
		}
	}
	sort.SliceStable(out, func(a, b int) bool {
		if out[a].VMID != out[b].VMID {
			return out[a].VMID < out[b].VMID
		}
		return out[a].Time.After(out[b].Time)
	})
	return out
}
