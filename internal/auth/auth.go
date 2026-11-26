// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

// Package auth: principals, authentication and path-based RBAC. Owned by WP-auth.
//
// Authentication methods (see docs/ARCHITECTURE.md §8):
//
//	peercred  - caller on the daemon socket; uid 0 => root@pam, other uids => <user>@pam
//	tailscale - Tailscale-User-Login forwarded by archmox-proxy (only trusted from the proxy uid)
//	ticket    - PAM/local login ticket (cookie ArchmoxAuthCookie + header CSRFPreventionToken)
//	token     - Authorization: ArchmoxAPIToken=<userid>!<tokenid>=<secret>
//	cluster   - request forwarded by another cluster member (mTLS), carrying the original principal
package auth

import (
	"context"
	"net/http"
)

type Method string

const (
	MethodPeerCred  Method = "peercred"
	MethodTailscale Method = "tailscale"
	MethodTicket    Method = "ticket"
	MethodToken     Method = "token"
	MethodCluster   Method = "cluster"
)

// Principal is the authenticated caller.
type Principal struct {
	UserID  string // "root@pam", "ionutz@pam", "ionutz.jr@gmail.com@tailscale"
	TokenID string // short token id when Method == token
	Method  Method
	// Privsep: token privileges are intersected with the user's.
	Privsep bool
	// DisplayName from Tailscale-User-Name or the user record.
	DisplayName string
	// ExtraRoles are roles granted by the request itself (Tailscale app
	// capabilities), as path -> roles. Never persisted.
	ExtraRoles map[string][]string
}

// ID is the subject used in task UPIDs, ACLs and logs: user or user!token.
func (p Principal) ID() string {
	if p.TokenID != "" {
		return p.UserID + "!" + p.TokenID
	}
	return p.UserID
}

func (p Principal) IsRoot() bool { return p.UserID == "root@pam" && p.TokenID == "" }

// Headers between archmox-proxy and archmoxd. The proxy deletes any
// client-supplied X-Archmox-* header before setting these.
const (
	HdrTSLogin  = "X-Archmox-Tailscale-Login"
	HdrTSName   = "X-Archmox-Tailscale-Name"
	HdrTSCaps   = "X-Archmox-Tailscale-Caps"
	HdrClientIP = "X-Archmox-Client-IP"
	// HdrOrigin is the origin the browser reached the proxy at
	// (scheme://host[:port]; behind tailscale serve taken from its
	// X-Forwarded-Host/-Proto, since serve rewrites Host to "localhost"
	// for unix-socket backends). The daemon compares a browser's Origin
	// header with it on unsafe methods and WebSocket upgrades (CSRF,
	// ARCHITECTURE 8.3).
	HdrOrigin = "X-Archmox-Origin"
	// HdrForwarded carries the original principal of a request forwarded by
	// another member: base64url (no padding) of the JSON encoding of
	// Principal. Honoured only when ConnInfo.ClusterPeer is set (mTLS).
	HdrForwarded = "X-Archmox-Forwarded-Principal"
	// HdrRequestedWith must be "archmox" on unsafe requests authenticated
	// by Tailscale identity (CSRF, ARCHITECTURE 8.3).
	HdrRequestedWith = "X-Requested-With"

	CookieTicket  = "ArchmoxAuthCookie"
	HdrCSRF       = "CSRFPreventionToken"
	TokenAuthPref = "ArchmoxAPIToken=" // Authorization: ArchmoxAPIToken=user@realm!id=secret
)

// Headers set by `tailscale serve` (read only by archmox-proxy).
const (
	TSHdrLogin = "Tailscale-User-Login"
	TSHdrName  = "Tailscale-User-Name"
	TSHdrPic   = "Tailscale-User-Profile-Pic"
	TSHdrCaps  = "Tailscale-App-Capabilities"
)

// ConnInfo is what the daemon knows about the transport of a request.
type ConnInfo struct {
	PeerUID     int    // SO_PEERCRED uid on unix sockets, -1 otherwise
	FromProxy   bool   // PeerUID == uid of the archmox user
	ClusterPeer string // node name when the request came over the cluster port (mTLS)
}

// Authenticator turns a request into a Principal. Returns *api.Error 401
// when no valid credential is present.
type Authenticator interface {
	Authenticate(ctx context.Context, r *http.Request, conn ConnInfo) (Principal, error)
}

// Checker evaluates ACLs.
type Checker interface {
	// Check returns nil if p holds all privs (any=false) or at least one
	// (any=true) on path, else *api.Error 403.
	Check(ctx context.Context, p Principal, path string, privs []Priv, any bool) error
	// Privileges returns the effective privileges of p on path.
	Privileges(ctx context.Context, p Principal, path string) ([]Priv, error)
	// Permissions returns path -> privileges for every path p has an ACL
	// entry on (GET /access/permissions, UI menu gating).
	Permissions(ctx context.Context, p Principal) (map[string][]Priv, error)
}

// PasswordVerifier checks username/password for a realm (pam, local).
type PasswordVerifier interface {
	Verify(ctx context.Context, realm, user, password string) error
}
