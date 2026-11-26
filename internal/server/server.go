// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/user"
	"strconv"
	"strings"
	"time"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/auth"
)

// Prefix is the API base path.
const Prefix = "/api/v1"

type connInfoKey struct{}

// WithConnInfo attaches transport identity to a context. ServeUnix does
// this for every connection; tests and other listeners use it explicitly.
func WithConnInfo(ctx context.Context, ci auth.ConnInfo) context.Context {
	return context.WithValue(ctx, connInfoKey{}, ci)
}

// Server is the privileged API server. Skeleton implementation: routing,
// authentication hook, permission hook, encoding. WP-core completes it
// (cluster forwarding, access log, metrics, graceful shutdown of tasks).
type Server struct {
	deps    *Deps
	authn   auth.Authenticator
	modules []Module
	routes  []Route
	mux     *http.ServeMux
	// ProxyUID is the uid of the "archmox" system user (tailscale-header trust).
	ProxyUID int
	// Forward, if set, forwards NodeLocal routes for other nodes (WP-cluster).
	Forward func(w http.ResponseWriter, r *http.Request, node string, p auth.Principal)
}

func New(d *Deps, authn auth.Authenticator, modules ...Module) *Server {
	return &Server{deps: d, authn: authn, modules: modules, mux: http.NewServeMux(), ProxyUID: -1}
}

func (s *Server) Add(rt Route) { s.routes = append(s.routes, rt) }

// Routes returns all registered routes (used by `archmoxd routes` and the
// OpenAPI drift test).
func (s *Server) Routes() []Route { return s.routes }

// Init initialises modules and builds the mux.
func (s *Server) Init(ctx context.Context) error {
	for _, m := range s.modules {
		if err := m.Init(ctx, s.deps); err != nil {
			return fmt.Errorf("module %s: %w", m.Name(), err)
		}
		m.Routes(s)
	}
	for _, rt := range s.routes {
		if err := s.handle(rt); err != nil {
			return err
		}
	}
	return nil
}

// handle registers one route. ServeMux panics on invalid or conflicting
// patterns; that is turned into an error naming the route.
func (s *Server) handle(rt Route) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("route %s %s: %v", rt.Method, rt.Pattern, r)
		}
	}()
	switch rt.Method {
	case "GET", "POST", "PUT", "DELETE", "PATCH":
	default:
		return fmt.Errorf("route %s %s: unsupported method", rt.Method, rt.Pattern)
	}
	if rt.Handler == nil {
		return fmt.Errorf("route %s %s: nil handler", rt.Method, rt.Pattern)
	}
	s.mux.HandleFunc(rt.Method+" "+Prefix+rt.Pattern, func(w http.ResponseWriter, r *http.Request) {
		s.dispatch(w, r, rt)
	})
	return nil
}

// Handler returns the API handler (for tests and alternative listeners).
func (s *Server) Handler() http.Handler { return s.mux }

func (s *Server) Start(ctx context.Context) error {
	for _, m := range s.modules {
		if err := m.Start(ctx); err != nil {
			return fmt.Errorf("module %s start: %w", m.Name(), err)
		}
	}
	return nil
}

func (s *Server) Stop(ctx context.Context) {
	for i := len(s.modules) - 1; i >= 0; i-- {
		if err := s.modules[i].Stop(ctx); err != nil {
			Logger(s.deps).Warn("module stop", "module", s.modules[i].Name(), "err", err)
		}
	}
}

// ServeUnix serves the API on a unix socket (mode 0660, group archmox).
func (s *Server) ServeUnix(ctx context.Context, path string) error {
	_ = os.Remove(path)
	ln, err := net.Listen("unix", path)
	if err != nil {
		return err
	}
	if err := os.Chmod(path, 0o660); err != nil {
		ln.Close()
		return err
	}
	// Group "archmox" (created by sysusers) may connect: the proxy user and
	// admins added to the group. Peer uid decides the identity.
	if g, err := user.LookupGroup("archmox"); err == nil {
		if gid, err := strconv.Atoi(g.Gid); err == nil {
			_ = os.Chown(path, 0, gid)
		}
	}
	srv := &http.Server{
		Handler:           s.mux,
		ReadHeaderTimeout: 10 * time.Second,
		ConnContext: func(c context.Context, conn net.Conn) context.Context {
			ci := auth.ConnInfo{PeerUID: -1}
			if uc, ok := conn.(*net.UnixConn); ok {
				if uid, err := peerUID(uc); err == nil {
					ci.PeerUID = uid
					ci.FromProxy = s.ProxyUID >= 0 && uid == s.ProxyUID
				}
			}
			return WithConnInfo(c, ci)
		},
	}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()
	err = srv.Serve(ln)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func (s *Server) dispatch(w http.ResponseWriter, r *http.Request, rt Route) {
	ci, ok := r.Context().Value(connInfoKey{}).(auth.ConnInfo)
	if !ok {
		// No transport identity (listener without ConnContext): never
		// default to the zero value, which would be uid 0.
		ci = auth.ConnInfo{PeerUID: -1}
	}
	if s.authn == nil {
		writeError(w, api.Unauthorized("no authenticator configured"))
		return
	}
	p, err := s.authn.Authenticate(r.Context(), r, ci)
	if err != nil {
		writeError(w, err)
		return
	}
	if rt.NodeLocal {
		if node := r.PathValue("node"); node != "" && node != s.deps.Node {
			if s.Forward == nil {
				writeError(w, api.NotFound("node %s is not a cluster member", node))
				return
			}
			s.Forward(w, r, node, p)
			return
		}
	}
	if err := s.checkPerm(r, rt.Perm, p); err != nil {
		writeError(w, err)
		return
	}
	req := NewRequest(w, r, p, s.deps.Node, s.deps.RBAC)
	out, err := rt.Handler(req)
	if rt.Raw {
		if err != nil {
			Logger(s.deps).Warn("raw handler", "pattern", rt.Pattern, "err", err)
		}
		return
	}
	if err != nil {
		writeError(w, err)
		return
	}
	switch v := out.(type) {
	case nil:
		w.WriteHeader(http.StatusNoContent)
	case api.TaskRef:
		writeJSON(w, http.StatusAccepted, v)
	case *api.TaskRef:
		writeJSON(w, http.StatusAccepted, v)
	default:
		writeJSON(w, http.StatusOK, v)
	}
}

func (s *Server) checkPerm(r *http.Request, perm Perm, p auth.Principal) error {
	if perm.RootOnly {
		if !p.IsRoot() {
			return api.Forbidden("root@pam only")
		}
		return nil
	}
	if len(perm.Privs) == 0 {
		return nil
	}
	if s.deps.RBAC == nil {
		return api.Forbidden("no RBAC checker configured")
	}
	return s.deps.RBAC.Check(r.Context(), p, ExpandPath(perm.Path, r), perm.Privs, perm.Any)
}

// ExpandPath fills {name} placeholders of an ACL path from request path values.
func ExpandPath(tmpl string, r *http.Request) string {
	var b strings.Builder
	for {
		i := strings.IndexByte(tmpl, '{')
		if i < 0 {
			b.WriteString(tmpl)
			return b.String()
		}
		j := strings.IndexByte(tmpl[i:], '}')
		if j < 0 {
			b.WriteString(tmpl)
			return b.String()
		}
		b.WriteString(tmpl[:i])
		b.WriteString(r.PathValue(tmpl[i+1 : i+j]))
		tmpl = tmpl[i+j+1:]
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, err error) {
	e := api.AsError(err)
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(e.Status)
	_ = json.NewEncoder(w).Encode(e)
}

// Logger returns a default logger when Deps.Log is nil.
func Logger(d *Deps) *slog.Logger {
	if d != nil && d.Log != nil {
		return d.Log
	}
	return slog.Default()
}
