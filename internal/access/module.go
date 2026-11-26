// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

// Package access implements authentication (peercred, Tailscale headers,
// PAM/local tickets, API tokens, cluster-forwarded principals), RBAC
// evaluation and the /access API. Owned by WP-auth.
//
// Skeleton behaviour: only peercred root@pam is authenticated and it is
// allowed everything; everything else is 401/403.
package access

import (
	"context"
	"net/http"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/auth"
	"archmox.dev/archmox/internal/server"
)

type Module struct {
	server.NopModule
}

func NewModule() *Module { return &Module{NopModule: server.NopModule{ModName: "access"}} }

var (
	_ auth.Authenticator = (*Module)(nil)
	_ auth.Checker       = (*Module)(nil)
)

func (m *Module) Authenticate(_ context.Context, _ *http.Request, conn auth.ConnInfo) (auth.Principal, error) {
	if conn.PeerUID == 0 {
		return auth.Principal{UserID: "root@pam", Method: auth.MethodPeerCred}, nil
	}
	return auth.Principal{}, api.Unauthorized("authentication required")
}

func (m *Module) Check(_ context.Context, p auth.Principal, path string, _ []auth.Priv, _ bool) error {
	if p.IsRoot() {
		return nil
	}
	return api.Forbidden("permission check failed (%s)", path)
}

func (m *Module) Privileges(_ context.Context, p auth.Principal, _ string) ([]auth.Priv, error) {
	if p.IsRoot() {
		return auth.AllPrivs, nil
	}
	return nil, nil
}

func (m *Module) Permissions(_ context.Context, p auth.Principal) (map[string][]auth.Priv, error) {
	if p.IsRoot() {
		return map[string][]auth.Priv{"/": auth.AllPrivs}, nil
	}
	return map[string][]auth.Priv{}, nil
}
