// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package vm

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"archmox.dev/archmox/internal/api"
)

// Disk slots are Proxmox-like: virtio0..15, scsi0..30, sata0..5, ide0..3,
// unused0..N. The libvirt target dev is derived from the slot
// (virtio3 -> vdd on bus virtio, sata0 -> sda on bus sata) and the slot is
// recovered from the target when parsing, so no extra bookkeeping is needed.
var (
	diskSlotRe = regexp.MustCompile(`^(virtio|scsi|sata|ide|unused)(\d+)$`)
	netSlotRe  = regexp.MustCompile(`^net(\d+)$`)
	serialRe   = regexp.MustCompile(`^serial([0-3])$`)
)

var diskBusMax = map[string]int{"virtio": 16, "scsi": 31, "sata": 6, "ide": 4, "unused": 256}

// SplitDiskSlot returns the bus and index of a slot ("virtio0" -> virtio, 0).
func SplitDiskSlot(slot string) (bus string, idx int, err error) {
	m := diskSlotRe.FindStringSubmatch(slot)
	if m == nil {
		return "", 0, api.BadRequest("invalid disk slot %q", slot)
	}
	idx, _ = strconv.Atoi(m[2])
	if idx >= diskBusMax[m[1]] {
		return "", 0, api.BadRequest("disk slot %q out of range (max %s%d)", slot, m[1], diskBusMax[m[1]]-1)
	}
	return m[1], idx, nil
}

// SlotTarget maps a slot to the libvirt target dev and bus.
func SlotTarget(slot string) (dev, bus string, err error) {
	b, i, err := SplitDiskSlot(slot)
	if err != nil {
		return "", "", err
	}
	switch b {
	case "virtio":
		return "vd" + devLetters(i), "virtio", nil
	case "scsi":
		return "sd" + devLetters(i), "scsi", nil
	case "sata":
		return "sd" + devLetters(i), "sata", nil
	case "ide":
		return "hd" + devLetters(i), "ide", nil
	}
	return "", "", api.BadRequest("slot %q has no device", slot)
}

// TargetSlot is the inverse of SlotTarget. ok=false for buses the model
// does not cover (usb, fdc, ...).
func TargetSlot(dev, bus string) (slot string, ok bool) {
	var prefix string
	switch bus {
	case "virtio":
		prefix = "vd"
	case "scsi", "sata":
		prefix = "sd"
	case "ide":
		prefix = "hd"
	default:
		return "", false
	}
	if !strings.HasPrefix(dev, prefix) {
		return "", false
	}
	i, ok := devIndex(strings.TrimPrefix(dev, prefix))
	if !ok || i >= diskBusMax[bus] {
		return "", false
	}
	return bus + strconv.Itoa(i), true
}

// devLetters: 0 -> a, 25 -> z, 26 -> aa (libvirt's disk naming).
func devLetters(i int) string {
	var s string
	i++
	for i > 0 {
		i--
		s = string(rune('a'+i%26)) + s
		i /= 26
	}
	return s
}

func devIndex(s string) (int, bool) {
	if s == "" {
		return 0, false
	}
	n := 0
	for _, r := range s {
		if r < 'a' || r > 'z' {
			return 0, false
		}
		n = n*26 + int(r-'a') + 1
	}
	return n - 1, true
}

// NetSlotIndex parses "net3" -> 3.
func NetSlotIndex(slot string) (int, error) {
	m := netSlotRe.FindStringSubmatch(slot)
	if m == nil {
		return 0, api.BadRequest("invalid network slot %q", slot)
	}
	i, _ := strconv.Atoi(m[1])
	if i > 31 {
		return 0, api.BadRequest("network slot %q out of range (max net31)", slot)
	}
	return i, nil
}

var busOrder = map[string]int{"ide": 0, "sata": 1, "scsi": 2, "virtio": 3, "unused": 4}

// SortedDiskSlots returns the slots in a stable, bus-grouped order.
func SortedDiskSlots(disks map[string]api.DiskConfig) []string {
	out := make([]string, 0, len(disks))
	for s := range disks {
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool {
		bi, ii, _ := SplitDiskSlot(out[i])
		bj, ij, _ := SplitDiskSlot(out[j])
		if busOrder[bi] != busOrder[bj] {
			return busOrder[bi] < busOrder[bj]
		}
		return ii < ij
	})
	return out
}

// SortedNetSlots returns net slots ordered by index.
func SortedNetSlots(nets map[string]api.NICConfig) []string {
	out := make([]string, 0, len(nets))
	for s := range nets {
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool {
		a, _ := NetSlotIndex(out[i])
		b, _ := NetSlotIndex(out[j])
		return a < b
	})
	return out
}

// nextFreeSlot returns the lowest unused slot on a bus.
func nextFreeSlot(disks map[string]api.DiskConfig, bus string) string {
	// SCSI and SATA share the "sd" target names (scsi0 and sata0 are both
	// sda), so a slot is only free when its target dev is unused too.
	used := map[string]bool{}
	for slot := range disks {
		if dev, _, err := SlotTarget(slot); err == nil {
			used[dev] = true
		}
	}
	for i := 0; i < diskBusMax[bus]; i++ {
		s := fmt.Sprintf("%s%d", bus, i)
		if _, ok := disks[s]; ok {
			continue
		}
		if dev, _, err := SlotTarget(s); err == nil && used[dev] {
			continue
		}
		return s
	}
	return ""
}
