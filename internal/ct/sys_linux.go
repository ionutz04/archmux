// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package ct

import (
	"io/fs"
	"os"
	"syscall"
)

// statOwner returns the uid/gid of a FileInfo from os.Stat/Lstat.
func statOwner(fi fs.FileInfo) ([2]int, bool) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return [2]int{}, false
	}
	return [2]int{int(st.Uid), int(st.Gid)}, true
}

// isBlockDevice reports whether fi is a block device.
func isBlockDevice(fi fs.FileInfo) bool {
	return fi.Mode()&fs.ModeDevice != 0 && fi.Mode()&fs.ModeCharDevice == 0
}

// Ownership changes need root. The daemon always runs as root; unit tests
// run unprivileged and skip them.
var canChown = os.Geteuid() == 0

func chown(path string, uid, gid int) error {
	if !canChown {
		return nil
	}
	return os.Chown(path, uid, gid)
}

func rootChown(root *os.Root, name string, uid, gid int) error {
	if !canChown {
		return nil
	}
	return root.Lchown(name, uid, gid)
}
