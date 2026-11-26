// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

// Package proxy is archmox-proxy, the unprivileged front end (user
// "archmox", no capabilities, only unix sockets plus an optional localhost
// listener). Owned by WP-core.
//
//	tailscaled (tailscale serve, TLS, identity headers)
//	   └─ unix /run/archmox/proxy/proxy.sock   (0600 archmox; tailscaled is root)
//	        archmox-proxy: strips X-Archmox-* and Tailscale-*, maps the
//	        Tailscale-User-* headers it got from tailscaled (peer uid 0) to
//	        X-Archmox-Tailscale-*, serves the SPA, pipes /api (incl.
//	        WebSockets and SSE)
//	   └─ unix /run/archmox/archmoxd.sock      (0660 root:archmox)
//	        archmoxd: trusts X-Archmox-Tailscale-* only from the proxy uid
package proxy

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"os"
	"slices"
	"strings"
	"time"

	"archmox.dev/archmox/internal/auth"
	"archmox.dev/archmox/internal/config"
	"archmox.dev/archmox/internal/server"
	"archmox.dev/archmox/web"
)

// Listener kinds.
type Kind int

const (
	// KindServe is the socket tailscale serve connects to. Tailscale
	// identity headers are honoured when the peer uid is trusted.
	KindServe Kind = iota
	// KindHTTP is the optional local TCP listener (listen.http). Identity
	// headers are never honoured there.
	KindHTTP
)

// DefaultServeUIDs: tailscaled runs as root.
var DefaultServeUIDs = []int{0}

type ctxKey struct{}

type connMeta struct {
	kind    Kind
	trusted bool   // Tailscale headers may be mapped
	remote  string // client address for the rate limiter
}

func metaFrom(ctx context.Context) connMeta {
	m, _ := ctx.Value(ctxKey{}).(connMeta)
	return m
}

// connContext records per connection whether Tailscale headers are
// trusted: only on the serve socket and only from an allowed peer uid.
func connContext(kind Kind, serveUIDs []int) func(context.Context, net.Conn) context.Context {
	return func(ctx context.Context, c net.Conn) context.Context {
		m := connMeta{kind: kind}
		switch kind {
		case KindServe:
			if uc, ok := c.(*net.UnixConn); ok {
				if uid, err := server.PeerUID(uc); err == nil && slices.Contains(serveUIDs, uid) {
					m.trusted = true
				}
			}
		case KindHTTP:
			if host, _, err := net.SplitHostPort(c.RemoteAddr().String()); err == nil {
				m.remote = host
			}
		}
		return context.WithValue(ctx, ctxKey{}, m)
	}
}

// browserOrigin is the scheme://host[:port] the browser used to reach the
// proxy, or "" if it is unknown. tailscale serve rewrites Host to
// "localhost" for unix-socket backends and reports the host the client
// asked for (with any non-default port) in X-Forwarded-Host and TLS in
// X-Forwarded-Proto; it sets both itself, overwriting client values, so
// they are honoured only from a trusted peer on the serve socket.
func browserOrigin(in *http.Request, m connMeta) string {
	host := in.Host
	scheme := "http"
	if m.kind == KindServe {
		scheme = "https" // tailscale serve terminates TLS
		if m.trusted {
			if fh := in.Header.Get("X-Forwarded-Host"); fh != "" {
				host = fh
				if in.Header.Get("X-Forwarded-Proto") != "https" {
					scheme = "http" // tailscale serve --http
				}
			}
		}
	}
	if !validHost(host) {
		return ""
	}
	return scheme + "://" + strings.ToLower(host)
}

// validHost accepts host[:port] (DNS name, IPv4 or bracketed IPv6) and
// nothing that could change the meaning of an origin (paths, userinfo,
// lists).
func validHost(h string) bool {
	if h == "" || len(h) > 300 {
		return false
	}
	for _, c := range h {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9',
			c == '.', c == '-', c == ':', c == '[', c == ']':
		default:
			return false
		}
	}
	return true
}

// Handler builds the proxy handler. Whether identity headers are mapped is
// decided per connection (see NewServer); a request without connection
// metadata is never trusted.
func Handler(cfg *config.Config) http.Handler {
	rp := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme = "http"
			pr.Out.URL.Host = "archmoxd"
			pr.Out.Host = "archmoxd"
			for k := range pr.Out.Header {
				lk := strings.ToLower(k)
				if strings.HasPrefix(lk, "x-archmox-") || strings.HasPrefix(lk, "tailscale-") ||
					lk == "x-forwarded-for" || lk == "x-forwarded-host" || lk == "x-forwarded-proto" || lk == "forwarded" {
					pr.Out.Header.Del(k)
				}
			}
			m := metaFrom(pr.In.Context())
			if o := browserOrigin(pr.In, m); o != "" {
				pr.Out.Header.Set(auth.HdrOrigin, o)
			}
			client := m.remote
			if m.kind == KindServe && m.trusted {
				if xff := pr.In.Header.Get("X-Forwarded-For"); xff != "" {
					client = strings.TrimSpace(strings.Split(xff, ",")[0])
				}
				if login := pr.In.Header.Get(auth.TSHdrLogin); login != "" {
					client = login + "/" + client
					pr.Out.Header.Set(auth.HdrTSLogin, login)
					if n := pr.In.Header.Get(auth.TSHdrName); n != "" {
						pr.Out.Header.Set(auth.HdrTSName, n)
					}
					if caps := pr.In.Header.Get(auth.TSHdrCaps); caps != "" {
						pr.Out.Header.Set(auth.HdrTSCaps, caps)
					}
				}
			}
			if client != "" {
				pr.Out.Header.Set(auth.HdrClientIP, client)
			}
		},
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", cfg.Listen.Socket)
			},
			MaxIdleConns:    16,
			IdleConnTimeout: 90 * time.Second,
		},
		// SSE (/events) must not be buffered.
		FlushInterval: -1,
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			slog.Warn("proxy: daemon unreachable", "path", r.URL.Path, "err", err)
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(`{"status":502,"code":"unavailable","detail":"archmoxd is not reachable"}` + "\n"))
		},
	}
	mux := http.NewServeMux()
	mux.Handle("/api/", rp)
	mux.Handle("/", spa())
	return securityHeaders(mux)
}

func spa() http.Handler {
	dist, err := fs.Sub(web.Dist, "dist")
	if err != nil {
		panic(err)
	}
	files := http.FileServerFS(dist)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		p := strings.TrimPrefix(r.URL.Path, "/")
		if p != "" {
			if _, err := fs.Stat(dist, p); err == nil {
				if strings.HasPrefix(p, "assets/") {
					w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
				}
				files.ServeHTTP(w, r)
				return
			}
		}
		idx, err := fs.ReadFile(dist, "index.html")
		w.Header().Set("Cache-Control", "no-cache")
		if err != nil {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			_, _ = w.Write([]byte("archmox: web UI not built (run `make web`). API is at /api/v1.\n"))
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(idx)
	})
}

func securityHeaders(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hd := w.Header()
		hd.Set("X-Content-Type-Options", "nosniff")
		hd.Set("X-Frame-Options", "DENY")
		hd.Set("Referrer-Policy", "same-origin")
		hd.Set("Content-Security-Policy", "frame-ancestors 'none'")
		// archmox never answers CORS preflights (ARCHITECTURE §8.3).
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		h.ServeHTTP(w, r)
	})
}

// NewServer returns an http.Server for one listener kind. serveUIDs are the
// peer uids trusted to set Tailscale identity headers on KindServe.
func NewServer(cfg *config.Config, kind Kind, serveUIDs []int) *http.Server {
	return &http.Server{
		Handler:           Handler(cfg),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    64 << 10,
		ConnContext:       connContext(kind, serveUIDs),
	}
}

// Run serves the proxy until ctx is done.
func Run(ctx context.Context, cfg *config.Config, log *slog.Logger) error {
	_ = os.Remove(cfg.Listen.ProxySocket)
	ln, err := net.Listen("unix", cfg.Listen.ProxySocket)
	if err != nil {
		return err
	}
	if err := os.Chmod(cfg.Listen.ProxySocket, 0o600); err != nil {
		ln.Close()
		return err
	}
	servers := []*http.Server{NewServer(cfg, KindServe, DefaultServeUIDs)}
	errc := make(chan error, 2)
	go func() { errc <- servers[0].Serve(ln) }()
	if cfg.Listen.HTTP != "" {
		hs := NewServer(cfg, KindHTTP, nil)
		hs.Addr = cfg.Listen.HTTP
		servers = append(servers, hs)
		go func() { errc <- hs.ListenAndServe() }()
	}
	log.Info("archmox-proxy listening", "socket", cfg.Listen.ProxySocket, "http", cfg.Listen.HTTP, "daemon", cfg.Listen.Socket)
	select {
	case <-ctx.Done():
	case err = <-errc:
	}
	sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, s := range servers {
		_ = s.Shutdown(sctx)
	}
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
