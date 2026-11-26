// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

// Package access implements authentication (peercred, Tailscale headers,
// PAM/local tickets, API tokens, cluster-forwarded principals), RBAC
// evaluation (Proxmox semantics, ARCHITECTURE §8.4) and the /access and
// /pools API. Owned by WP-auth.
package access

import (
	"context"
	"strconv"
	"strings"
	"sync"
	"time"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/auth"
	"archmox.dev/archmox/internal/config"
	"archmox.dev/archmox/internal/server"
)

// LoginFailureDelay is the minimum duration of a failed login (§8.2).
const LoginFailureDelay = 2 * time.Second

type Module struct {
	server.NopModule
	deps *server.Deps

	mu      sync.RWMutex
	authCfg config.AuthConfig

	// Overridable for tests.
	now        func() time.Time
	failDelay  time.Duration
	peerLookup PeerLookup
	pamVerify  func(service, user, password string) error

	limiter *limiter
}

func NewModule() *Module {
	return &Module{
		NopModule:  server.NopModule{ModName: "access"},
		authCfg:    config.Defaults().Auth,
		now:        time.Now,
		failDelay:  LoginFailureDelay,
		peerLookup: defaultPeerLookup,
		pamVerify:  pamAuthenticate,
		limiter:    newLimiter(5, time.Minute),
	}
}

var (
	_ auth.Authenticator = (*Module)(nil)
	_ auth.Checker       = (*Module)(nil)
	_ server.Reloader    = (*Module)(nil)
)

// SetClock, SetFailDelay, SetPeerLookup and SetPAM replace host
// dependencies (tests).
func (m *Module) SetClock(now func() time.Time)                 { m.now = now }
func (m *Module) SetFailDelay(d time.Duration)                  { m.failDelay = d }
func (m *Module) SetPeerLookup(f PeerLookup)                    { m.peerLookup = f }
func (m *Module) SetPAM(f func(service, user, pw string) error) { m.pamVerify = f }

func (m *Module) Init(_ context.Context, d *server.Deps) error {
	m.deps = d
	if d.Config != nil {
		m.setAuthConfig(d.Config.Auth)
	}
	if d.Apply != nil && d.Store != nil {
		for _, rc := range m.reconcilers() {
			d.Apply.Register(rc)
		}
	}
	return nil
}

// Start syncs the Tailscale user mapping into the store.
func (m *Module) Start(ctx context.Context) error {
	if m.deps == nil || m.deps.Store == nil {
		return nil
	}
	if err := m.syncTailscale(ctx); err != nil {
		server.Logger(m.deps).Error("tailscale user mapping not applied", "err", err)
	}
	return nil
}

// Reload picks up the auth section and re-syncs the Tailscale mapping.
func (m *Module) Reload(ctx context.Context, cfg *config.Config) error {
	m.setAuthConfig(cfg.Auth)
	if m.deps == nil || m.deps.Store == nil {
		return nil
	}
	return m.syncTailscale(ctx)
}

func (m *Module) setAuthConfig(c config.AuthConfig) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.authCfg = c
}

func (m *Module) authConfig() config.AuthConfig {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.authCfg
}

func (m *Module) ticketLifetime() time.Duration {
	if d := m.authConfig().TicketLifetime.D(); d > 0 {
		return d
	}
	return 2 * time.Hour
}

// ---------------------------------------------------------------- Checker

func (m *Module) Check(ctx context.Context, p auth.Principal, path string, privs []auth.Priv, anyOf bool) error {
	if isSuper(p) {
		return nil
	}
	if p.UserID == "" {
		return api.Forbidden("permission check failed (%s): not authenticated", path)
	}
	if len(privs) == 0 {
		return nil
	}
	d, err := m.snapshot(ctx, p)
	if err != nil {
		return err
	}
	have := d.privs(p, path)
	missing := []string{}
	for _, x := range privs {
		if have[x] {
			if anyOf {
				return nil
			}
			continue
		}
		missing = append(missing, string(x))
	}
	if len(missing) == 0 {
		return nil
	}
	if anyOf {
		return api.Forbidden("permission check failed (%s, any of %s)", NormalizePath(path), strings.Join(missing, ", "))
	}
	return api.Forbidden("permission check failed (%s, %s)", NormalizePath(path), strings.Join(missing, ", "))
}

func (m *Module) Privileges(ctx context.Context, p auth.Principal, path string) ([]auth.Priv, error) {
	d, err := m.snapshot(ctx, p)
	if err != nil {
		return nil, err
	}
	return sortedPrivs(d.privs(p, path)), nil
}

func (m *Module) Permissions(ctx context.Context, p auth.Principal) (map[string][]auth.Priv, error) {
	if isSuper(p) {
		return map[string][]auth.Priv{"/": auth.AllPrivs}, nil
	}
	d, err := m.snapshot(ctx, p)
	if err != nil {
		return nil, err
	}
	out := map[string][]auth.Priv{}
	for _, path := range d.aclPaths(p) {
		if ps := sortedPrivs(d.privs(p, path)); len(ps) > 0 {
			out[path] = ps
		}
	}
	return out, nil
}

// ---------------------------------------------------------------- limiter

// limiter counts login failures per key in a sliding window.
type limiter struct {
	mu     sync.Mutex
	max    int
	window time.Duration
	fails  map[string][]time.Time
}

func newLimiter(max int, window time.Duration) *limiter {
	return &limiter{max: max, window: window, fails: map[string][]time.Time{}}
}

func (l *limiter) prune(key string, now time.Time) []time.Time {
	ts := l.fails[key]
	i := 0
	for i < len(ts) && now.Sub(ts[i]) >= l.window {
		i++
	}
	ts = ts[i:]
	if len(ts) == 0 {
		delete(l.fails, key)
	} else {
		l.fails[key] = ts
	}
	return ts
}

func (l *limiter) blocked(key string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.prune(key, now)) >= l.max
}

func (l *limiter) fail(key string, now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.fails[key] = append(l.prune(key, now), now)
	if len(l.fails) > 10000 { // bound memory under a spray of keys
		for k := range l.fails {
			l.prune(k, now)
		}
	}
}

func itoa(i int) string { return strconv.Itoa(i) }
