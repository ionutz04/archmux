// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package access

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/apply"
	"archmox.dev/archmox/internal/auth"
	"archmox.dev/archmox/internal/config"
	"archmox.dev/archmox/internal/server"
	"archmox.dev/archmox/internal/store"
)

type env struct {
	t   *testing.T
	m   *Module
	srv *server.Server
	st  *store.Memory
	now time.Time
}

func newEnv(t *testing.T, mut func(*config.Config)) *env {
	t.Helper()
	cfg := config.Defaults()
	cfg.Node.Name = "n1"
	cfg.Auth.Tailscale.Users = []config.TailscaleUserMapping{{Login: "ionutz.jr@gmail.com", Roles: []string{"Administrator"}, Path: "/"}}
	if mut != nil {
		mut(cfg)
	}
	e := &env{t: t, st: store.NewMemory(), now: time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)}
	e.m = NewModule()
	e.m.SetClock(func() time.Time { return e.now })
	e.m.SetFailDelay(0)
	e.m.SetPeerLookup(func(uid int) (string, bool, error) {
		switch uid {
		case 1000:
			return "ionutz", true, nil
		case 1001:
			return "mallory", false, nil
		}
		return "", false, errors.New("unknown uid")
	})
	e.m.SetPAM(func(service, user, pw string) error {
		if service == "archmox" && user == "ionutz" && pw == "correct horse" {
			return nil
		}
		return errors.New("Authentication failure")
	})
	deps := &server.Deps{Config: cfg, Node: "n1", Store: e.st, RBAC: e.m, Apply: apply.NewRegistry(), Log: slog.New(slog.DiscardHandler)}
	e.srv = server.New(deps, e.m, e.m)
	if err := e.srv.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := e.srv.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	return e
}

type call struct {
	method, path string
	body         any
	conn         auth.ConnInfo
	hdr          map[string]string
	cookie       string
}

func (e *env) do(c call) *httptest.ResponseRecorder {
	e.t.Helper()
	var rd io.Reader
	if c.body != nil {
		if s, ok := c.body.(string); ok {
			rd = strings.NewReader(s)
		} else {
			b, _ := json.Marshal(c.body)
			rd = bytes.NewReader(b)
		}
	}
	req := httptest.NewRequest(c.method, "/api/v1"+c.path, rd)
	for k, v := range c.hdr {
		req.Header.Set(k, v)
	}
	if c.cookie != "" {
		req.AddCookie(&http.Cookie{Name: auth.CookieTicket, Value: c.cookie})
	}
	req = req.WithContext(server.WithConnInfo(req.Context(), c.conn))
	rec := httptest.NewRecorder()
	e.srv.Handler().ServeHTTP(rec, req)
	return rec
}

var (
	root  = auth.ConnInfo{PeerUID: 0}
	proxy = auth.ConnInfo{PeerUID: 977, FromProxy: true}
)

func decode[T any](t *testing.T, rec *httptest.ResponseRecorder) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
		t.Fatalf("decode %T: %v: %s", v, err, rec.Body)
	}
	return v
}

func expect(t *testing.T, rec *httptest.ResponseRecorder, code int) {
	t.Helper()
	if rec.Code != code {
		t.Fatalf("status %d, want %d: %s", rec.Code, code, rec.Body)
	}
}

func (e *env) createUser(u api.User) {
	e.t.Helper()
	expect(e.t, e.do(call{method: "POST", path: "/access/users", body: u, conn: root}), 200)
}

func (e *env) login(user, pw string) api.Ticket {
	e.t.Helper()
	rec := e.do(call{method: "POST", path: "/access/ticket", body: map[string]string{"username": user, "password": pw}, conn: proxy})
	expect(e.t, rec, 200)
	if sc := rec.Header().Get("Set-Cookie"); !strings.Contains(sc, auth.CookieTicket+"=AMX:") || !strings.Contains(sc, "HttpOnly") ||
		!strings.Contains(sc, "Secure") || !strings.Contains(sc, "SameSite=Strict") {
		e.t.Fatalf("cookie: %q", sc)
	}
	return decode[api.Ticket](e.t, rec)
}

// ---------------------------------------------------------------- peercred

func TestPeercred(t *testing.T) {
	e := newEnv(t, nil)
	me := decode[api.Me](t, e.do(call{method: "GET", path: "/access/me", conn: root}))
	if me.UserID != "root@pam" || me.Method != "peercred" || len(me.Permissions["/"]) != len(auth.AllPrivs) {
		t.Fatalf("root me: %+v", me)
	}
	// group member: authenticated, but no ACL -> 403 on admin routes
	me = decode[api.Me](t, e.do(call{method: "GET", path: "/access/me", conn: auth.ConnInfo{PeerUID: 1000}}))
	if me.UserID != "ionutz@pam" || len(me.Permissions) != 0 {
		t.Fatalf("ionutz me: %+v", me)
	}
	expect(t, e.do(call{method: "POST", path: "/access/users", body: api.User{UserID: "x@pam"}, conn: auth.ConnInfo{PeerUID: 1000}}), 403)
	expect(t, e.do(call{method: "GET", path: "/access/groups", conn: auth.ConnInfo{PeerUID: 1000}}), 403)
	// not in group archmox
	expect(t, e.do(call{method: "GET", path: "/access/me", conn: auth.ConnInfo{PeerUID: 1001}}), 401)
	// no transport identity
	expect(t, e.do(call{method: "GET", path: "/access/me", conn: auth.ConnInfo{PeerUID: -1}}), 401)
	// the proxy uid itself has no identity
	expect(t, e.do(call{method: "GET", path: "/access/me", conn: proxy}), 401)
	// a disabled stored user is refused
	e.createUser(api.User{UserID: "ionutz@pam", Enable: false})
	expect(t, e.do(call{method: "GET", path: "/access/me", conn: auth.ConnInfo{PeerUID: 1000}}), 401)
}

// ---------------------------------------------------------------- tailscale

func TestTailscaleMappingAdmin(t *testing.T) {
	e := newEnv(t, nil)
	hdr := map[string]string{auth.HdrTSLogin: "ionutz.jr@gmail.com", auth.HdrTSName: "Ionut"}
	me := decode[api.Me](t, e.do(call{method: "GET", path: "/access/me", conn: proxy, hdr: hdr}))
	if me.Method != "tailscale" || me.UserID != "ionutz.jr@gmail.com@tailscale" || me.DisplayName != "Ionut" {
		t.Fatalf("me: %+v", me)
	}
	if got := len(me.Permissions["/"]); got != len(auth.AllPrivs) {
		t.Fatalf("admin privileges on /: %d of %d (%v)", got, len(auth.AllPrivs), me.Permissions)
	}
	// tailscale serve sends non-ASCII names as RFC 2047 encoded-words
	enc := map[string]string{auth.HdrTSLogin: "ionutz.jr@gmail.com", auth.HdrTSName: "=?utf-8?q?Ionut_=E2=80=9C10nut=E2=80=9D_Ionescu?="}
	me = decode[api.Me](t, e.do(call{method: "GET", path: "/access/me", conn: proxy, hdr: enc}))
	if me.DisplayName != "Ionut “10nut” Ionescu" {
		t.Fatalf("encoded display name not decoded: %q", me.DisplayName)
	}
	// stored as managed_by tailscale
	u := decode[api.User](t, e.do(call{method: "GET", path: "/access/users/ionutz.jr@gmail.com@tailscale", conn: root}))
	if u.ManagedBy != api.ManagedByTailscale || !u.Enable {
		t.Fatalf("user: %+v", u)
	}
	// other tailnet users: no account, 403 (DECISIONS.md 4)
	rec := e.do(call{method: "GET", path: "/access/me", conn: proxy, hdr: map[string]string{auth.HdrTSLogin: "stefanzahariuc007@gmail.com"}})
	expect(t, rec, 403)
	if !strings.Contains(rec.Body.String(), "auth.tailscale.users") {
		t.Errorf("403 should explain the mapping: %s", rec.Body)
	}
	expect(t, e.do(call{method: "GET", path: "/access/users/stefanzahariuc007@gmail.com@tailscale", conn: root}), 404)
	// headers are not trusted unless the connection comes from the proxy uid
	expect(t, e.do(call{method: "GET", path: "/access/me", conn: auth.ConnInfo{PeerUID: 1001}, hdr: hdr}), 401)
	me = decode[api.Me](t, e.do(call{method: "GET", path: "/access/me", conn: auth.ConnInfo{PeerUID: 1000}, hdr: hdr}))
	if me.Method != "peercred" || me.UserID != "ionutz@pam" {
		t.Fatalf("forged header on a non-proxy connection was honoured: %+v", me)
	}
}

func TestTailscaleMappingResync(t *testing.T) {
	e := newEnv(t, nil)
	cfg := config.Defaults()
	cfg.Node.Name = "n1"
	cfg.Auth.Tailscale.Users = []config.TailscaleUserMapping{{Login: "other@example.com", Roles: []string{"VMUser"}, Path: "/vms"}}
	if err := e.srv.Reload(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	expect(t, e.do(call{method: "GET", path: "/access/users/ionutz.jr@gmail.com@tailscale", conn: root}), 404)
	acl := decode[[]api.ACLEntry](t, e.do(call{method: "GET", path: "/access/acl", conn: root}))
	if len(acl) != 1 || acl[0].UGID != "other@example.com@tailscale" || acl[0].Path != "/vms" || !acl[0].Propagate {
		t.Fatalf("acl after resync: %+v", acl)
	}
}

func TestTailscaleAutocreateAndCaps(t *testing.T) {
	e := newEnv(t, func(c *config.Config) {
		c.Auth.Tailscale.Autocreate = true
		c.Auth.Tailscale.DefaultRoles = []string{"Auditor"}
		c.Auth.Tailscale.AppCapability = "archmox.dev/cap/archmox"
	})
	me := decode[api.Me](t, e.do(call{method: "GET", path: "/access/me", conn: proxy, hdr: map[string]string{auth.HdrTSLogin: "new@example.com"}}))
	if me.UserID != "new@example.com@tailscale" || len(me.Permissions["/"]) == 0 {
		t.Fatalf("autocreated: %+v", me)
	}
	caps := `{"archmox.dev/cap/archmox":[{"roles":["VMUser"],"path":"/vms"}],"other/cap":[{"roles":["Administrator"],"path":"/"}]}`
	me = decode[api.Me](t, e.do(call{method: "GET", path: "/access/me", conn: proxy, hdr: map[string]string{auth.HdrTSLogin: "new@example.com", auth.HdrTSCaps: caps}}))
	if _, ok := me.Permissions["/vms"]; !ok || len(me.Permissions["/"]) != len(auth.BuiltinRoles["Auditor"]) {
		t.Fatalf("app capability roles: %+v", me.Permissions)
	}
}

// ---------------------------------------------------------------- tickets

func TestTicketLoginAndRenew(t *testing.T) {
	e := newEnv(t, nil)
	e.createUser(api.User{UserID: "ionutz@pam", Enable: true})
	tk := e.login("ionutz@pam", "correct horse")
	if tk.Username != "ionutz@pam" || !strings.HasPrefix(tk.Ticket, "AMX:ionutz@pam:") || tk.CSRFToken == "" {
		t.Fatalf("ticket: %+v", tk)
	}
	if !tk.Expires.Equal(e.now.Add(2 * time.Hour)) {
		t.Errorf("expires %v", tk.Expires)
	}
	me := decode[api.Me](t, e.do(call{method: "GET", path: "/access/me", conn: proxy, cookie: tk.Ticket}))
	if me.Method != "ticket" || me.UserID != "ionutz@pam" {
		t.Fatalf("me: %+v", me)
	}
	// renewal with the ticket as password
	e.now = e.now.Add(time.Hour)
	tk2 := e.login("ionutz@pam", tk.Ticket)
	if !tk2.Expires.After(tk.Expires) {
		t.Errorf("renewed ticket does not extend: %v vs %v", tk2.Expires, tk.Expires)
	}
	// a renewal ticket cannot be used for another user
	expect(t, e.do(call{method: "POST", path: "/access/ticket", body: map[string]string{"username": "root@pam", "password": tk.Ticket}, conn: proxy}), 401)
	// unknown pam user (not in the store) can't log in even with a good password
	expect(t, e.do(call{method: "POST", path: "/access/ticket", body: map[string]string{"username": "ghost@pam", "password": "correct horse"}, conn: proxy}), 401)
}

func TestTicketForgedExpiredRotated(t *testing.T) {
	e := newEnv(t, nil)
	e.createUser(api.User{UserID: "ionutz@pam", Enable: true})
	tk := e.login("ionutz@pam", "correct horse")
	get := func(ticket string) int {
		return e.do(call{method: "GET", path: "/access/me", conn: proxy, cookie: ticket}).Code
	}
	if c := get(tk.Ticket); c != 200 {
		t.Fatalf("valid ticket: %d", c)
	}
	forged := strings.Replace(tk.Ticket, "AMX:ionutz@pam:", "AMX:root@pam:", 1)
	if c := get(forged); c != 401 {
		t.Errorf("forged user: %d", c)
	}
	parts := strings.Split(tk.Ticket, ":")
	parts[2] = "ffffffff"
	if c := get(strings.Join(parts, ":")); c != 401 {
		t.Errorf("forged expiry: %d", c)
	}
	if c := get(tk.Ticket[:len(tk.Ticket)-2] + "AA"); c != 401 {
		t.Errorf("bad signature: %d", c)
	}
	if c := get("garbage"); c != 401 {
		t.Errorf("garbage: %d", c)
	}
	// one rotation: previous key still valid
	if _, err := e.m.keys(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	if c := get(tk.Ticket); c != 200 {
		t.Errorf("after one rotation: %d", c)
	}
	// two rotations: key gone
	if _, err := e.m.keys(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	if c := get(tk.Ticket); c != 401 {
		t.Errorf("after two rotations: %d", c)
	}
	// expiry
	tk = e.login("ionutz@pam", "correct horse")
	e.now = e.now.Add(2*time.Hour + time.Second)
	if c := get(tk.Ticket); c != 401 {
		t.Errorf("expired: %d", c)
	}
	// automatic rotation after 24h
	ks1, _ := e.m.keys(context.Background(), false)
	e.now = e.now.Add(KeyRotation)
	ks2, _ := e.m.keys(context.Background(), false)
	if bytes.Equal(ks1.Current.Key, ks2.Current.Key) || ks2.Previous == nil || !bytes.Equal(ks2.Previous.Key, ks1.Current.Key) {
		t.Errorf("keys not rotated after %v", KeyRotation)
	}
}

func TestLoginFailureDelayAndRateLimit(t *testing.T) {
	e := newEnv(t, nil)
	e.createUser(api.User{UserID: "ionutz@pam", Enable: true})
	e.m.SetFailDelay(LoginFailureDelay)
	start := time.Now()
	expect(t, e.do(call{method: "POST", path: "/access/ticket", body: map[string]string{"username": "ionutz@pam", "password": "wrong"}, conn: proxy}), 401)
	if d := time.Since(start); d < LoginFailureDelay {
		t.Errorf("failure took %v, want >= %v", d, LoginFailureDelay)
	}
	e.m.SetFailDelay(0)
	bad := call{method: "POST", path: "/access/ticket", body: map[string]string{"username": "ionutz@pam", "password": "wrong"}, conn: proxy,
		hdr: map[string]string{auth.HdrClientIP: "100.64.0.9"}}
	for i := 0; i < 5; i++ {
		expect(t, e.do(bad), 401)
	}
	expect(t, e.do(bad), 429)
	// correct password is still refused while limited
	good := bad
	good.body = map[string]string{"username": "ionutz@pam", "password": "correct horse"}
	expect(t, e.do(good), 429)
	// another client is not affected
	good.hdr = map[string]string{auth.HdrClientIP: "100.64.0.10"}
	expect(t, e.do(good), 200)
	// window passes
	e.now = e.now.Add(time.Minute + time.Second)
	good.hdr = map[string]string{auth.HdrClientIP: "100.64.0.9"}
	expect(t, e.do(good), 200)
}

func TestLocalRealm(t *testing.T) {
	e := newEnv(t, nil)
	e.createUser(api.User{UserID: "ops@local", Enable: true, Password: "s3cret-pass"})
	u := decode[api.User](t, e.do(call{method: "GET", path: "/access/users/ops@local", conn: root}))
	if u.Password != "" {
		t.Fatal("password returned")
	}
	raw, _ := e.st.Get(context.Background(), store.KeyUser("ops@local"))
	if strings.Contains(string(raw.Value), "s3cret") || !strings.Contains(string(raw.Value), "$argon2id$") {
		t.Fatalf("stored user: %s", raw.Value)
	}
	e.login("ops@local", "s3cret-pass")
	expect(t, e.do(call{method: "POST", path: "/access/ticket", body: map[string]string{"username": "ops@local", "password": "nope"}, conn: proxy}), 401)
	// change own password through a ticket session
	tk := e.login("ops@local", "s3cret-pass")
	rec := e.do(call{method: "PUT", path: "/access/password", body: map[string]string{"userid": "ops@local", "password": "n3w-password"},
		conn: proxy, cookie: tk.Ticket, hdr: map[string]string{auth.HdrCSRF: tk.CSRFToken}})
	expect(t, rec, 204)
	e.login("ops@local", "n3w-password")
}

// ---------------------------------------------------------------- CSRF

func TestCSRF(t *testing.T) {
	e := newEnv(t, nil)
	e.createUser(api.User{UserID: "ionutz@pam", Enable: true})
	expect(t, e.do(call{method: "PUT", path: "/access/acl", conn: root,
		body: api.ACLEntry{Path: "/", Type: api.ACLUser, UGID: "ionutz@pam", RoleID: "Administrator", Propagate: true}}), 200)
	tk := e.login("ionutz@pam", "correct horse")
	body := api.Group{GroupID: "g1"}

	// ticket: POST without CSRF token -> 403
	expect(t, e.do(call{method: "POST", path: "/access/groups", body: body, conn: proxy, cookie: tk.Ticket}), 403)
	// wrong token -> 403
	expect(t, e.do(call{method: "POST", path: "/access/groups", body: body, conn: proxy, cookie: tk.Ticket,
		hdr: map[string]string{auth.HdrCSRF: "1:abc"}}), 403)
	// foreign Origin -> 403
	expect(t, e.do(call{method: "POST", path: "/access/groups", body: body, conn: proxy, cookie: tk.Ticket,
		hdr: map[string]string{auth.HdrCSRF: tk.CSRFToken, "Origin": "https://evil.example", auth.HdrOrigin: "https://omarchyhq.tailf118d9.ts.net:8006"}}), 403)
	// matching Origin -> OK
	expect(t, e.do(call{method: "POST", path: "/access/groups", body: body, conn: proxy, cookie: tk.Ticket,
		hdr: map[string]string{auth.HdrCSRF: tk.CSRFToken, "Origin": "https://omarchyhq.tailf118d9.ts.net:8006", auth.HdrOrigin: "https://omarchyhq.tailf118d9.ts.net:8006"}}), 200)
	// GET needs no CSRF token
	expect(t, e.do(call{method: "GET", path: "/access/groups", conn: proxy, cookie: tk.Ticket}), 200)

	// tailscale: POST without X-Requested-With -> 403
	ts := map[string]string{auth.HdrTSLogin: "ionutz.jr@gmail.com"}
	expect(t, e.do(call{method: "POST", path: "/access/groups", body: api.Group{GroupID: "g2"}, conn: proxy, hdr: ts}), 403)
	ts[auth.HdrRequestedWith] = "archmox"
	ts["Origin"] = "https://evil.example"
	ts[auth.HdrOrigin] = "https://omarchyhq.tailf118d9.ts.net:8006"
	expect(t, e.do(call{method: "POST", path: "/access/groups", body: api.Group{GroupID: "g2"}, conn: proxy, hdr: ts}), 403)
	delete(ts, "Origin")
	expect(t, e.do(call{method: "POST", path: "/access/groups", body: api.Group{GroupID: "g2"}, conn: proxy, hdr: ts}), 200)

	// tailscale on a non-default port: the browser's own origin passes
	ts["Origin"] = "https://omarchyhq.tailf118d9.ts.net:8006"
	expect(t, e.do(call{method: "POST", path: "/access/groups", body: api.Group{GroupID: "g4"}, conn: proxy, hdr: ts}), 200)
	ts["Origin"] = "https://omarchyhq.tailf118d9.ts.net" // port dropped
	expect(t, e.do(call{method: "POST", path: "/access/groups", body: api.Group{GroupID: "g5"}, conn: proxy, hdr: ts}), 403)

	// WebSocket upgrades are GETs but get the Origin check (CSWSH)
	ws := map[string]string{auth.HdrTSLogin: "ionutz.jr@gmail.com", "Upgrade": "websocket", "Connection": "Upgrade",
		auth.HdrOrigin: "https://omarchyhq.tailf118d9.ts.net:8006", "Origin": "https://evil.example"}
	expect(t, e.do(call{method: "GET", path: "/access/groups", conn: proxy, hdr: ws}), 403)
	ws["Origin"] = "https://omarchyhq.tailf118d9.ts.net:8006"
	expect(t, e.do(call{method: "GET", path: "/access/groups", conn: proxy, hdr: ws}), 200)
	ws = map[string]string{"Upgrade": "websocket", "Connection": "Upgrade",
		auth.HdrOrigin: "https://omarchyhq.tailf118d9.ts.net:8006", "Origin": "https://evil.example"}
	expect(t, e.do(call{method: "GET", path: "/access/groups", conn: proxy, cookie: tk.Ticket, hdr: ws}), 403)
	ws["Origin"] = "https://omarchyhq.tailf118d9.ts.net:8006"
	expect(t, e.do(call{method: "GET", path: "/access/groups", conn: proxy, cookie: tk.Ticket, hdr: ws}), 200)

	// token and peercred are exempt
	expect(t, e.do(call{method: "POST", path: "/access/groups", body: api.Group{GroupID: "g3"}, conn: root}), 200)
}

// ---------------------------------------------------------------- tokens

func TestAPITokens(t *testing.T) {
	e := newEnv(t, nil)
	e.createUser(api.User{UserID: "ci@pam", Enable: true})
	expect(t, e.do(call{method: "PUT", path: "/access/acl", conn: root,
		body: api.ACLEntry{Path: "/", Type: api.ACLUser, UGID: "ci@pam", RoleID: "Administrator", Propagate: true}}), 200)
	exp := e.now.Add(time.Hour)
	sec := decode[api.APITokenSecret](t, e.do(call{method: "POST", path: "/access/users/ci@pam/tokens/ansible", body: map[string]any{"comment": "ansible", "expire": exp}, conn: root}))
	if sec.FullTokenID != "ci@pam!ansible" || len(sec.Value) < 40 {
		t.Fatalf("secret: %+v", sec)
	}
	// shown once: GET has no secret; the store has only the hash
	rec := e.do(call{method: "GET", path: "/access/users/ci@pam/tokens/ansible", conn: root})
	expect(t, rec, 200)
	if strings.Contains(rec.Body.String(), sec.Value) {
		t.Fatal("secret returned by GET")
	}
	tokDoc := decode[api.APIToken](t, rec)
	if !tokDoc.Privsep {
		t.Error("privsep should default to true")
	}
	ent, _ := e.st.Get(context.Background(), store.KeyToken("ci@pam", "ansible"))
	if strings.Contains(string(ent.Value), sec.Value) || !strings.Contains(string(ent.Value), hashSecret(sec.Value)) {
		t.Fatalf("stored token: %s", ent.Value)
	}
	// duplicate
	expect(t, e.do(call{method: "POST", path: "/access/users/ci@pam/tokens/ansible", conn: root}), 409)

	authz := map[string]string{"Authorization": auth.TokenAuthPref + sec.FullTokenID + "=" + sec.Value}
	me := decode[api.Me](t, e.do(call{method: "GET", path: "/access/me", conn: proxy, hdr: authz}))
	if me.Method != "token" || me.TokenID != "ansible" || len(me.Permissions) != 0 {
		t.Fatalf("privsep token without token ACL should have no privileges: %+v", me)
	}
	// grant the token a role; intersection with the user's Administrator
	expect(t, e.do(call{method: "PUT", path: "/access/acl", conn: root,
		body: api.ACLEntry{Path: "/vms", Type: api.ACLToken, UGID: "ci@pam!ansible", RoleID: "VMAdmin", Propagate: true}}), 200)
	me = decode[api.Me](t, e.do(call{method: "GET", path: "/access/me", conn: proxy, hdr: authz}))
	if len(me.Permissions["/vms"]) != len(auth.BuiltinRoles["VMAdmin"]) {
		t.Fatalf("token privileges: %+v", me.Permissions)
	}
	// unsafe method with a token needs no CSRF header
	expect(t, e.do(call{method: "PUT", path: "/access/users/ci@pam/tokens/ansible", body: map[string]any{"comment": "x"}, conn: proxy, hdr: authz}), 403) // tokens need User.Modify to manage tokens
	// wrong secret
	expect(t, e.do(call{method: "GET", path: "/access/me", conn: proxy, hdr: map[string]string{"Authorization": auth.TokenAuthPref + sec.FullTokenID + "=AAAA"}}), 401)
	// malformed
	expect(t, e.do(call{method: "GET", path: "/access/me", conn: proxy, hdr: map[string]string{"Authorization": "Bearer x"}}), 401)
	// expiry is enforced
	e.now = exp.Add(time.Second)
	expect(t, e.do(call{method: "GET", path: "/access/me", conn: proxy, hdr: authz}), 401)
	// deleting the token removes its ACL entries
	expect(t, e.do(call{method: "DELETE", path: "/access/users/ci@pam/tokens/ansible", conn: root}), 204)
	acl := decode[[]api.ACLEntry](t, e.do(call{method: "GET", path: "/access/acl", conn: root}))
	for _, a := range acl {
		if a.Type == api.ACLToken {
			t.Fatalf("token ACL left behind: %+v", a)
		}
	}
}

func TestUsersGroupsRolesACLPools(t *testing.T) {
	e := newEnv(t, nil)
	expect(t, e.do(call{method: "POST", path: "/access/groups", body: api.Group{GroupID: "admins", Comment: "a"}, conn: root}), 200)
	e.createUser(api.User{UserID: "ionutz@pam", Enable: true, Groups: []string{"admins"}})
	expect(t, e.do(call{method: "POST", path: "/access/users", body: api.User{UserID: "x@pam", Groups: []string{"nope"}}, conn: root}), 422)
	expect(t, e.do(call{method: "POST", path: "/access/users", body: api.User{UserID: "bad"}, conn: root}), 422)
	expect(t, e.do(call{method: "POST", path: "/access/users", body: api.User{UserID: "ionutz@pam"}, conn: root}), 409)

	g := decode[api.Group](t, e.do(call{method: "GET", path: "/access/groups/admins", conn: root}))
	if len(g.Members) != 1 || g.Members[0] != "ionutz@pam" {
		t.Fatalf("members: %+v", g)
	}
	// partial update keeps unspecified fields
	up := decode[api.Updated](t, e.do(call{method: "PUT", path: "/access/users/ionutz@pam", body: map[string]any{"email": "i@x"}, conn: root}))
	if !up.Changed {
		t.Fatal("update not changed")
	}
	up = decode[api.Updated](t, e.do(call{method: "PUT", path: "/access/users/ionutz@pam", body: map[string]any{"email": "i@x"}, conn: root}))
	if up.Changed {
		t.Fatal("same update changed")
	}
	u := decode[api.User](t, e.do(call{method: "GET", path: "/access/users/ionutz@pam", conn: root}))
	if !u.Enable || u.Email != "i@x" || len(u.Groups) != 1 {
		t.Fatalf("user after update: %+v", u)
	}
	expect(t, e.do(call{method: "PUT", path: "/access/users/ionutz@pam", body: map[string]any{"email": "j@x", "digest": "1"}, conn: root}), 409)

	// roles
	expect(t, e.do(call{method: "POST", path: "/access/roles", body: api.Role{RoleID: "Administrator"}, conn: root}), 409)
	expect(t, e.do(call{method: "POST", path: "/access/roles", body: api.Role{RoleID: "R", Privs: []string{"VM.Bogus"}}, conn: root}), 422)
	expect(t, e.do(call{method: "POST", path: "/access/roles", body: api.Role{RoleID: "Snap", Privs: []string{"VM.Snapshot", "VM.Audit"}}, conn: root}), 200)
	expect(t, e.do(call{method: "PUT", path: "/access/roles/Administrator", body: api.Role{Privs: []string{}}, conn: root}), 409)
	roles := decode[[]api.Role](t, e.do(call{method: "GET", path: "/access/roles", conn: auth.ConnInfo{PeerUID: 1000}}))
	if len(roles) != len(auth.BuiltinRoles)+1 {
		t.Fatalf("roles: %d", len(roles))
	}

	// ACL: group grant, idempotent put, unknown role, delete
	entry := api.ACLEntry{Path: "/vms", Type: api.ACLGroup, UGID: "admins", RoleID: "Snap", Propagate: true}
	if up := decode[api.Updated](t, e.do(call{method: "PUT", path: "/access/acl", body: entry, conn: root})); !up.Changed {
		t.Fatal("acl add not changed")
	}
	if up := decode[api.Updated](t, e.do(call{method: "PUT", path: "/access/acl", body: entry, conn: root})); up.Changed {
		t.Fatal("acl re-add changed")
	}
	expect(t, e.do(call{method: "PUT", path: "/access/acl", body: api.ACLEntry{Path: "/", Type: api.ACLGroup, UGID: "admins", RoleID: "Nope"}, conn: root}), 422)
	expect(t, e.do(call{method: "PUT", path: "/access/acl", body: api.ACLEntry{Path: "/", Type: api.ACLGroup, UGID: "ghosts", RoleID: "Auditor"}, conn: root}), 422)
	perms := decode[map[string][]string](t, e.do(call{method: "GET", path: "/access/permissions?userid=ionutz@pam&path=/vms/100", conn: root}))
	if len(perms["/vms/100"]) != 2 {
		t.Fatalf("permissions: %+v", perms)
	}
	// the user can now see and do snapshots but not create groups
	ionutz := auth.ConnInfo{PeerUID: 1000}
	expect(t, e.do(call{method: "GET", path: "/access/groups", conn: ionutz}), 403)
	// self access works without User.Modify
	expect(t, e.do(call{method: "GET", path: "/access/users/ionutz@pam", conn: ionutz}), 200)
	expect(t, e.do(call{method: "GET", path: "/access/users/root@pam", conn: ionutz}), 403)
	list := decode[[]api.User](t, e.do(call{method: "GET", path: "/access/users", conn: ionutz}))
	if len(list) != 1 {
		t.Fatalf("self list: %+v", list)
	}

	// pools
	expect(t, e.do(call{method: "POST", path: "/pools", body: api.Pool{PoolID: "lab", VMs: []api.VMID{9001}}, conn: root}), 200)
	expect(t, e.do(call{method: "POST", path: "/pools", body: api.Pool{PoolID: "lab2", VMs: []api.VMID{9001}}, conn: root}), 409)
	expect(t, e.do(call{method: "PUT", path: "/access/acl", body: api.ACLEntry{Path: "/pool/lab", Type: api.ACLUser, UGID: "ionutz@pam", RoleID: "VMUser", Propagate: true}, conn: root}), 200)
	perms = decode[map[string][]string](t, e.do(call{method: "GET", path: "/access/permissions?path=/vms/9001", conn: ionutz}))
	if !containsStr(perms["/vms/9001"], "VM.PowerMgmt") {
		t.Fatalf("pool member privileges: %+v", perms)
	}
	expect(t, e.do(call{method: "DELETE", path: "/pools/lab", conn: root}), 409)
	expect(t, e.do(call{method: "PUT", path: "/pools/lab", body: map[string]any{"vms": []int{9001}, "delete": true}, conn: root}), 200)
	expect(t, e.do(call{method: "DELETE", path: "/pools/lab", conn: root}), 204)

	// deleting a group removes it from users and the ACL
	expect(t, e.do(call{method: "DELETE", path: "/access/groups/admins", conn: root}), 204)
	u = decode[api.User](t, e.do(call{method: "GET", path: "/access/users/ionutz@pam", conn: root}))
	if len(u.Groups) != 0 {
		t.Fatalf("groups after delete: %+v", u.Groups)
	}
	acl := decode[[]api.ACLEntry](t, e.do(call{method: "GET", path: "/access/acl", conn: root}))
	for _, a := range acl {
		if a.UGID == "admins" {
			t.Fatalf("group ACL left behind: %+v", a)
		}
	}
	// realms are public
	realms := decode[[]api.Realm](t, e.do(call{method: "GET", path: "/access/realms", conn: auth.ConnInfo{PeerUID: -1}}))
	if len(realms) != 3 {
		t.Fatalf("realms: %+v", realms)
	}
}

func containsStr(s []string, x string) bool {
	for _, v := range s {
		if v == x {
			return true
		}
	}
	return false
}
