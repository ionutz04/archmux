// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package proxy_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"archmox.dev/archmox/internal/access"
	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/apply"
	"archmox.dev/archmox/internal/auth"
	"archmox.dev/archmox/internal/config"
	"archmox.dev/archmox/internal/proxy"
	"archmox.dev/archmox/internal/server"
	"archmox.dev/archmox/internal/store"
	"archmox.dev/archmox/internal/system"
)

// sockDir returns a short directory for unix sockets (path length limit).
func sockDir(t *testing.T) string {
	t.Helper()
	d, err := os.MkdirTemp("", "amxp")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(d) })
	return d
}

func serveUnix(t *testing.T, path string, srv *http.Server) {
	t.Helper()
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
}

func unixClient(path string) *http.Client {
	return &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", path)
	}}, Timeout: 10 * time.Second}
}

// fakeDaemon echoes the request headers and runs a WebSocket echo.
func fakeDaemon(t *testing.T, path string) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/echo", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(r.Header)
	})
	mux.HandleFunc("/api/v1/ws", func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		for {
			typ, b, err := c.Read(r.Context())
			if err != nil {
				return
			}
			if err := c.Write(r.Context(), typ, append([]byte("echo:"), b...)); err != nil {
				return
			}
		}
	})
	serveUnix(t, path, &http.Server{Handler: mux})
}

type setup struct {
	cfg       *config.Config
	serveSock string
	httpAddr  string
}

func start(t *testing.T, serveUIDs []int, daemon func(t *testing.T, path string)) setup {
	t.Helper()
	dir := sockDir(t)
	cfg := config.Defaults()
	cfg.Listen.Socket = filepath.Join(dir, "d.sock")
	cfg.Listen.ProxySocket = filepath.Join(dir, "p.sock")
	daemon(t, cfg.Listen.Socket)
	serveUnix(t, cfg.Listen.ProxySocket, proxy.NewServer(cfg, proxy.KindServe, serveUIDs))
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	hs := proxy.NewServer(cfg, proxy.KindHTTP, nil)
	go hs.Serve(ln)
	t.Cleanup(func() { hs.Close() })
	return setup{cfg: cfg, serveSock: cfg.Listen.ProxySocket, httpAddr: ln.Addr().String()}
}

func get(t *testing.T, c *http.Client, url string, hdr map[string]string) (int, http.Header, []byte) {
	t.Helper()
	req, _ := http.NewRequest("GET", url, nil)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header, b
}

func echoed(t *testing.T, b []byte) http.Header {
	t.Helper()
	var h http.Header
	if err := json.Unmarshal(b, &h); err != nil {
		t.Fatalf("%v: %s", err, b)
	}
	return h
}

var forged = map[string]string{
	auth.TSHdrLogin:                 "ionutz.jr@gmail.com",
	auth.TSHdrName:                  "Ionut",
	auth.HdrTSLogin:                 "evil@example.com",
	"X-Archmox-Forwarded-Principal": "eyJ9",
	"X-Archmox-Anything":            "x",
	"X-Forwarded-For":               "1.2.3.4",
	"Tailscale-Other":               "y",
}

func TestHeaderStripping(t *testing.T) {
	s := start(t, []int{os.Getuid()}, fakeDaemon)

	// serve socket from a trusted peer: Tailscale-User-* is mapped,
	// everything client-supplied under X-Archmox-* is dropped.
	code, hdr, b := get(t, unixClient(s.serveSock), "http://omarchyhq.example.ts.net:8006/api/v1/echo", forged)
	if code != 200 {
		t.Fatalf("serve: %d %s", code, b)
	}
	if hdr.Get("X-Frame-Options") != "DENY" {
		t.Error("security headers missing")
	}
	h := echoed(t, b)
	if got := h.Get(auth.HdrTSLogin); got != "ionutz.jr@gmail.com" {
		t.Errorf("serve: %s = %q", auth.HdrTSLogin, got)
	}
	if h.Get(auth.HdrTSName) != "Ionut" || h.Get(auth.HdrOrigin) != "https://omarchyhq.example.ts.net:8006" {
		t.Errorf("serve: name/origin %q %q", h.Get(auth.HdrTSName), h.Get(auth.HdrOrigin))
	}
	for _, k := range []string{"X-Archmox-Forwarded-Principal", "X-Archmox-Anything", auth.TSHdrLogin, "Tailscale-Other"} {
		if h.Get(k) != "" {
			t.Errorf("serve: %s leaked: %q", k, h.Get(k))
		}
	}
	if got := h.Get(auth.HdrClientIP); !strings.HasPrefix(got, "ionutz.jr@gmail.com/") {
		t.Errorf("client key %q", got)
	}

	// local HTTP listener: identity headers are never trusted.
	code, _, b = get(t, http.DefaultClient, "http://"+s.httpAddr+"/api/v1/echo", forged)
	if code != 200 {
		t.Fatalf("http: %d", code)
	}
	h = echoed(t, b)
	for _, k := range []string{auth.HdrTSLogin, auth.HdrTSName, "X-Archmox-Forwarded-Principal", "X-Archmox-Anything", auth.TSHdrLogin} {
		if h.Get(k) != "" {
			t.Errorf("http: %s = %q", k, h.Get(k))
		}
	}
	if h.Get(auth.HdrClientIP) != "127.0.0.1" || h.Get(auth.HdrOrigin) != "http://"+s.httpAddr {
		t.Errorf("http: client/origin %q %q", h.Get(auth.HdrClientIP), h.Get(auth.HdrOrigin))
	}
}

func TestServeSocketUntrustedPeer(t *testing.T) {
	// Only uid 0 (tailscaled) may set identity; the test runs as a normal user.
	if os.Getuid() == 0 {
		t.Skip("running as root")
	}
	s := start(t, proxy.DefaultServeUIDs, fakeDaemon)
	_, _, b := get(t, unixClient(s.serveSock), "http://x/api/v1/echo", forged)
	if h := echoed(t, b); h.Get(auth.HdrTSLogin) != "" {
		t.Fatalf("identity mapped for an untrusted peer: %q", h.Get(auth.HdrTSLogin))
	}
}

func TestWebSocketPassthrough(t *testing.T) {
	s := start(t, []int{os.Getuid()}, fakeDaemon)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, tc := range []struct {
		name string
		url  string
		hc   *http.Client
	}{
		{"serve", "ws://omarchyhq/api/v1/ws", unixClient(s.serveSock)},
		{"http", "ws://" + s.httpAddr + "/api/v1/ws", http.DefaultClient},
	} {
		c, _, err := websocket.Dial(ctx, tc.url, &websocket.DialOptions{HTTPClient: tc.hc})
		if err != nil {
			t.Fatalf("%s: dial: %v", tc.name, err)
		}
		if err := c.Write(ctx, websocket.MessageBinary, []byte("RFB?")); err != nil {
			t.Fatal(err)
		}
		_, msg, err := c.Read(ctx)
		if err != nil || string(msg) != "echo:RFB?" {
			t.Fatalf("%s: read %q %v", tc.name, msg, err)
		}
		c.Close(websocket.StatusNormalClosure, "")
	}
}

func TestPreflightRefused(t *testing.T) {
	s := start(t, []int{os.Getuid()}, fakeDaemon)
	req, _ := http.NewRequest("OPTIONS", "http://"+s.httpAddr+"/api/v1/echo", nil)
	req.Header.Set("Origin", "https://evil.example")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 403 || resp.Header.Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("preflight: %d %v", resp.StatusCode, resp.Header)
	}
}

// realDaemon runs the real daemon server (access + system modules) with
// the test process playing the archmox proxy user.
func realDaemon(t *testing.T, path string) {
	cfg := config.Defaults()
	cfg.Node.Name = "n1"
	cfg.Auth.Tailscale.Users = []config.TailscaleUserMapping{{Login: "ionutz.jr@gmail.com", Roles: []string{"Administrator"}, Path: "/"}}
	acc := access.NewModule()
	deps := &server.Deps{Config: cfg, Node: "n1", Store: store.NewMemory(), RBAC: acc, Apply: apply.NewRegistry(), Log: slog.New(slog.DiscardHandler)}
	srv := server.New(deps, acc, system.NewModule(), acc)
	srv.ProxyUID = os.Getuid() // the test process plays the archmox user
	if err := srv.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := srv.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go srv.ServeUnix(ctx, path)
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(path); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("daemon socket did not appear")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestEndToEndTailscaleAdmin runs the real daemon server behind the proxy:
// the mapped Tailscale login is Administrator; the same header through the
// local HTTP listener is not trusted.
func TestEndToEndTailscaleAdmin(t *testing.T) {
	s := start(t, []int{os.Getuid()}, realDaemon)

	code, _, b := get(t, unixClient(s.serveSock), "http://omarchyhq/api/v1/access/me", map[string]string{auth.TSHdrLogin: "ionutz.jr@gmail.com"})
	if code != 200 {
		t.Fatalf("me via serve socket: %d %s", code, b)
	}
	var me api.Me
	if err := json.Unmarshal(b, &me); err != nil {
		t.Fatal(err)
	}
	if me.Method != "tailscale" || me.UserID != "ionutz.jr@gmail.com@tailscale" || len(me.Permissions["/"]) != len(auth.AllPrivs) {
		t.Fatalf("me: %+v", me)
	}
	// forged Tailscale-User-Login on the HTTP listener: not trusted -> 401
	code, _, b = get(t, http.DefaultClient, "http://"+s.httpAddr+"/api/v1/access/me", map[string]string{auth.TSHdrLogin: "ionutz.jr@gmail.com", auth.HdrTSLogin: "ionutz.jr@gmail.com"})
	if code != 401 {
		t.Fatalf("forged header on http listener: %d %s", code, b)
	}
	// an unmapped tailnet user is refused
	code, _, _ = get(t, unixClient(s.serveSock), "http://omarchyhq/api/v1/access/me", map[string]string{auth.TSHdrLogin: "ianisasd@gmail.com"})
	if code != 403 {
		t.Fatalf("unmapped user: %d", code)
	}
}

// tsServe are the headers tailscale serve (1.104) sends to a unix-socket
// backend for https://omarchyhq.tailf118d9.ts.net:8006: Host is rewritten
// to "localhost", the host the browser used (with its port) is in
// X-Forwarded-Host.
func tsServe(extra map[string]string) map[string]string {
	h := map[string]string{
		"X-Forwarded-Host":  "omarchyhq.tailf118d9.ts.net:8006",
		"X-Forwarded-Proto": "https",
		"X-Forwarded-For":   "100.64.0.1",
	}
	for k, v := range extra {
		h[k] = v
	}
	return h
}

func do(t *testing.T, c *http.Client, method, url, host string, hdr map[string]string) (int, []byte) {
	t.Helper()
	req, _ := http.NewRequest(method, url, nil)
	if host != "" {
		req.Host = host
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}

// TestOriginBehindTailscaleServe: the reported origin is the scheme, host
// and non-default port the browser used, taken from X-Forwarded-* only on
// a trusted serve connection.
func TestOriginBehindTailscaleServe(t *testing.T) {
	s := start(t, []int{os.Getuid()}, fakeDaemon)
	origin := func(c *http.Client, url, host string, hdr map[string]string) string {
		t.Helper()
		code, b := do(t, c, "GET", url, host, hdr)
		if code != 200 {
			t.Fatalf("%d %s", code, b)
		}
		return echoed(t, b).Get(auth.HdrOrigin)
	}
	serve := unixClient(s.serveSock)
	for _, tc := range []struct {
		name string
		host string
		hdr  map[string]string
		want string
	}{
		{"serve https non-default port", "localhost", tsServe(nil), "https://omarchyhq.tailf118d9.ts.net:8006"},
		{"serve https default port", "localhost", tsServe(map[string]string{"X-Forwarded-Host": "omarchyhq.tailf118d9.ts.net"}), "https://omarchyhq.tailf118d9.ts.net"},
		{"serve --http", "localhost", map[string]string{"X-Forwarded-Host": "omarchyhq:8080"}, "http://omarchyhq:8080"},
		{"serve case folded", "localhost", tsServe(map[string]string{"X-Forwarded-Host": "OmarchyHQ.tailf118d9.ts.net:8006"}), "https://omarchyhq.tailf118d9.ts.net:8006"},
		{"serve no forwarded host", "omarchyhq.example.ts.net:8006", nil, "https://omarchyhq.example.ts.net:8006"},
		{"serve bad forwarded host", "localhost", tsServe(map[string]string{"X-Forwarded-Host": "a.example, b.example"}), ""},
		{"serve forwarded host with path", "localhost", tsServe(map[string]string{"X-Forwarded-Host": "evil.example/x"}), ""},
	} {
		if got := origin(serve, "http://x/api/v1/echo", tc.host, tc.hdr); got != tc.want {
			t.Errorf("%s: origin %q, want %q", tc.name, got, tc.want)
		}
	}
	// the local HTTP listener never trusts X-Forwarded-*
	if got := origin(http.DefaultClient, "http://"+s.httpAddr+"/api/v1/echo", "", tsServe(nil)); got != "http://"+s.httpAddr {
		t.Errorf("http listener: origin %q", got)
	}
}

func TestOriginUntrustedServePeer(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("running as root")
	}
	s := start(t, proxy.DefaultServeUIDs, fakeDaemon)
	code, b := do(t, unixClient(s.serveSock), "GET", "http://x/api/v1/echo", "localhost", tsServe(nil))
	if code != 200 {
		t.Fatal(code)
	}
	if got := echoed(t, b).Get(auth.HdrOrigin); got != "https://localhost" {
		t.Fatalf("untrusted peer: forwarded host honoured: %q", got)
	}
}

// TestEndToEndOriginNonDefaultPort is the browser console bug: behind
// tailscale serve on :8006, unsafe requests and WebSocket upgrades with
// the browser's own Origin pass; foreign origins (and the rewritten Host)
// are refused.
func TestEndToEndOriginNonDefaultPort(t *testing.T) {
	s := start(t, []int{os.Getuid()}, realDaemon)
	serve := unixClient(s.serveSock)
	call := func(method, path, origin string, ws bool, body string) (int, string) {
		t.Helper()
		req, _ := http.NewRequest(method, "http://localhost"+path, strings.NewReader(body))
		for k, v := range tsServe(map[string]string{auth.TSHdrLogin: "ionutz.jr@gmail.com", auth.HdrRequestedWith: "archmox"}) {
			req.Header.Set(k, v)
		}
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		if ws {
			req.Header.Set("Connection", "Upgrade")
			req.Header.Set("Upgrade", "websocket")
			req.Header.Set("Sec-WebSocket-Version", "13")
			req.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
		}
		resp, err := serve.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	const good = "https://omarchyhq.tailf118d9.ts.net:8006"
	n := 0
	post := func(origin string) (int, string) {
		n++
		return call("POST", "/api/v1/access/groups", origin, false, `{"groupid":"g`+string(rune('a'+n))+`"}`)
	}
	if code, b := post(good); code != 200 {
		t.Fatalf("POST with the browser origin: %d %s", code, b)
	}
	for _, o := range []string{"https://evil.example", "https://omarchyhq.tailf118d9.ts.net", "https://localhost", "http://omarchyhq.tailf118d9.ts.net:8006", "https://omarchyhq.tailf118d9.ts.net:8007"} {
		if code, b := post(o); code != 403 || !strings.Contains(b, "cross-origin") {
			t.Errorf("POST with Origin %s: %d %s", o, code, b)
		}
	}
	// WebSocket upgrades (GET, so no CSRF header) get the same check.
	if code, b := call("GET", "/api/v1/access/me", good, true, ""); code != 200 {
		t.Errorf("upgrade with the browser origin: %d %s", code, b)
	}
	if code, b := call("GET", "/api/v1/access/me", "https://evil.example", true, ""); code != 403 {
		t.Errorf("upgrade with a foreign origin: %d %s", code, b)
	}
	// a plain GET is not origin-checked
	if code, b := call("GET", "/api/v1/access/me", "https://evil.example", false, ""); code != 200 {
		t.Errorf("GET with a foreign origin: %d %s", code, b)
	}
}
