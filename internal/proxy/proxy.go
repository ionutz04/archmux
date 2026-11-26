// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

// Package proxy is archmox-proxy, the unprivileged front end (user
// "archmox", no network access: RestrictAddressFamilies=AF_UNIX). Owned by WP-core.
//
//	tailscaled (tailscale serve, TLS, identity headers)
//	   └─ unix /run/archmox/proxy/proxy.sock   (0600 archmox; tailscaled is root)
//	        archmox-proxy: strips X-Archmox-*, maps Tailscale-User-* to
//	        X-Archmox-Tailscale-*, serves the SPA, pipes /api (incl. WebSockets)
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
	"strings"
	"time"

	"archmox.dev/archmox/internal/auth"
	"archmox.dev/archmox/internal/config"
	"archmox.dev/archmox/web"
)

// Handler builds the proxy handler. trustTailscale must be true only for
// the listener that tailscale serve connects to.
func Handler(cfg *config.Config, trustTailscale bool) http.Handler {
	rp := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme = "http"
			pr.Out.URL.Host = "archmoxd"
			pr.Out.Host = "archmoxd"
			for k := range pr.Out.Header {
				lk := strings.ToLower(k)
				if strings.HasPrefix(lk, "x-archmox-") || strings.HasPrefix(lk, "tailscale-") {
					pr.Out.Header.Del(k)
				}
			}
			if trustTailscale {
				if v := pr.In.Header.Get(auth.TSHdrLogin); v != "" {
					pr.Out.Header.Set(auth.HdrTSLogin, v)
					pr.Out.Header.Set(auth.HdrTSName, pr.In.Header.Get(auth.TSHdrName))
					if caps := pr.In.Header.Get(auth.TSHdrCaps); caps != "" {
						pr.Out.Header.Set(auth.HdrTSCaps, caps)
					}
				}
			}
		},
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", cfg.Listen.Socket)
			},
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
		p := strings.TrimPrefix(r.URL.Path, "/")
		if p != "" {
			if _, err := fs.Stat(dist, p); err == nil {
				files.ServeHTTP(w, r)
				return
			}
		}
		idx, err := fs.ReadFile(dist, "index.html")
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
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "same-origin")
		h.ServeHTTP(w, r)
	})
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
	servers := []*http.Server{{Handler: Handler(cfg, true), ReadHeaderTimeout: 10 * time.Second}}
	errc := make(chan error, 2)
	go func() { errc <- servers[0].Serve(ln) }()
	if cfg.Listen.HTTP != "" {
		hs := &http.Server{Addr: cfg.Listen.HTTP, Handler: Handler(cfg, false), ReadHeaderTimeout: 10 * time.Second}
		servers = append(servers, hs)
		go func() { errc <- hs.ListenAndServe() }()
	}
	log.Info("archmox-proxy listening", "socket", cfg.Listen.ProxySocket, "http", cfg.Listen.HTTP)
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
