// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package backup

// The archmox backup archive (docs/DECISIONS.md 6: native tar.zst first):
//
//	vzdump-<qemu|lxc>-<vmid>-<YYYY_MM_DD-HH_MM_SS>.tar[.zst|.gz|.lzo]
//	  archmox-backup.json        api.BackupManifest (always the first member)
//	  disks/<slot>.qcow2         VM disks (qcow2, sparse), disks/efidisk.raw
//	  tpm.tar                    VM swtpm state (when the VM has a TPM)
//	  volumes/<slot>.tar         CT volumes (rootfs, mpN) with container ids
//
// Everything is plain tar + qcow2 + JSON, so an archive can be inspected
// and restored by hand: `zstd -dc X.tar.zst | tar x`, then
// `qemu-img convert disks/virtio0.qcow2 ...` or `tar xpf volumes/rootfs.tar`.

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"archmox.dev/archmox/internal/api"
)

const manifestName = "archmox-backup.json"

// compressor returns the command that compresses stdin to stdout.
func compressor(c string) ([]string, error) {
	switch c {
	case "", "zstd":
		return []string{"zstd", "-q", "-T0", "-3", "-c"}, nil
	case "gzip":
		if _, err := exec.LookPath("pigz"); err == nil {
			return []string{"pigz", "-c"}, nil
		}
		return []string{"gzip", "-c"}, nil
	case "lzo":
		if _, err := exec.LookPath("lzop"); err != nil {
			return nil, api.Validation(map[string]string{"compress": "lzo needs lzop (pacman -S lzop); use zstd"})
		}
		return []string{"lzop", "-c"}, nil
	case "none":
		return nil, nil
	}
	return nil, api.Validation(map[string]string{"compress": "must be zstd, gzip, lzo or none"})
}

func decompressor(c string) []string {
	switch c {
	case "zstd":
		return []string{"zstd", "-q", "-d", "-c"}
	case "gzip":
		return []string{"gzip", "-d", "-c"}
	case "lzo":
		return []string{"lzop", "-d", "-c"}
	}
	return nil
}

// writeArchive packs stage (manifest + members) into dst, atomically:
// it writes a hidden temporary file next to dst and renames it.
func writeArchive(ctx context.Context, stage string, members []string, dst, compress string) (int64, error) {
	comp, err := compressor(compress)
	if err != nil {
		return 0, err
	}
	tmp := filepath.Join(filepath.Dir(dst), "."+filepath.Base(dst)+".tmp")
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return 0, err
	}
	ok := false
	defer func() {
		f.Close()
		if !ok {
			os.Remove(tmp)
		}
	}()
	args := append([]string{"-C", stage, "-cf", "-", "--sparse", "--numeric-owner", manifestName}, members...)
	tarCmd := exec.CommandContext(ctx, "tar", args...)
	var tarErr, compErr bytes.Buffer
	tarCmd.Stderr = &tarErr
	if comp == nil {
		tarCmd.Stdout = f
		if err := tarCmd.Run(); err != nil {
			return 0, fmt.Errorf("tar: %v: %s", err, strings.TrimSpace(tarErr.String()))
		}
	} else {
		compCmd := exec.CommandContext(ctx, comp[0], comp[1:]...)
		pipe, err := tarCmd.StdoutPipe()
		if err != nil {
			return 0, err
		}
		compCmd.Stdin = pipe
		compCmd.Stdout = f
		compCmd.Stderr = &compErr
		if err := compCmd.Start(); err != nil {
			return 0, err
		}
		if err := tarCmd.Start(); err != nil {
			_ = compCmd.Process.Kill()
			_ = compCmd.Wait()
			return 0, err
		}
		terr := tarCmd.Wait()
		cerr := compCmd.Wait()
		if terr != nil {
			return 0, fmt.Errorf("tar: %v: %s", terr, strings.TrimSpace(tarErr.String()))
		}
		if cerr != nil {
			return 0, fmt.Errorf("%s: %v: %s", comp[0], cerr, strings.TrimSpace(compErr.String()))
		}
	}
	if err := f.Sync(); err != nil {
		return 0, err
	}
	st, err := f.Stat()
	if err != nil {
		return 0, err
	}
	if err := f.Close(); err != nil {
		return 0, err
	}
	if err := os.Rename(tmp, dst); err != nil {
		return 0, err
	}
	ok = true
	return st.Size(), nil
}

// openArchive starts a decompressor for path; the reader yields plain tar.
func openArchive(ctx context.Context, path, compress string) (io.ReadCloser, func() error, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	dc := decompressor(compress)
	if dc == nil {
		return f, func() error { return nil }, nil
	}
	cmd := exec.CommandContext(ctx, dc[0], dc[1:]...)
	cmd.Stdin = f
	var errb bytes.Buffer
	cmd.Stderr = &errb
	out, err := cmd.StdoutPipe()
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	if err := cmd.Start(); err != nil {
		f.Close()
		return nil, nil, err
	}
	wait := func() error {
		defer f.Close()
		if err := cmd.Wait(); err != nil {
			return fmt.Errorf("%s: %v: %s", dc[0], err, strings.TrimSpace(errb.String()))
		}
		return nil
	}
	rc := readCloser{Reader: out, close: func() error {
		_ = out.Close()
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		_ = cmd.Wait()
		return f.Close()
	}}
	return rc, wait, nil
}

type readCloser struct {
	io.Reader
	close func() error
}

func (r readCloser) Close() error { return r.close() }

// ReadManifest reads archmox-backup.json, the first member of an archive.
func ReadManifest(ctx context.Context, path string) (*api.BackupManifest, error) {
	info, ok := ParseArchiveName(path)
	if !ok {
		return nil, api.BadRequest("%s is not an archmox backup archive name", filepath.Base(path))
	}
	r, _, err := openArchive(ctx, path, info.Compress)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	tr := tar.NewReader(r)
	h, err := tr.Next()
	if err != nil {
		return nil, fmt.Errorf("%s: not a tar archive: %w", filepath.Base(path), err)
	}
	if strings.TrimPrefix(h.Name, "./") != manifestName {
		return nil, api.BadRequest("%s: first member is %q, not %s (not an archmox archive)", filepath.Base(path), h.Name, manifestName)
	}
	var m api.BackupManifest
	if err := json.NewDecoder(io.LimitReader(tr, 16<<20)).Decode(&m); err != nil {
		return nil, fmt.Errorf("%s: %w", manifestName, err)
	}
	if m.Version != 1 {
		return nil, api.NotSupported("archive format version %d is not supported", m.Version)
	}
	if (m.Type == api.GuestQEMU) != (m.VM != nil) || (m.Type == api.GuestLXC) != (m.CT != nil) {
		return nil, api.BadRequest("%s: manifest type %q does not match its config", manifestName, m.Type)
	}
	return &m, nil
}

// extractArchive unpacks the archive into dir (GNU tar refuses absolute
// and ".." member names).
func extractArchive(ctx context.Context, path, dir string) error {
	info, ok := ParseArchiveName(path)
	if !ok {
		return api.BadRequest("%s is not an archmox backup archive name", filepath.Base(path))
	}
	r, wait, err := openArchive(ctx, path, info.Compress)
	if err != nil {
		return err
	}
	defer r.Close()
	cmd := exec.CommandContext(ctx, "tar", "-C", dir, "-xf", "-", "--numeric-owner")
	cmd.Stdin = r
	var errb bytes.Buffer
	cmd.Stderr = &errb
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("tar: %v: %s", err, strings.TrimSpace(errb.String()))
	}
	if err := wait(); err != nil && !errors.Is(err, os.ErrClosed) {
		return err
	}
	return nil
}

// writeManifest writes the manifest into the stage directory.
func writeManifest(stage string, m *api.BackupManifest) error {
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(stage, manifestName), b, 0o600)
}
