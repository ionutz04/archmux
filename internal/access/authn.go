// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package access

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"mime"
	"net/http"
	"os/user"
	"slices"
	"strings"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/auth"
	"archmox.dev/archmox/internal/store"
)

// Authenticate implements auth.Authenticator. Methods are tried in the
// order of ARCHITECTURE §8.2: cluster, token, ticket, tailscale, peercred.
// A presented but invalid credential fails the request; it never falls
// through to a weaker method.
func (m *Module) Authenticate(ctx context.Context, r *http.Request, conn auth.ConnInfo) (auth.Principal, error) {
	if conn.ClusterPeer != "" {
		if h := r.Header.Get(auth.HdrForwarded); h != "" {
			return m.authForwarded(h)
		}
	}
	if h := r.Header.Get("Authorization"); h != "" {
		return m.authToken(ctx, h)
	}
	if c, err := r.Cookie(auth.CookieTicket); err == nil && c.Value != "" {
		return m.authTicket(ctx, r, conn, c.Value)
	}
	if conn.FromProxy {
		if login := r.Header.Get(auth.HdrTSLogin); login != "" {
			return m.authTailscale(ctx, r, conn, login)
		}
		// The proxy itself has no identity.
		return auth.Principal{}, api.Unauthorized("authentication required")
	}
	return m.authPeer(ctx, conn)
}

func unsafeMethod(r *http.Request) bool {
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return false
	}
	return true
}

// isWebSocket reports a WebSocket upgrade. Browsers send it as a GET
// without CORS, so it gets the same Origin check as an unsafe method
// (cross-site WebSocket hijacking).
func isWebSocket(r *http.Request) bool {
	return strings.EqualFold(r.Header.Get("Upgrade"), "websocket")
}

// checkOrigin enforces that a browser Origin header, if present, equals
// the origin the proxy was reached at. Direct socket clients have no
// expected origin, so any Origin from them is refused.
func checkOrigin(r *http.Request, conn auth.ConnInfo) error {
	o := r.Header.Get("Origin")
	if o == "" {
		return nil
	}
	want := ""
	if conn.FromProxy {
		want = r.Header.Get(auth.HdrOrigin)
	}
	if want == "" || !strings.EqualFold(strings.TrimRight(o, "/"), strings.TrimRight(want, "/")) {
		return api.Forbidden("cross-origin request refused (Origin %q)", o)
	}
	return nil
}

func (m *Module) authForwarded(h string) (auth.Principal, error) {
	p, err := auth.DecodeForwarded(h)
	if err != nil {
		return auth.Principal{}, api.Unauthorized("invalid forwarded principal")
	}
	return p, nil
}

func (m *Module) authToken(ctx context.Context, h string) (auth.Principal, error) {
	userid, tokenid, secret, ok := parseTokenHeader(h)
	if !ok {
		return auth.Principal{}, api.Unauthorized("invalid Authorization header (want ArchmoxAPIToken=<userid>!<tokenid>=<secret>)")
	}
	bad := api.Unauthorized("invalid API token")
	st, err := m.st()
	if err != nil {
		return auth.Principal{}, err
	}
	var td tokenDoc
	if _, err := getJSON(ctx, st, store.KeyToken(userid, tokenid), &td); err != nil {
		if api.IsCode(err, api.CodeNotFound) {
			return auth.Principal{}, bad
		}
		return auth.Principal{}, err
	}
	if subtle.ConstantTimeCompare([]byte(hashSecret(secret)), []byte(td.SecretSHA256)) != 1 {
		return auth.Principal{}, bad
	}
	now := m.now()
	if td.Expire != nil && !td.Expire.IsZero() && now.After(*td.Expire) {
		return auth.Principal{}, api.Unauthorized("API token %s!%s has expired", userid, tokenid)
	}
	p := auth.Principal{UserID: userid, TokenID: tokenid, Method: auth.MethodToken, Privsep: td.Privsep}
	if err := m.requireUser(ctx, userid, &p); err != nil {
		return auth.Principal{}, err
	}
	return p, nil
}

// requireUser checks that userid exists and may log in (root@pam always
// may) and fills the display name.
func (m *Module) requireUser(ctx context.Context, userid string, p *auth.Principal) error {
	if userid == "root@pam" {
		return nil
	}
	u, _, err := m.getUser(ctx, userid)
	if err != nil {
		if api.IsCode(err, api.CodeNotFound) {
			return api.Unauthorized("unknown user %s", userid)
		}
		return err
	}
	if err := userUsable(u, m.now()); err != nil {
		return err
	}
	if p != nil && p.DisplayName == "" {
		p.DisplayName = strings.TrimSpace(u.FirstName + " " + u.LastName)
	}
	return nil
}

func (m *Module) authTicket(ctx context.Context, r *http.Request, conn auth.ConnInfo, t string) (auth.Principal, error) {
	userid, err := m.verifyTicket(ctx, t)
	if err != nil {
		return auth.Principal{}, err
	}
	p := auth.Principal{UserID: userid, Method: auth.MethodTicket}
	if err := m.requireUser(ctx, userid, &p); err != nil {
		return auth.Principal{}, err
	}
	if unsafeMethod(r) {
		if !m.verifyCSRF(ctx, userid, r.Header.Get(auth.HdrCSRF)) {
			return auth.Principal{}, api.Forbidden("missing or invalid %s header", auth.HdrCSRF)
		}
	}
	if unsafeMethod(r) || isWebSocket(r) {
		if err := checkOrigin(r, conn); err != nil {
			return auth.Principal{}, err
		}
	}
	return p, nil
}

// tailscaleCap is one grant object of the configured app capability.
type tailscaleCap struct {
	Roles []string `json:"roles"`
	Path  string   `json:"path"`
}

func (m *Module) authTailscale(ctx context.Context, r *http.Request, conn auth.ConnInfo, login string) (auth.Principal, error) {
	cfg := m.authConfig()
	if !cfg.Tailscale.Enabled {
		return auth.Principal{}, api.Unauthorized("Tailscale authentication is disabled (auth.tailscale.enabled)")
	}
	userid := login + "@tailscale"
	if !api.UserIDRe.MatchString(userid) {
		return auth.Principal{}, api.Unauthorized("invalid Tailscale login")
	}
	if unsafeMethod(r) {
		if r.Header.Get(auth.HdrRequestedWith) != "archmox" {
			return auth.Principal{}, api.Forbidden("unsafe requests need the header X-Requested-With: archmox")
		}
	}
	if unsafeMethod(r) || isWebSocket(r) {
		if err := checkOrigin(r, conn); err != nil {
			return auth.Principal{}, err
		}
	}
	p := auth.Principal{UserID: userid, Method: auth.MethodTailscale, DisplayName: decodeHeaderWords(r.Header.Get(auth.HdrTSName))}
	if capName := cfg.Tailscale.AppCapability; capName != "" {
		if raw := r.Header.Get(auth.HdrTSCaps); raw != "" {
			p.ExtraRoles = parseAppCaps(raw, capName)
		}
	}
	u, _, err := m.getUser(ctx, userid)
	switch {
	case err == nil:
		if err := userUsable(u, m.now()); err != nil {
			return auth.Principal{}, err
		}
		return p, nil
	case !api.IsCode(err, api.CodeNotFound):
		return auth.Principal{}, err
	}
	if cfg.Tailscale.Autocreate {
		if err := m.autocreate(ctx, userid, cfg.Tailscale.DefaultRoles); err != nil {
			return auth.Principal{}, err
		}
		return p, nil
	}
	if len(p.ExtraRoles) > 0 {
		// Roles granted by the tailnet policy itself; no local account.
		return p, nil
	}
	return auth.Principal{}, api.Forbidden("tailnet user %s is not mapped to an archmox user: add it to auth.tailscale.users in /etc/archmox/archmox.yaml (or enable autocreate)", login)
}

// parseAppCaps reads the Tailscale-App-Capabilities JSON
// ({"<cap>": [{"roles": [...], "path": "/..."}]}) into path -> roles.
func parseAppCaps(raw, capName string) map[string][]string {
	var caps map[string][]json.RawMessage
	if json.Unmarshal([]byte(raw), &caps) != nil {
		return nil
	}
	out := map[string][]string{}
	for _, g := range caps[capName] {
		var c tailscaleCap
		if json.Unmarshal(g, &c) != nil || len(c.Roles) == 0 {
			continue
		}
		path := NormalizePath(c.Path)
		for _, role := range c.Roles {
			if role != "" && !slices.Contains(out[path], role) {
				out[path] = append(out[path], role)
			}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// PeerLookup resolves a uid to a user name and whether it may use the
// daemon socket (member of group "archmox"). Replaced in tests.
type PeerLookup func(uid int) (name string, allowed bool, err error)

func defaultPeerLookup(uid int) (string, bool, error) {
	u, err := user.LookupId(itoa(uid))
	if err != nil {
		return "", false, err
	}
	g, err := user.LookupGroup("archmox")
	if err != nil {
		return u.Username, false, nil
	}
	gids, err := u.GroupIds()
	if err != nil {
		return u.Username, false, err
	}
	return u.Username, u.Gid == g.Gid || slices.Contains(gids, g.Gid), nil
}

func (m *Module) authPeer(ctx context.Context, conn auth.ConnInfo) (auth.Principal, error) {
	switch {
	case conn.PeerUID < 0:
		return auth.Principal{}, api.Unauthorized("authentication required")
	case conn.PeerUID == 0:
		return auth.Principal{UserID: "root@pam", Method: auth.MethodPeerCred}, nil
	}
	name, allowed, err := m.peerLookup(conn.PeerUID)
	if err != nil || !allowed {
		return auth.Principal{}, api.Unauthorized("uid %d may not use the archmox socket (must be root or in group archmox)", conn.PeerUID)
	}
	userid := name + "@pam"
	if !api.UserIDRe.MatchString(userid) {
		return auth.Principal{}, api.Unauthorized("unsupported user name %q", name)
	}
	p := auth.Principal{UserID: userid, Method: auth.MethodPeerCred}
	// A stored user record may disable the account; none is required.
	if u, _, err := m.getUser(ctx, userid); err == nil {
		if err := userUsable(u, m.now()); err != nil {
			return auth.Principal{}, err
		}
		p.DisplayName = strings.TrimSpace(u.FirstName + " " + u.LastName)
	} else if !api.IsCode(err, api.CodeNotFound) && !api.IsCode(err, api.CodeUnavailable) {
		return auth.Principal{}, err
	}
	return p, nil
}

// decodeHeaderWords decodes RFC 2047 encoded-words, which tailscale serve
// uses for non-ASCII Tailscale-User-Name values
// ("=?utf-8?q?Ionut_=E2=80=9C10nut=E2=80=9D?="). Undecodable input is
// returned unchanged.
func decodeHeaderWords(v string) string {
	if !strings.Contains(v, "=?") {
		return v
	}
	d, err := new(mime.WordDecoder).DecodeHeader(v)
	if err != nil {
		return v
	}
	return d
}
