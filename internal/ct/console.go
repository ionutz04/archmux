// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package ct

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"github.com/coder/websocket"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/server"
)

// ---------------------------------------------------------------- tickets

const ticketTTL = 60 * time.Second

type consoleTicket struct {
	user    string
	vmid    api.VMID
	mode    string
	expires time.Time
}

// ticketStore holds one-time console tickets bound to principal and vmid.
// They are node-local: the ticket and WebSocket routes are both NodeLocal,
// so both requests reach the node that runs the CT.
type ticketStore struct {
	mu sync.Mutex
	m  map[string]consoleTicket
}

func newTicketStore() *ticketStore { return &ticketStore{m: map[string]consoleTicket{}} }

func (s *ticketStore) issue(user string, vmid api.VMID, mode string) string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	tok := "CT:" + base64.RawURLEncoding.EncodeToString(b)
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	for k, t := range s.m {
		if now.After(t.expires) {
			delete(s.m, k)
		}
	}
	s.m[tok] = consoleTicket{user: user, vmid: vmid, mode: mode, expires: now.Add(ticketTTL)}
	return tok
}

// redeem consumes a ticket (one-time use).
func (s *ticketStore) redeem(tok, user string, vmid api.VMID) (consoleTicket, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.m[tok]
	if !ok {
		return t, false
	}
	delete(s.m, tok)
	if time.Now().After(t.expires) || t.user != user || t.vmid != vmid {
		return t, false
	}
	return t, true
}

// ConsoleTicketResponse is the OpenAPI ConsoleTicket response.
type ConsoleTicketResponse struct {
	Ticket string `json:"ticket"`
	Port   int    `json:"port"`
	WSPath string `json:"ws_path"`
	User   string `json:"user"`
}

func (m *Module) consoleTicket(r *server.Request) (any, error) {
	vmid, err := r.VMID()
	if err != nil {
		return nil, err
	}
	var req struct {
		Mode string `json:"mode,omitempty"`
	}
	if r.HTTP.ContentLength != 0 {
		if err := r.Decode(&req); err != nil {
			return nil, err
		}
	}
	switch req.Mode {
	case "":
		req.Mode = "console"
	case "console", "shell":
	default:
		return nil, api.Validation(map[string]string{"mode": "console or shell"})
	}
	if _, _, err := m.loadCT(r.Context(), vmid); err != nil {
		return nil, err
	}
	tok := m.tickets.issue(r.Principal.ID(), vmid, req.Mode)
	return ConsoleTicketResponse{
		Ticket: tok,
		WSPath: fmt.Sprintf("%s/nodes/%s/lxc/%d/termproxy/ws?vncticket=%s", server.Prefix, m.node, vmid, url.QueryEscape(tok)),
		User:   r.Principal.ID(),
	}, nil
}

// consoleArgv is the command bridged to the terminal.
func (m *Module) consoleArgv(vmid api.VMID, mode string) []string {
	id := vmid.String()
	if mode == "shell" {
		return []string{"lxc-attach", "-n", id, "-P", m.lxc.Path, "--clear-env",
			"--set-var", "TERM=xterm-256color", "--set-var", "HOME=/root",
			"--set-var", "PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin", "--",
			"/bin/sh", "-c", "if [ -x /bin/bash ]; then exec /bin/bash -l; else exec /bin/sh -l; fi"}
	}
	// tty 0 is the console; the escape sequence is Ctrl-a q (ignored by the UI).
	return []string{"lxc-console", "-n", id, "-P", m.lxc.Path, "-t", "0"}
}

func (m *Module) consoleWS(r *server.Request) (any, error) {
	fail := func(status int, msg string) (any, error) {
		r.W.Header().Set("Content-Type", "text/plain")
		r.W.WriteHeader(status)
		_, _ = r.W.Write([]byte(msg + "\n"))
		return nil, errors.New(msg)
	}
	if err := m.ready(); err != nil {
		return fail(503, err.Error())
	}
	vmid, err := r.VMID()
	if err != nil {
		return fail(400, err.Error())
	}
	t, ok := m.tickets.redeem(r.HTTP.URL.Query().Get("vncticket"), r.Principal.ID(), vmid)
	if !ok {
		return fail(403, "invalid or expired console ticket")
	}
	in, err := m.lxc.info(r.Context(), vmid)
	if err != nil || in.State != "RUNNING" {
		return fail(409, fmt.Sprintf("CT %d is not running", vmid))
	}
	c, err := websocket.Accept(r.W, r.HTTP, &websocket.AcceptOptions{Subprotocols: []string{"binary"}})
	if err != nil {
		return nil, err
	}
	c.SetReadLimit(1 << 20)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	err = bridgePTY(ctx, c, m.consoleArgv(vmid, t.mode))
	if err != nil {
		_ = c.Close(websocket.StatusInternalError, truncate(err.Error(), 120))
	} else {
		_ = c.Close(websocket.StatusNormalClosure, "")
	}
	return nil, err
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

// bridgePTY runs argv on a new pty and pipes it to the WebSocket using the
// termproxy protocol (see package doc).
func bridgePTY(ctx context.Context, c *websocket.Conn, argv []string) error {
	master, slave, err := openPTY()
	if err != nil {
		return err
	}
	defer master.Close()
	_ = setWinsize(master, 80, 24)
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = slave, slave, slave
	cmd.Env = []string{"TERM=xterm-256color", "PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
	if err := cmd.Start(); err != nil {
		slave.Close()
		return err
	}
	slave.Close()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait(); cancel() }()

	// pty -> ws
	go func() {
		buf := make([]byte, 32<<10)
		for {
			n, err := master.Read(buf)
			if n > 0 {
				if werr := c.Write(ctx, websocket.MessageBinary, buf[:n]); werr != nil {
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
	// ws -> pty
	go func() {
		for {
			_, data, err := c.Read(ctx)
			if err != nil {
				cancel()
				return
			}
			if err := handleClientMsg(master, data); err != nil {
				cancel()
				return
			}
		}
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

// handleClientMsg interprets "0:<len>:<data>", "1:<cols>:<rows>:" and "2".
func handleClientMsg(master *os.File, msg []byte) error {
	s := string(msg)
	switch {
	case strings.HasPrefix(s, "0:"):
		rest := s[2:]
		i := strings.IndexByte(rest, ':')
		if i < 0 {
			return errors.New("bad input message")
		}
		n, err := strconv.Atoi(rest[:i])
		data := rest[i+1:]
		if err != nil || n < 0 || n > len(data) {
			return errors.New("bad input length")
		}
		_, err = master.Write([]byte(data[:n]))
		return err
	case strings.HasPrefix(s, "1:"):
		f := strings.Split(s[2:], ":")
		if len(f) < 2 {
			return nil
		}
		cols, err1 := strconv.Atoi(f[0])
		rows, err2 := strconv.Atoi(f[1])
		if err1 == nil && err2 == nil && cols > 0 && rows > 0 && cols < 10000 && rows < 10000 {
			_ = setWinsize(master, cols, rows)
		}
		return nil
	case s == "2":
		return nil
	}
	return nil
}

// ---------------------------------------------------------------- pty

func ioctl(fd, req, arg uintptr) error {
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, fd, req, arg); e != 0 {
		return e
	}
	return nil
}

// openPTY allocates a pseudo terminal pair (posix_openpt/unlockpt/ptsname).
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
