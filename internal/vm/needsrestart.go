// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package vm

import (
	"errors"
	"os"
	"strconv"
	"strings"
	"syscall"
)

// qemuBinary is the emulator libvirt runs on this host.
const qemuBinary = "/usr/bin/qemu-system-x86_64"

// qemuNeedsRestart implements VM-35 (docs/ARCHITECTURE.md §5.6): the
// running QEMU binary was replaced on disk when /proc/<pid>/exe carries a
// " (deleted)" suffix or points to a different inode than the installed
// binary. When /proc/<pid>/exe is not readable (the daemon runs as a
// libvirt-group user in tests, QEMU as libvirt-qemu), the binary's
// modification time is compared with the process start time instead.
func qemuNeedsRestart(pid int) (bool, error) {
	link := "/proc/" + strconv.Itoa(pid) + "/exe"
	target, err := os.Readlink(link)
	if err == nil {
		if strings.HasSuffix(target, " (deleted)") {
			return true, nil
		}
		exe, err1 := os.Stat(link)
		bin, err2 := os.Stat(qemuBinary)
		if err1 == nil && err2 == nil {
			return !os.SameFile(exe, bin), nil
		}
		return false, nil
	}
	if !errors.Is(err, os.ErrPermission) && !errors.Is(err, syscall.EACCES) {
		return false, err
	}
	start := processStart(pid)
	bin, err := os.Stat(qemuBinary)
	if err != nil || start.IsZero() {
		return false, err
	}
	return bin.ModTime().After(start), nil
}
