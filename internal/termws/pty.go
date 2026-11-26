// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package termws

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"time"
	"unsafe"

	"github.com/coder/websocket"
)

// BridgePTY runs argv with env on a new pseudo terminal (own session,
// controlling tty) and bridges it to the WebSocket with this package's
// protocol until either side ends. The process gets SIGHUP, then SIGKILL
// after 2 s, when the WebSocket goes away first.
func BridgePTY(ctx context.Context, c *websocket.Conn, argv, env []string) error {
	master, slave, err := openPTY()
	if err != nil {
		return err
	}
	defer master.Close()
	_ = setWinsize(master, 80, 24)
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = slave, slave, slave
	cmd.Env = env
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
	if err := cmd.Start(); err != nil {
		slave.Close()
		return err
	}
	slave.Close()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	outDone := make(chan struct{})
	go func() {
		done <- cmd.Wait()
		// Let the pty -> ws copy drain what the process wrote before it
		// exited (the master read returns EIO once the slave is closed);
		// cancelling right away would drop the last output. A leftover
		// child holding the slave open is cut off after a short grace.
		select {
		case <-outDone:
		case <-time.After(time.Second):
		}
		cancel()
	}()

	go func() { // pty -> ws
		defer close(outDone)
		buf := make([]byte, 32<<10)
		for {
			n, err := master.Read(buf)
			if n > 0 {
				if _, werr := (Output{Ctx: ctx, Conn: c}).Write(buf[:n]); werr != nil {
					cancel()
					return
				}
			}
			if err != nil {
				cancel()
				return
			}
		}
	}()
	go func() { // ws -> pty
		_ = ReadInput(ctx, c, master, func(cols, rows int) { _ = setWinsize(master, cols, rows) })
		cancel()
	}()
	<-ctx.Done()
	select {
	case <-done:
		return nil
	default:
	}
	_ = cmd.Process.Signal(syscall.SIGHUP)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		_ = cmd.Process.Kill()
		<-done
	}
	return nil
}

func ioctl(fd, req, arg uintptr) error {
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, fd, req, arg); e != 0 {
		return e
	}
	return nil
}

func openPTY() (master, slave *os.File, err error) {
	master, err = os.OpenFile("/dev/ptmx", os.O_RDWR|syscall.O_NOCTTY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, err
	}
	var unlock int32
	if err := ioctl(master.Fd(), syscall.TIOCSPTLCK, uintptr(unsafe.Pointer(&unlock))); err != nil {
		master.Close()
		return nil, nil, err
	}
	var n uint32
	if err := ioctl(master.Fd(), syscall.TIOCGPTN, uintptr(unsafe.Pointer(&n))); err != nil {
		master.Close()
		return nil, nil, err
	}
	slave, err = os.OpenFile(fmt.Sprintf("/dev/pts/%d", n), os.O_RDWR|syscall.O_NOCTTY|syscall.O_CLOEXEC, 0)
	if err != nil {
		master.Close()
		return nil, nil, err
	}
	return master, slave, nil
}

func setWinsize(f *os.File, cols, rows int) error {
	ws := struct{ Row, Col, X, Y uint16 }{uint16(rows), uint16(cols), 0, 0}
	return ioctl(f.Fd(), syscall.TIOCSWINSZ, uintptr(unsafe.Pointer(&ws)))
}
