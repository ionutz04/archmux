// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package host

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/auth"
	"archmox.dev/archmox/internal/server"
	"archmox.dev/archmox/internal/termws"
)

// Host shell (docs/ARCHITECTURE.md §5.4): POST .../termproxy returns a
// one-time ticket (60 s, bound to the principal and the unix user decided
// at issue time); GET .../termproxy/ws?vncticket=... bridges `login -f
// <user>` on a pty using the termws protocol. Only PAM realm users get a
// shell, as themselves; root@pam gets root. Tokens and Tailscale
// principals are refused (they have no unix account). Sys.Console on
// /nodes/{node} is required both for the ticket and at the WebSocket.

const shellTicketTTL = 60 * time.Second

type shellTicket struct {
	principal string
	unixUser  string
	expires   time.Time
}

type shellTickets struct {
	mu sync.Mutex
	m  map[string]shellTicket
}

func (s *shellTickets) issue(principal, unixUser string) string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	tok := "SHELL:" + base64.RawURLEncoding.EncodeToString(b)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.m == nil {
		s.m = map[string]shellTicket{}
	}
	now := time.Now()
	for k, t := range s.m {
		if now.After(t.expires) {
			delete(s.m, k)
		}
	}
	s.m[tok] = shellTicket{principal: principal, unixUser: unixUser, expires: now.Add(shellTicketTTL)}
	return tok
}

// redeem consumes a ticket; it is gone after the first attempt.
func (s *shellTickets) redeem(tok, principal string) (shellTicket, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.m[tok]
	if !ok {
		return t, false
	}
	delete(s.m, tok)
	if time.Now().After(t.expires) || t.principal != principal {
		return t, false
	}
	return t, true
}

// shellUser maps a principal to the unix account of its shell.
func (m *Module) shellUser(p auth.Principal) (string, error) {
	if p.TokenID != "" {
		return "", api.Forbidden("the host shell is not available to API tokens")
	}
	i := strings.LastIndexByte(p.UserID, '@')
	if i <= 0 || p.UserID[i+1:] != "pam" {
		return "", api.Forbidden("the host shell needs a PAM user (log in with the pam realm); %s has no unix account", p.UserID)
	}
	name := p.UserID[:i]
	if p.IsRoot() {
		return "root", nil
	}
	u, err := m.LookupUser(name)
	if err != nil {
		return "", api.Forbidden("no unix account %q for %s", name, p.UserID)
	}
	if u.Uid == "0" {
		return "", api.Forbidden("only root@pam may open a root shell")
	}
	return u.Username, nil
}

func (m *Module) shellTicket(r *server.Request) (any, error) {
	unixUser, err := m.shellUser(r.Principal)
	if err != nil {
		return nil, err
	}
	return struct {
		Ticket string `json:"ticket"`
		Port   int    `json:"port"`
		WSPath string `json:"ws_path"`
		User   string `json:"user"`
	}{
		Ticket: m.tickets.issue(r.Principal.ID(), unixUser),
		WSPath: server.Prefix + "/nodes/" + m.deps.Node + "/termproxy/ws",
		User:   r.Principal.ID(),
	}, nil
}

func (m *Module) shellWS(r *server.Request) (any, error) {
	fail := func(status int, msg string) (any, error) {
		r.W.Header().Set("Content-Type", "text/plain")
		r.W.WriteHeader(status)
		_, _ = r.W.Write([]byte(msg + "\n"))
		return nil, fmt.Errorf("%s", msg)
	}
	if err := r.Check("/nodes/"+m.deps.Node, auth.SysConsole); err != nil {
		return fail(403, "Sys.Console is required for the host shell")
	}
	t, ok := m.tickets.redeem(r.HTTP.URL.Query().Get("vncticket"), r.Principal.ID())
	if !ok {
		return fail(403, "invalid or expired console ticket")
	}
	// The daemon's Host is "archmoxd", never the browser's, so the
	// library's same-host check cannot pass; access.Authenticate has
	// already matched Origin against the origin the proxy reported.
	c, err := websocket.Accept(r.W, r.HTTP, &websocket.AcceptOptions{Subprotocols: []string{"binary"}, OriginPatterns: []string{"*"}})
	if err != nil {
		return nil, err
	}
	c.SetReadLimit(1 << 20)
	log := server.Logger(m.deps)
	log.Info("host shell opened", "principal", r.Principal.ID(), "unix_user", t.unixUser)
	env := []string{"TERM=xterm-256color", "PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"}
	err = termws.BridgePTY(context.Background(), c, m.ShellArgv(t.unixUser), env)
	log.Info("host shell closed", "principal", r.Principal.ID(), "unix_user", t.unixUser)
	if err != nil {
		msg := err.Error()
		if len(msg) > 120 {
			msg = msg[:120]
		}
		_ = c.Close(websocket.StatusInternalError, msg)
	} else {
		_ = c.Close(websocket.StatusNormalClosure, "")
	}
	return nil, err
}

// defaultShellArgv starts a login session without a password prompt: the
// caller was authenticated by archmox, and `login -f` needs the daemon's
// root privileges.
func defaultShellArgv(unixUser string) []string { return []string{"/usr/bin/login", "-f", unixUser} }
