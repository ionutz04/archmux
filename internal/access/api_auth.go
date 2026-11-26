// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package access

import (
	"context"
	"net"
	"net/http"
	"strings"
	"time"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/auth"
	"archmox.dev/archmox/internal/server"
)

func (m *Module) Routes(r server.Router) {
	m.authRoutes(r)
	m.userRoutes(r)
	m.groupRoutes(r)
}

func (m *Module) authRoutes(r server.Router) {
	r.Add(server.Route{Method: "POST", Pattern: "/access/ticket", Public: true,
		Summary: "PAM/local login or ticket renewal; sets ArchmoxAuthCookie", Handler: m.login})
	r.Add(server.Route{Method: "DELETE", Pattern: "/access/ticket",
		Summary: "logout (clears the cookie)", Handler: m.logout})
	r.Add(server.Route{Method: "GET", Pattern: "/access/realms", Public: true,
		Summary: "authentication realms", Handler: m.realms})
	r.Add(server.Route{Method: "GET", Pattern: "/access/me",
		Summary: "the calling principal and its permissions", Handler: m.me})
	r.Add(server.Route{Method: "GET", Pattern: "/access/permissions",
		Summary: "effective permissions (path -> privileges)", Handler: m.permissions})
	r.Add(server.Route{Method: "PUT", Pattern: "/access/password",
		Summary: "set a local-realm password", Handler: m.changePassword})
}

type loginRequest struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

// clientKey identifies the client for the login rate limiter.
func clientKey(r *http.Request) string {
	if ci, ok := server.ConnInfoFrom(r.Context()); ok && ci.FromProxy {
		if ip := r.Header.Get(auth.HdrClientIP); ip != "" {
			return ip
		}
		return "proxy"
	}
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil && host != "" {
		return host
	}
	if ci, ok := server.ConnInfoFrom(r.Context()); ok {
		return "uid:" + itoa(ci.PeerUID)
	}
	return "unknown"
}

func (m *Module) login(req *server.Request) (any, error) {
	ci, _ := server.ConnInfoFrom(req.Context())
	if err := checkOrigin(req.HTTP, ci); err != nil {
		return nil, err
	}
	var in loginRequest
	if err := req.Decode(&in); err != nil {
		return nil, err
	}
	if in.Username == "" || in.Password == "" {
		return nil, api.Validation(map[string]string{"username": "required", "password": "required"})
	}
	key := strings.ToLower(in.Username) + "|" + clientKey(req.HTTP)
	start := m.now()
	if m.limiter.blocked(key, start) {
		return nil, api.RateLimited("too many failed logins for %s; try again in a minute", in.Username)
	}
	userid, err := m.verifyLogin(req.Context(), in.Username, in.Password)
	if err != nil {
		m.limiter.fail(key, start)
		// Every failure costs at least failDelay (wall clock, not m.now).
		time.Sleep(m.failDelay)
		server.Logger(m.deps).Warn("login failed", "username", in.Username, "client", clientKey(req.HTTP), "err", err)
		return nil, api.Unauthorized("authentication failure")
	}
	t, err := m.issueTicket(req.Context(), userid)
	if err != nil {
		return nil, err
	}
	http.SetCookie(req.W, &http.Cookie{
		Name: auth.CookieTicket, Value: t.Ticket, Path: "/", Expires: t.Expires,
		HttpOnly: true, Secure: true, SameSite: http.SameSiteStrictMode,
	})
	return t, nil
}

// verifyLogin checks username/password (or a ticket as password, for
// renewal) and returns the userid.
func (m *Module) verifyLogin(ctx context.Context, username, password string) (string, error) {
	if !api.UserIDRe.MatchString(username) {
		return "", api.Unauthorized("invalid user name (want name@realm)")
	}
	if strings.HasPrefix(password, ticketPrefix) {
		userid, err := m.verifyTicket(ctx, password)
		if err != nil {
			return "", err
		}
		if userid != username {
			return "", api.Unauthorized("ticket belongs to another user")
		}
		return userid, m.requireUser(ctx, userid, nil)
	}
	switch realmOf(username) {
	case "pam":
		cfg := m.authConfig().PAM
		if !cfg.Enabled {
			return "", api.Unauthorized("PAM realm is disabled")
		}
		if err := m.requireUser(ctx, username, nil); err != nil {
			return "", err
		}
		if err := m.pamVerify(cfg.Service, nameOf(username), password); err != nil {
			return "", api.Unauthorized("PAM: %v", err)
		}
		return username, nil
	case "local":
		u, _, err := m.getUser(ctx, username)
		if err != nil {
			return "", err
		}
		if err := userUsable(u, m.now()); err != nil {
			return "", err
		}
		if u.PasswordHash == "" || !checkPassword(u.PasswordHash, password) {
			return "", api.Unauthorized("wrong password")
		}
		return username, nil
	}
	return "", api.Unauthorized("realm %s has no password login (Tailscale users log in through tailscale serve)", realmOf(username))
}

func (m *Module) logout(req *server.Request) (any, error) {
	http.SetCookie(req.W, &http.Cookie{
		Name: auth.CookieTicket, Value: "", Path: "/", MaxAge: -1,
		HttpOnly: true, Secure: true, SameSite: http.SameSiteStrictMode,
	})
	return nil, nil
}

func (m *Module) realms(*server.Request) (any, error) {
	cfg := m.authConfig()
	out := []api.Realm{}
	if cfg.PAM.Enabled {
		out = append(out, api.Realm{Realm: "pam", Type: "pam", Comment: "Linux PAM (service " + cfg.PAM.Service + ")", Default: true})
	}
	out = append(out, api.Realm{Realm: "local", Type: "local", Comment: "archmox local users", Default: !cfg.PAM.Enabled})
	if cfg.Tailscale.Enabled {
		out = append(out, api.Realm{Realm: "tailscale", Type: "tailscale", Comment: "Tailscale identity (via tailscale serve)"})
	}
	return out, nil
}

func privStrings(m map[string][]auth.Priv) map[string][]string {
	out := make(map[string][]string, len(m))
	for k, v := range m {
		s := make([]string, len(v))
		for i, p := range v {
			s[i] = string(p)
		}
		out[k] = s
	}
	return out
}

func (m *Module) me(req *server.Request) (any, error) {
	p := req.Principal
	perms, err := m.Permissions(req.Context(), p)
	if err != nil {
		return nil, err
	}
	return api.Me{UserID: p.UserID, TokenID: p.TokenID, Method: string(p.Method), DisplayName: p.DisplayName, Permissions: privStrings(perms)}, nil
}

func (m *Module) permissions(req *server.Request) (any, error) {
	q := req.HTTP.URL.Query()
	p := req.Principal
	if uid := q.Get("userid"); uid != "" && uid != p.ID() {
		if err := req.Check("/access", auth.SysAudit); err != nil {
			return nil, err
		}
		p = auth.Principal{UserID: uid}
		if user, tok, ok := strings.Cut(uid, "!"); ok {
			p = auth.Principal{UserID: user, TokenID: tok, Privsep: true}
			if td, err := m.getToken(req.Context(), user, tok); err == nil {
				p.Privsep = td.Privsep
			}
		}
	}
	if path := q.Get("path"); path != "" {
		privs, err := m.Privileges(req.Context(), p, path)
		if err != nil {
			return nil, err
		}
		if isSuper(p) {
			privs = auth.AllPrivs
		}
		return privStrings(map[string][]auth.Priv{NormalizePath(path): privs}), nil
	}
	perms, err := m.Permissions(req.Context(), p)
	if err != nil {
		return nil, err
	}
	return privStrings(perms), nil
}

func (m *Module) changePassword(req *server.Request) (any, error) {
	var in struct {
		UserID   string `json:"userid"`
		Password string `json:"password"`
	}
	if err := req.Decode(&in); err != nil {
		return nil, err
	}
	if in.UserID != req.Principal.UserID || req.Principal.TokenID != "" {
		if err := req.Check("/access", auth.UserModify); err != nil {
			return nil, err
		}
	}
	if realmOf(in.UserID) != "local" {
		return nil, api.NotSupported("only local-realm passwords are managed by archmox (use passwd for PAM users)")
	}
	if len(in.Password) < 8 {
		return nil, api.Validation(map[string]string{"password": "at least 8 characters"})
	}
	return nil, m.setPassword(req.Context(), in.UserID, in.Password)
}

func (m *Module) setPassword(ctx context.Context, userid, pw string) error {
	st, err := m.st()
	if err != nil {
		return err
	}
	hash, err := hashPassword(pw)
	if err != nil {
		return err
	}
	for attempt := 0; attempt < 5; attempt++ {
		u, rev, err := m.getUser(ctx, userid)
		if err != nil {
			return err
		}
		u.PasswordHash = hash
		if _, err := putJSON(ctx, st, keyUser(userid), u, rev); err != nil {
			if api.IsCode(err, api.CodeConflict) {
				continue
			}
			return err
		}
		return nil
	}
	return api.Conflict("user was modified concurrently")
}
