// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package ct

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/tasks"
)

// newVolRe matches the "allocate a new volume" form "<storage>:<sizeGiB>".
var newVolRe = regexp.MustCompile(`^([a-z][a-z0-9_.-]{0,63}):([0-9]+(?:\.[0-9]+)?)$`)

// parseNewVolume returns storage and size in bytes for "<storage>:<GiB>".
func parseNewVolume(s string) (string, int64, bool) {
	m := newVolRe.FindStringSubmatch(s)
	if m == nil {
		return "", 0, false
	}
	gib, err := strconv.ParseFloat(m[2], 64)
	if err != nil || gib < 0 {
		return "", 0, false
	}
	return m[1], int64(gib * (1 << 30)), true
}

// volumeFormat picks the volume format for container content on a storage
// type: directories where the storage has them, raw ext4 images on block
// storages.
func volumeFormat(t api.StorageType) string {
	switch t {
	case api.StorageLVMThin:
		return "raw"
	default:
		return "subvol"
	}
}

// allocVolume creates a new rootfs/mount point volume and formats it
// (ext4 for image and block volumes). uid/gid own the volume's root.
func (m *Module) allocVolume(ctx context.Context, vmid api.VMID, storageID string, size int64, uid, gid int, log tasks.Logger) (string, volSpec, error) {
	sc, err := m.Storage.Get(ctx, storageID)
	if err != nil {
		return "", volSpec{}, err
	}
	if !hasContent(sc.Content, api.ContentRootdir) {
		return "", volSpec{}, api.BadRequest("storage %s does not allow content rootdir", storageID)
	}
	format := volumeFormat(sc.Type)
	if format == "raw" && size <= 0 {
		return "", volSpec{}, api.BadRequest("a size is required on %s storage %s", sc.Type, storageID)
	}
	volid, err := m.Storage.Alloc(ctx, storageID, vmid, "", size, format)
	if err != nil {
		return "", volSpec{}, err
	}
	log.Printf("allocated %s (%s, %s)", volid, format, humanBytes(size))
	v, err := m.resolveVolume(ctx, volid)
	if err != nil {
		_ = m.Storage.Free(ctx, volid)
		return "", volSpec{}, err
	}
	switch v.Kind {
	case kindDir:
		err = chown(v.Path, uid, gid)
		if err == nil {
			err = os.Chmod(v.Path, 0o755)
		}
	default:
		log.Printf("formatting %s as ext4", v.Path)
		err = run(ctx, m.lxc.Run, "mkfs.ext4", "-F", "-q", "-E", fmt.Sprintf("root_owner=%d:%d", uid, gid), v.Path)
	}
	if err != nil {
		_ = m.Storage.Free(ctx, volid)
		return "", volSpec{}, err
	}
	return volid, v, nil
}

func hasContent(cs []api.ContentType, c api.ContentType) bool {
	for _, x := range cs {
		if x == c {
			return true
		}
	}
	return false
}

// withRootfs makes the rootfs available as a directory for fn (mounting
// image and block volumes on a temporary directory).
func (m *Module) withRootfs(ctx context.Context, v volSpec, fn func(dir string) error) error {
	if v.Kind == kindDir {
		return fn(v.Path)
	}
	m.rootfsMu.Lock()
	defer m.rootfsMu.Unlock()
	dir, err := os.MkdirTemp("", "archmox-ct-rootfs-")
	if err != nil {
		return err
	}
	defer os.Remove(dir)
	args := []string{v.Path, dir}
	if v.Kind == kindLoop {
		args = []string{"-o", "loop", v.Path, dir}
	}
	if err := run(ctx, m.lxc.Run, "mount", args...); err != nil {
		return err
	}
	ferr := fn(dir)
	uerr := run(context.WithoutCancel(ctx), m.lxc.Run, "umount", dir)
	if ferr != nil {
		return ferr
	}
	return uerr
}

// extractTemplate unpacks a rootfs tarball into dir. For unprivileged
// containers tar runs as root of a new user namespace with the CT's id
// mapping, so file owners and capabilities come out shifted. That root can't
// traverse root-only directories such as /var/lib/archmox (storage "local"),
// so the daemon opens the tarball (tar reads it from stdin, with the
// decompressor named explicitly: tar can't detect it on a pipe) and the
// target directory (passed as an open file, see UsernsIO).
func (m *Module) extractTemplate(ctx context.Context, tmpl, dir string, im *idMap) error {
	opts := []string{"-C", dir, "--numeric-owner", "--xattrs",
		"--xattrs-include=user.*", "--xattrs-include=security.capability", "--exclude=./dev/*"}
	if im == nil {
		return run(ctx, m.lxc.Run, "tar", append([]string{"xpf", tmpl}, opts...)...)
	}
	ur, ok := m.lxc.Run.(UsernsRunner)
	if !ok {
		return fmt.Errorf("runner can't run commands in a user namespace")
	}
	f, err := os.Open(tmpl)
	if err != nil {
		return err
	}
	defer f.Close()
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	args := []string{"xpf", "-"}
	if z := tarDecompressFlag(tmpl); z != "" {
		args = append(args, z)
	}
	opts[1] = usernsFD(0)
	var out, errb strings.Builder
	if err := ur.RunUserns(ctx, *im, UsernsIO{Stdin: f, Stdout: &out, Stderr: &errb, Files: []*os.File{d}}, "tar", append(args, opts...)...); err != nil {
		return fmt.Errorf("tar (in user namespace %d:%d): %w: %s", im.UIDBase, im.GIDBase, err, lastLines(strings.TrimSpace(errb.String()), 5))
	}
	return nil
}

// grantTraverse lets an unprivileged container's root (a host uid with no
// rights of its own) reach its rootfs and mount point sources: lxc-start
// opens them inside the user namespace, and a storage under a root-only
// directory (storage "local" in /var/lib/archmox, 0700) is otherwise out of
// reach ("dir_mount: Permission denied"). Every parent directory without
// search permission for others gets a POSIX ACL entry u:<uid>:x (the same
// fix LXC suggests). It runs before every start, so it heals a mode reset
// by systemd-tmpfiles.
func (m *Module) grantTraverse(ctx context.Context, in renderInput, log tasks.Logger) error {
	uid := in.IDMap.UIDBase
	paths := []string{in.RootFS.Path}
	for _, mp := range in.Mounts {
		if mp.Kind == kindDir {
			paths = append(paths, mp.Source)
		}
	}
	done := map[string]bool{}
	for _, p := range paths {
		for d := filepath.Dir(filepath.Clean(p)); d != "/" && d != "."; d = filepath.Dir(d) {
			if done[d] {
				continue
			}
			done[d] = true
			fi, err := os.Stat(d)
			if err != nil {
				return err
			}
			st, ok := fi.Sys().(*syscall.Stat_t)
			if fi.Mode().Perm()&0o001 != 0 || (ok && int(st.Uid) == uid && fi.Mode().Perm()&0o100 != 0) {
				continue
			}
			if err := run(ctx, m.lxc.Run, "setfacl", "-m", fmt.Sprintf("u:%d:x", uid), d); err != nil {
				return fmt.Errorf("let the container's root (uid %d) reach its storage: %w", uid, err)
			}
			log.Printf("ACL u:%d:x on %s (search permission for the container's root)", uid, d)
		}
	}
	return nil
}

// tarDecompressFlag is GNU tar's decompression option for an archive name.
func tarDecompressFlag(name string) string {
	n := strings.ToLower(name)
	switch {
	case strings.HasSuffix(n, ".xz"), strings.HasSuffix(n, ".txz"):
		return "--xz"
	case strings.HasSuffix(n, ".gz"), strings.HasSuffix(n, ".tgz"):
		return "--gzip"
	case strings.HasSuffix(n, ".zst"), strings.HasSuffix(n, ".tzst"):
		return "--zstd"
	case strings.HasSuffix(n, ".bz2"), strings.HasSuffix(n, ".tbz2"):
		return "--bzip2"
	case strings.HasSuffix(n, ".lz4"):
		return "--use-compress-program=lz4"
	}
	return ""
}

// hashPassword returns a SHA-512 crypt(3) hash (openssl passwd -6).
func (m *Module) hashPassword(ctx context.Context, pw string) (string, error) {
	var out, errb strings.Builder
	if err := m.lxc.Run.Run(ctx, strings.NewReader(pw+"\n"), &out, &errb, "openssl", "passwd", "-6", "-stdin"); err != nil {
		return "", fmt.Errorf("openssl passwd: %w: %s", err, strings.TrimSpace(errb.String()))
	}
	h := strings.TrimSpace(out.String())
	if !strings.HasPrefix(h, "$6$") {
		return "", fmt.Errorf("openssl passwd returned an unexpected hash")
	}
	return h, nil
}

func humanBytes(n int64) string {
	switch {
	case n <= 0:
		return "no size limit"
	case n%(1<<30) == 0:
		return fmt.Sprintf("%dG", n>>30)
	case n%(1<<20) == 0:
		return fmt.Sprintf("%dM", n>>20)
	}
	return fmt.Sprintf("%dB", n)
}
