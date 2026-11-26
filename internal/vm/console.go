// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package vm

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/digitalocean/go-libvirt"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/server"
)

// Console access (docs/ARCHITECTURE.md §5.4):
//
//   - POST .../vncproxy returns {ticket, port, ws_path, user}; the ticket is
//     a 60 s one-time HMAC token bound to the principal and VMID.
//   - GET .../vncwebsocket?vncticket=... upgrades to a WebSocket with
//     subprotocol "binary" and relays raw RFB bytes to the VNC endpoint of
//     the live XML (unix socket, or 127.0.0.1:<port> for adopted guests).
//     noVNC speaks RFB directly; there is no websockify.
//   - POST .../termproxy + GET .../termproxy/ws bridge serial0 through
//     virDomainOpenConsole. The WebSocket protocol is the Proxmox termproxy
//     one, which xterm.js front ends already implement: the server sends
//     "OK" once the console is attached and then raw output; the client
//     sends text frames "0:<len>:<data>" (input), "1:<cols>:<rows>" (resize;
//     ignored for a serial line) and "2" (keepalive).

const ticketTTL = 60 * time.Second

type ticketStore struct {
	key  []byte
	mu   sync.Mutex
	used map[string]time.Time
}

func newTicketStore() *ticketStore {
	k := make([]byte, 32)
	_, _ = rand.Read(k)
	return &ticketStore{key: k, used: map[string]time.Time{}}
}

// issue creates a ticket "AMXCON:<kind>:<vmid>:<exp>:<nonce>:<mac>".
func (t *ticketStore) issue(kind string, vmid api.VMID, user string) string {
	nonce := make([]byte, 8)
	_, _ = rand.Read(nonce)
	exp := time.Now().Add(ticketTTL).Unix()
	body := fmt.Sprintf("AMXCON:%s:%d:%d:%s", kind, vmid, exp, hex.EncodeToString(nonce))
	return body + ":" + t.sign(body, user)
}

func (t *ticketStore) sign(body, user string) string {
	h := hmac.New(sha256.New, t.key)
	h.Write([]byte(body))
	h.Write([]byte{0})
	h.Write([]byte(user))
	return base64.RawURLEncoding.EncodeToString(h.Sum(nil))
}

// redeem validates a ticket once for kind/vmid/user.
func (t *ticketStore) redeem(ticket, kind string, vmid api.VMID, user string) error {
	i := strings.LastIndexByte(ticket, ':')
	if i < 0 {
		return api.Forbidden("invalid console ticket")
	}
	body, mac := ticket[:i], ticket[i+1:]
	if !hmac.Equal([]byte(mac), []byte(t.sign(body, user))) {
		return api.Forbidden("invalid console ticket")
	}
	parts := strings.Split(body, ":")
	if len(parts) != 5 || parts[0] != "AMXCON" || parts[1] != kind || parts[2] != vmid.String() {
		return api.Forbidden("console ticket does not match this console")
	}
	exp, _ := strconv.ParseInt(parts[3], 10, 64)
	if time.Now().Unix() > exp {
		return api.Forbidden("console ticket expired")
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	now := time.Now()
	for k, e := range t.used {
		if e.Before(now) {
			delete(t.used, k)
		}
	}
	if _, dup := t.used[parts[4]]; dup {
		return api.Forbidden("console ticket already used")
	}
	t.used[parts[4]] = time.Unix(exp, 0)
	return nil
}

type consoleTicket struct {
	Ticket string `json:"ticket"`
	Port   int    `json:"port,omitempty"`
	WSPath string `json:"ws_path"`
	User   string `json:"user"`
}

// vncEndpoint reads the VNC listener of a running guest from the live XML.
func (m *Module) vncEndpoint(ctx context.Context, cfg *api.VMConfig) (network, addr string, err error) {
	live, err := m.lv.xmlLive(ctx, cfg.Libvirt.DomainName)
	if err != nil {
		return "", "", err
	}
	n, err := ParseXML(live)
	if err != nil {
		return "", "", err
	}
	g := findVNC(n.Child("devices"))
	if g == nil {
		return "", "", api.NotFound("VM %d has no VNC display", cfg.VMID)
	}
	l := g.Child("listen")
	if l != nil && l.Attr("type") == "socket" {
		if l.Attr("socket") == "" {
			return "", "", api.Unavailable("VNC socket path not known yet (is the VM running?)")
		}
		return "unix", l.Attr("socket"), nil
	}
	host := g.Attr("listen")
	if l != nil && l.Attr("address") != "" {
		host = l.Attr("address")
	}
	if host == "" {
		host = "127.0.0.1"
	}
	port := g.Attr("port")
	if port == "" || port == "-1" {
		return "", "", api.Unavailable("VNC port not assigned (is the VM running?)")
	}
	return "tcp", net.JoinHostPort(host, port), nil
}

func (m *Module) hVNCProxy(r *server.Request) (any, error) {
	cfg, _, err := m.vmFromRequest(r)
	if err != nil {
		return nil, err
	}
	st, err := m.domainState(r.Context(), cfg)
	if err != nil {
		return nil, err
	}
	if !isActive(st) {
		return nil, api.Conflict("VM %d is not running", cfg.VMID)
	}
	nw, addr, err := m.vncEndpoint(r.Context(), cfg)
	if err != nil {
		return nil, err
	}
	t := consoleTicket{Ticket: m.tickets.issue("vnc", cfg.VMID, r.Principal.ID()), User: r.Principal.ID(),
		WSPath: server.Prefix + "/nodes/" + m.deps.Node + "/qemu/" + cfg.VMID.String() + "/vncwebsocket"}
	if nw == "tcp" {
		if _, p, err := net.SplitHostPort(addr); err == nil {
			t.Port, _ = strconv.Atoi(p)
		}
	}
	return t, nil
}

func (m *Module) hVNCWebSocket(r *server.Request) (any, error) {
	cfg, _, err := m.vmFromRequest(r)
	if err != nil {
		return nil, m.wsReject(r, err)
	}
	if err := m.tickets.redeem(r.HTTP.URL.Query().Get("vncticket"), "vnc", cfg.VMID, r.Principal.ID()); err != nil {
		return nil, m.wsReject(r, err)
	}
	nw, addr, err := m.vncEndpoint(r.Context(), cfg)
	if err != nil {
		return nil, m.wsReject(r, err)
	}
	var d net.Dialer
	conn, err := d.DialContext(r.Context(), nw, addr)
	if err != nil {
		return nil, m.wsReject(r, api.Unavailable("VNC endpoint %s: %v", addr, err))
	}
	ws, err := websocket.Accept(r.W, r.HTTP, &websocket.AcceptOptions{Subprotocols: []string{"binary"}, OriginPatterns: []string{"*"}})
	if err != nil {
		conn.Close()
		return nil, err
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	wsConn := websocket.NetConn(ctx, ws, websocket.MessageBinary)
	errc := make(chan error, 2)
	go func() { _, err := io.Copy(conn, wsConn); errc <- err }()
	go func() { _, err := io.Copy(wsConn, conn); errc <- err }()
	<-errc
	conn.Close()
	_ = ws.Close(websocket.StatusNormalClosure, "")
	return nil, nil
}

func (m *Module) wsReject(r *server.Request, err error) error {
	e := api.AsError(err)
	http.Error(r.W, e.Detail, e.Status)
	return err
}

// ---------------------------------------------------------------- serial console

func (m *Module) hTermProxy(r *server.Request) (any, error) {
	cfg, _, err := m.vmFromRequest(r)
	if err != nil {
		return nil, err
	}
	var req struct {
		Serial string `json:"serial,omitempty"`
	}
	if r.HTTP.ContentLength != 0 {
		if err := r.Decode(&req); err != nil {
			return nil, err
		}
	}
	if req.Serial == "" {
		req.Serial = "serial0"
	}
	if !serialRe.MatchString(req.Serial) {
		return nil, api.BadRequest("invalid serial %q", req.Serial)
	}
	st, err := m.domainState(r.Context(), cfg)
	if err != nil {
		return nil, err
	}
	if !isActive(st) {
		return nil, api.Conflict("VM %d is not running", cfg.VMID)
	}
	return consoleTicket{Ticket: m.tickets.issue("term-"+req.Serial, cfg.VMID, r.Principal.ID()), User: r.Principal.ID(),
		WSPath: server.Prefix + "/nodes/" + m.deps.Node + "/qemu/" + cfg.VMID.String() + "/termproxy/ws"}, nil
}

func (m *Module) hTermWebSocket(r *server.Request) (any, error) {
	cfg, _, err := m.vmFromRequest(r)
	if err != nil {
		return nil, m.wsReject(r, err)
	}
	ticket := r.HTTP.URL.Query().Get("vncticket")
	serial := "serial0"
	for _, s := range []string{"serial0", "serial1", "serial2", "serial3"} {
		if strings.Contains(ticket, ":term-"+s+":") {
			serial = s
		}
	}
	if err := m.tickets.redeem(ticket, "term-"+serial, cfg.VMID, r.Principal.ID()); err != nil {
		return nil, m.wsReject(r, err)
	}
	l, dom, err := m.lv.domain(r.Context(), cfg.Libvirt.DomainName)
	if err != nil {
		return nil, m.wsReject(r, err)
	}
	ws, err := websocket.Accept(r.W, r.HTTP, &websocket.AcceptOptions{OriginPatterns: []string{"*"}})
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	ws.SetReadLimit(1 << 20)

	// guest -> client
	toClient := &wsWriter{ctx: ctx, ws: ws}
	// client -> guest
	pr, pw := io.Pipe()
	done := make(chan error, 1)
	go func() {
		done <- l.DomainOpenConsoleBidirectional(dom, libvirt.OptString{serial}, pr, toClient, uint32(libvirt.DomainConsoleForce))
	}()
	_ = ws.Write(ctx, websocket.MessageText, []byte("OK"))
	go func() {
		defer pw.Close()
		for {
			_, data, err := ws.Read(ctx)
			if err != nil {
				return
			}
			msg := string(data)
			switch {
			case strings.HasPrefix(msg, "0:"):
				// "0:<len>:<data>"
				rest := msg[2:]
				if i := strings.IndexByte(rest, ':'); i >= 0 {
					if _, err := pw.Write([]byte(rest[i+1:])); err != nil {
						return
					}
				}
			case strings.HasPrefix(msg, "1:"), msg == "2":
				// resize / keepalive: nothing to do for a serial line
			default:
				if _, err := pw.Write(data); err != nil {
					return
				}
			}
		}
	}()
	select {
	case err := <-done:
		if err != nil && ctx.Err() == nil {
			m.log.Debug("console stream ended", "vm", cfg.VMID, "err", err)
		}
	case <-ctx.Done():
	}
	_ = ws.Close(websocket.StatusNormalClosure, "")
	return nil, nil
}

type wsWriter struct {
	ctx context.Context
	ws  *websocket.Conn
}

func (w *wsWriter) Write(p []byte) (int, error) {
	if err := w.ws.Write(w.ctx, websocket.MessageBinary, p); err != nil {
		return 0, err
	}
	return len(p), nil
}
