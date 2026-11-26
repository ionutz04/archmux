// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package ct

import (
	"bufio"
	"bytes"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
)

// Unprivileged containers map container uid/gid 0..65535 to a host range
// owned by root in /etc/subuid and /etc/subgid (lxc.idmap). If root has no
// range, archmox appends one that overlaps no existing entry (the first
// 65536-aligned block at or above 100000 that is free). Existing entries
// are never changed.

const idMapCount = 65536

type subIDRange struct {
	Owner       string
	Start, Size int
}

func parseSubID(data []byte) []subIDRange {
	var out []subIDRange
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		f := strings.Split(strings.TrimSpace(sc.Text()), ":")
		if len(f) != 3 || strings.HasPrefix(f[0], "#") {
			continue
		}
		start, err1 := strconv.Atoi(f[1])
		size, err2 := strconv.Atoi(f[2])
		if err1 != nil || err2 != nil || size <= 0 {
			continue
		}
		out = append(out, subIDRange{Owner: f[0], Start: start, Size: size})
	}
	return out
}

// rootRange returns root's first range of at least idMapCount ids.
func rootRange(rs []subIDRange) (int, bool) {
	for _, r := range rs {
		if (r.Owner == "root" || r.Owner == "0") && r.Size >= idMapCount {
			return r.Start, true
		}
	}
	return 0, false
}

// freeRange picks a 65536-aligned start >= 100000 that overlaps no range.
func freeRange(rs []subIDRange) int {
	start := 2 * idMapCount // 131072: first aligned block above 100000
	for {
		ok := true
		for _, r := range rs {
			if start < r.Start+r.Size && r.Start < start+idMapCount {
				ok = false
				break
			}
		}
		if ok {
			return start
		}
		start += idMapCount
	}
}

// subIDs manages root's ranges in /etc/subuid and /etc/subgid.
type subIDs struct {
	UIDFile, GIDFile string
	mu               sync.Mutex
}

// Ensure returns root's uid and gid base, adding ranges when missing.
func (s *subIDs) Ensure() (idMap, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	uid, err := ensureFile(s.UIDFile)
	if err != nil {
		return idMap{}, err
	}
	gid, err := ensureFile(s.GIDFile)
	if err != nil {
		return idMap{}, err
	}
	return idMap{UIDBase: uid, GIDBase: gid, Count: idMapCount}, nil
}

// Lookup returns root's ranges without changing anything.
func (s *subIDs) Lookup() (idMap, bool) {
	u, err1 := os.ReadFile(s.UIDFile)
	g, err2 := os.ReadFile(s.GIDFile)
	if err1 != nil || err2 != nil {
		return idMap{}, false
	}
	ub, ok1 := rootRange(parseSubID(u))
	gb, ok2 := rootRange(parseSubID(g))
	if !ok1 || !ok2 {
		return idMap{}, false
	}
	return idMap{UIDBase: ub, GIDBase: gb, Count: idMapCount}, true
}

func ensureFile(path string) (int, error) {
	data, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return 0, err
	}
	rs := parseSubID(data)
	if base, ok := rootRange(rs); ok {
		return base, nil
	}
	base := freeRange(rs)
	line := fmt.Sprintf("root:%d:%d\n", base, idMapCount)
	if len(data) > 0 && !bytes.HasSuffix(data, []byte("\n")) {
		line = "\n" + line
	}
	// Append in place: archmoxd runs with ProtectSystem=full, where only the
	// files /etc/subuid and /etc/subgid are writable, not /etc itself, so a
	// temp file + rename fails with "read-only file system" (found live on
	// the first container create). An append never truncates the file.
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o644)
	if err != nil {
		return 0, err
	}
	if _, err := f.WriteString(line); err != nil {
		f.Close()
		return 0, err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return 0, err
	}
	return base, f.Close()
}
