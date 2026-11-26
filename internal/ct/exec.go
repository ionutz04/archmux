// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package ct

import (
	"bytes"
	"context"
	"fmt"
	"io"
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
type UsernsRunner interface {
	RunUserns(ctx context.Context, im idMap, stdin io.Reader, stdout, stderr io.Writer, name string, args ...string) error
}

func (ExecRunner) RunUserns(ctx context.Context, im idMap, stdin io.Reader, stdout, stderr io.Writer, name string, args ...string) error {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdin = stdin
	cmd.Stdout = stdout
	cmd.Stderr = stderr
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
