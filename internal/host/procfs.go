// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package host

import (
	"bufio"
	"bytes"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// ProcFS reads host metrics. Root is "/" in production; tests point it at
// a fixture tree.
type ProcFS struct{ Root string }

func (p ProcFS) path(s string) string { return filepath.Join(p.Root, s) }

func (p ProcFS) read(s string) ([]byte, error) { return os.ReadFile(p.path(s)) }

// cpuTimes returns total and idle jiffies from the aggregate "cpu" line.
func (p ProcFS) cpuTimes() (total, idle uint64, err error) {
	b, err := p.read("proc/stat")
	if err != nil {
		return 0, 0, err
	}
	line, _, _ := bytes.Cut(b, []byte("\n"))
	f := strings.Fields(string(line))
	if len(f) < 5 || f[0] != "cpu" {
		return 0, 0, os.ErrInvalid
	}
	for i, s := range f[1:] {
		v, _ := strconv.ParseUint(s, 10, 64)
		if i == 7 || i == 8 { // guest, guest_nice are already in user/nice
			continue
		}
		total += v
		if i == 3 || i == 4 { // idle, iowait
			idle += v
		}
	}
	return total, idle, nil
}

// memInfo returns (total, used) bytes; used = total - available.
func (p ProcFS) memInfo() (total, used, swapTotal, swapUsed int64, err error) {
	b, err := p.read("proc/meminfo")
	if err != nil {
		return
	}
	vals := map[string]int64{}
	sc := bufio.NewScanner(bytes.NewReader(b))
	for sc.Scan() {
		k, rest, ok := strings.Cut(sc.Text(), ":")
		if !ok {
			continue
		}
		f := strings.Fields(rest)
		if len(f) == 0 {
			continue
		}
		v, _ := strconv.ParseInt(f[0], 10, 64)
		vals[k] = v * 1024
	}
	total = vals["MemTotal"]
	used = total - vals["MemAvailable"]
	swapTotal = vals["SwapTotal"]
	swapUsed = swapTotal - vals["SwapFree"]
	return
}

func (p ProcFS) uptime() int64 {
	b, err := p.read("proc/uptime")
	if err != nil {
		return 0
	}
	f := strings.Fields(string(b))
	if len(f) == 0 {
		return 0
	}
	v, _ := strconv.ParseFloat(f[0], 64)
	return int64(v)
}

func (p ProcFS) loadavg() float64 {
	b, err := p.read("proc/loadavg")
	if err != nil {
		return 0
	}
	f := strings.Fields(string(b))
	if len(f) == 0 {
		return 0
	}
	v, _ := strconv.ParseFloat(f[0], 64)
	return v
}

func (p ProcFS) kernel() string {
	b, err := p.read("proc/sys/kernel/osrelease")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// netBytes sums rx/tx bytes over physical-ish interfaces (not lo, not
// tap/veth/vnet guest ports, which are accounted to guests).
func (p ProcFS) netBytes() (rx, tx uint64) {
	b, err := p.read("proc/net/dev")
	if err != nil {
		return 0, 0
	}
	sc := bufio.NewScanner(bytes.NewReader(b))
	for sc.Scan() {
		name, rest, ok := strings.Cut(sc.Text(), ":")
		if !ok {
			continue
		}
		name = strings.TrimSpace(name)
		if name == "lo" || strings.HasPrefix(name, "tap") || strings.HasPrefix(name, "veth") || strings.HasPrefix(name, "vnet") || strings.HasPrefix(name, "fwpr") {
			continue
		}
		f := strings.Fields(rest)
		if len(f) < 9 {
			continue
		}
		r, _ := strconv.ParseUint(f[0], 10, 64)
		t, _ := strconv.ParseUint(f[8], 10, 64)
		rx += r
		tx += t
	}
	return rx, tx
}

// diskBytes sums read/written bytes over whole block devices (no
// partitions, loop or dm devices to avoid double counting).
func (p ProcFS) diskBytes() (rd, wr uint64) {
	b, err := p.read("proc/diskstats")
	if err != nil {
		return 0, 0
	}
	sc := bufio.NewScanner(bytes.NewReader(b))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) < 10 {
			continue
		}
		name := f[2]
		if strings.HasPrefix(name, "loop") || strings.HasPrefix(name, "dm-") || strings.HasPrefix(name, "ram") || strings.HasPrefix(name, "zram") {
			continue
		}
		if _, err := os.Stat(p.path("sys/block/" + name)); err != nil {
			continue // partition
		}
		r, _ := strconv.ParseUint(f[5], 10, 64)
		w, _ := strconv.ParseUint(f[9], 10, 64)
		rd += r * 512
		wr += w * 512
	}
	return rd, wr
}

// fsUsage returns (total, used) bytes of the filesystem holding path.
func fsUsage(path string) (int64, int64) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, 0
	}
	total := int64(st.Blocks) * st.Bsize
	free := int64(st.Bavail) * st.Bsize
	return total, total - free
}
