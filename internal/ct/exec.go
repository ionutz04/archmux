// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package ct

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"syscall"
)

// Runner executes host commands (lxc-*, tar, mkfs, ...). Tests replace it
// with a fake that records calls.
type Runner interface {
	Run(ctx context.Context, stdin io.Reader, stdout, stderr io.Writer, name string, args ...string) error
}

// ExecRunner runs real processes.
type ExecRunner struct{}

func (ExecRunner) Run(ctx context.Context, stdin io.Reader, stdout, stderr io.Writer, name string, args ...string) error {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdin = stdin
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	return cmd.Run()
}

// UsernsRunner runs a command as root of a new user namespace whose ids
// 0..Count-1 map to the host range of im. The daemon is root, so the maps
// are written directly (no newuidmap, no /etc/subuid lookup), unlike
// lxc-usernsexec.
//
// That root can't traverse root-only host directories (/var/lib/archmox is
// 0700), so the daemon opens what the command needs: Stdin, and Files, which
// the command sees as /proc/self/fd/3, 4, ... (see usernsFD).
type UsernsRunner interface {
	RunUserns(ctx context.Context, im idMap, uio UsernsIO, name string, args ...string) error
}

// UsernsIO is the stdio and the extra open files of a RunUserns command.
type UsernsIO struct {
	Stdin          io.Reader
	Stdout, Stderr io.Writer
	Files          []*os.File
}

// usernsFD is the path under which a RunUserns command reaches Files[i]. A
// /proc/self/fd link resolves to the open file without walking its parent
// directories, so the namespace's root needs no access to them.
func usernsFD(i int) string { return fmt.Sprintf("/proc/self/fd/%d", 3+i) }

func (ExecRunner) RunUserns(ctx context.Context, im idMap, uio UsernsIO, name string, args ...string) error {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdin = uio.Stdin
	cmd.Stdout = uio.Stdout
	cmd.Stderr = uio.Stderr
	cmd.ExtraFiles = uio.Files
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags:  syscall.CLONE_NEWUSER,
		UidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: im.UIDBase, Size: im.Count}},
		GidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: im.GIDBase, Size: im.Count}},
		Credential:  &syscall.Credential{Uid: 0, Gid: 0},
		// setgroups is needed by tar to restore supplementary owners.
		GidMappingsEnableSetgroups: true,
	}
	return cmd.Run()
}

// output runs a command and returns its stdout. A failure carries the
// trimmed stderr in the error.
func output(ctx context.Context, r Runner, name string, args ...string) (string, error) {
	var out, errb bytes.Buffer
	if err := r.Run(ctx, nil, &out, &errb, name, args...); err != nil {
		msg := strings.TrimSpace(errb.String())
		if msg == "" {
			msg = strings.TrimSpace(out.String())
		}
		if msg != "" {
			return out.String(), fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, lastLines(msg, 5))
		}
		return out.String(), fmt.Errorf("%s %s: %w", name, strings.Join(args, " "), err)
	}
	return out.String(), nil
}

func run(ctx context.Context, r Runner, name string, args ...string) error {
	_, err := output(ctx, r, name, args...)
	return err
}

func lastLines(s string, n int) string {
	lines := strings.Split(s, "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}
