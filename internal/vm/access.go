// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package vm

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/tasks"
)

// qemuAccess gives the unprivileged QEMU process (qemu.conf "user",
// libvirt-qemu on Arch) search permission on the parent directories of a
// guest's disk images. libvirt's dynamic ownership chowns the image file
// itself on start, but not its parents, and storage "local" lives under
// /var/lib/archmox (0700, systemd-tmpfiles): without this QEMU fails with
// "Cannot access storage file ... (as uid:956, gid:956): Permission denied".
// Every parent directory the QEMU user cannot search gets the POSIX ACL
// entry u:<uid>:x (the same fix as ct.grantTraverse for containers). It
// runs before every start and hot-plug, so it heals a mode reset by
// systemd-tmpfiles, and does nothing when the ACL is already effective.
type qemuAccess struct {
	// confPath is libvirt's qemu.conf; its "user" names the QEMU user.
	confPath string
	// lookupUser resolves a user name or numeric id to uid and gid.
	lookupUser func(name string) (uid, gid int, err error)
	// setfacl adds the ACL entry u:<uid>:x to dir.
	setfacl func(ctx context.Context, uid int, dir string) error
	// hasACL reports whether dir already has an effective u:<uid>:x entry.
	hasACL func(dir string, uid int) bool
}

func newQEMUAccess() *qemuAccess {
	return &qemuAccess{
		confPath:   "/etc/libvirt/qemu.conf",
		lookupUser: lookupUser,
		setfacl: func(ctx context.Context, uid int, dir string) error {
			out, err := exec.CommandContext(ctx, "setfacl", "-m", fmt.Sprintf("u:%d:x", uid), dir).CombinedOutput()
			if err != nil {
				return fmt.Errorf("setfacl -m u:%d:x %s: %v: %s", uid, dir, err, strings.TrimSpace(string(out)))
			}
			return nil
		},
		hasACL: aclGrantsSearch,
	}
}

// qemuUserCandidates are tried, in order, when qemu.conf sets no user:
// libvirt's build-time default differs between distributions.
var qemuUserCandidates = []string{"libvirt-qemu", "qemu"}

// qemuUser returns the uid and gid QEMU runs as. ok is false when they
// cannot be determined.
func (a *qemuAccess) qemuUser() (uid, gid int, name string, ok bool) {
	names := qemuUserCandidates
	if v := qemuConfValue(a.confPath, "user"); v != "" {
		names = []string{v}
	}
	for _, n := range names {
		if uid, gid, err := a.lookupUser(n); err == nil {
			return uid, gid, n, true
		}
	}
	return 0, 0, "", false
}

// qemuConfValue reads a string setting (key = "value") from qemu.conf.
func qemuConfValue(path, key string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	val := ""
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, found := strings.Cut(line, "=")
		if !found || strings.TrimSpace(k) != key {
			continue
		}
		val = strings.Trim(strings.TrimSpace(v), `"`)
	}
	return val
}

// lookupUser accepts a name or a numeric id ("+956" as in qemu.conf).
func lookupUser(name string) (int, int, error) {
	var u *user.User
	var err error
	if id, ok := strings.CutPrefix(name, "+"); ok {
		u, err = user.LookupId(id)
	} else if _, nerr := strconv.Atoi(name); nerr == nil {
		u, err = user.LookupId(name)
	} else {
		u, err = user.Lookup(name)
	}
	if err != nil {
		return 0, 0, err
	}
	uid, err := strconv.Atoi(u.Uid)
	if err != nil {
		return 0, 0, err
	}
	gid, err := strconv.Atoi(u.Gid)
	if err != nil {
		return 0, 0, err
	}
	return uid, gid, nil
}

// grant makes every parent directory of paths searchable by the QEMU user.
// Empty paths and block devices are skipped.
func (a *qemuAccess) grant(ctx context.Context, paths []string, log tasks.Logger) error {
	if a == nil {
		return nil
	}
	uid, gid, name, ok := a.qemuUser()
	if !ok {
		log.Printf("warning: QEMU user unknown (qemu.conf %s); disk directory permissions not checked", a.confPath)
		return nil
	}
	if uid == 0 {
		return nil
	}
	done := map[string]bool{}
	for _, p := range paths {
		if p == "" || strings.HasPrefix(p, "/dev/") || !filepath.IsAbs(p) {
			continue
		}
		for d := filepath.Dir(filepath.Clean(p)); d != "/" && d != "."; d = filepath.Dir(d) {
			if done[d] {
				continue
			}
			done[d] = true
			fi, err := os.Stat(d)
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					continue // libvirt reports the missing file itself
				}
				return err
			}
			if canSearch(fi, uid, gid) || a.hasACL(d, uid) {
				continue
			}
			if err := a.setfacl(ctx, uid, d); err != nil {
				return api.Errorf(500, api.CodeInternal, "let the QEMU user %s (uid %d) reach the disk images: %v", name, uid, err)
			}
			log.Printf("ACL u:%d:x on %s (search permission for the QEMU user %s)", uid, d, name)
		}
	}
	return nil
}

// canSearch evaluates the mode bits only (ACLs are checked separately).
func canSearch(fi os.FileInfo, uid, gid int) bool {
	perm := fi.Mode().Perm()
	if perm&0o001 != 0 {
		return true
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return false
	}
	switch {
	case int(st.Uid) == uid:
		return perm&0o100 != 0
	case int(st.Gid) == gid:
		return perm&0o010 != 0
	}
	return false
}

// POSIX ACL xattr format (linux/posix_acl_xattr.h).
const (
	aclXattr      = "system.posix_acl_access"
	aclXattrV2    = 2
	aclTagUser    = 0x02
	aclTagMask    = 0x10
	aclPermSearch = 0x01
)

// aclGrantsSearch reports whether dir has a named user entry for uid with
// x that the ACL mask does not filter out.
func aclGrantsSearch(dir string, uid int) bool {
	buf := make([]byte, 1024)
	n, err := syscall.Getxattr(dir, aclXattr, buf)
	if err != nil || n < 4 {
		return false
	}
	return parseACLSearch(buf[:n], uid)
}

func parseACLSearch(b []byte, uid int) bool {
	if len(b) < 4 || binary.LittleEndian.Uint32(b) != aclXattrV2 {
		return false
	}
	user, mask, hasMask := false, false, false
	for e := b[4:]; len(e) >= 8; e = e[8:] {
		tag, perm, id := binary.LittleEndian.Uint16(e), binary.LittleEndian.Uint16(e[2:]), binary.LittleEndian.Uint32(e[4:])
		switch tag {
		case aclTagUser:
			if int(id) == uid && perm&aclPermSearch != 0 {
				user = true
			}
		case aclTagMask:
			hasMask, mask = true, perm&aclPermSearch != 0
		}
	}
	return user && (!hasMask || mask)
}

// diskPaths returns the host paths of the file-backed disks of cfg
// (disks, CD-ROM images, the EFI vars disk). Unresolvable volumes are
// skipped: rendering the domain reports them.
func diskPaths(cfg *api.VMConfig, env *renderEnv) []string {
	var out []string
	add := func(dc api.DiskConfig) {
		if src, err := env.resolveDisk(dc); err == nil && !src.Block && src.Path != "" {
			out = append(out, src.Path)
		}
	}
	for _, dc := range cfg.Disks {
		add(dc)
	}
	if cfg.EFIDisk != nil {
		add(*cfg.EFIDisk)
	}
	return out
}

// slogLogger adapts the module logger for code paths without a task log.
type slogLogger struct{ l *slog.Logger }

func (s slogLogger) Printf(format string, args ...any) {
	if s.l != nil {
		s.l.Info(fmt.Sprintf(format, args...))
	}
}
func (slogLogger) Progress(float64) {}
