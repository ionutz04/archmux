// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package access

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/apply"
	"archmox.dev/archmox/internal/auth"
	"archmox.dev/archmox/internal/server"
	"archmox.dev/archmox/internal/store"
)

var keyUser = store.KeyUser

func (m *Module) userRoutes(r server.Router) {
	um := server.Perm{Path: "/access", Privs: []auth.Priv{auth.UserModify}}
	r.Add(server.Route{Method: "GET", Pattern: "/access/users", Summary: "list users (self only without User.Modify)", Handler: m.listUsersH})
	r.Add(server.Route{Method: "POST", Pattern: "/access/users", Perm: um, Summary: "create a user", Handler: m.createUser})
	r.Add(server.Route{Method: "GET", Pattern: "/access/users/{userid}", Summary: "get a user (self or User.Modify)", Handler: m.getUserH})
	r.Add(server.Route{Method: "PUT", Pattern: "/access/users/{userid}", Perm: um, Summary: "update a user", Handler: m.updateUser})
	r.Add(server.Route{Method: "DELETE", Pattern: "/access/users/{userid}", Perm: um, Summary: "delete a user, its tokens and ACL entries", Handler: m.deleteUser})

	r.Add(server.Route{Method: "GET", Pattern: "/access/users/{userid}/tokens", Summary: "list API tokens", Handler: m.listTokens})
	r.Add(server.Route{Method: "POST", Pattern: "/access/users/{userid}/tokens/{tokenid}", Summary: "create an API token (secret shown once)", Handler: m.createToken})
	r.Add(server.Route{Method: "GET", Pattern: "/access/users/{userid}/tokens/{tokenid}", Summary: "get an API token", Handler: m.getTokenH})
	r.Add(server.Route{Method: "PUT", Pattern: "/access/users/{userid}/tokens/{tokenid}", Summary: "update an API token", Handler: m.updateToken})
	r.Add(server.Route{Method: "DELETE", Pattern: "/access/users/{userid}/tokens/{tokenid}", Summary: "delete an API token", Handler: m.deleteToken})
}

// selfOr allows the caller's own user (not through a token) or priv on /access.
func selfOr(req *server.Request, userid string, priv auth.Priv) error {
	if req.Principal.UserID == userid && req.Principal.TokenID == "" {
		return nil
	}
	return req.Check("/access", priv)
}

// selfOrToken allows the user itself (also through one of its tokens) for
// token management, or User.Modify.
func selfOrToken(req *server.Request, userid string) error {
	if req.Principal.UserID == userid {
		return nil
	}
	return req.Check("/access", auth.UserModify)
}

func publicUser(u userDoc, rev uint64) api.User {
	out := u.User
	out.Password = ""
	out.Digest = api.Digest(rev)
	if out.Groups != nil {
		out.Groups = sortStrings(out.Groups)
	}
	return out
}

func (m *Module) listUsersH(req *server.Request) (any, error) {
	users, revs, err := m.listUsers(req.Context())
	if err != nil {
		return nil, err
	}
	all := req.Check("/access", auth.UserModify) == nil
	out := []api.User{}
	for i, u := range users {
		if all || u.UserID == req.Principal.UserID {
			out = append(out, publicUser(u, revs[i]))
		}
	}
	return out, nil
}

func (m *Module) getUserH(req *server.Request) (any, error) {
	userid := req.PathValue("userid")
	if err := selfOr(req, userid, auth.UserModify); err != nil {
		return nil, err
	}
	u, rev, err := m.getUser(req.Context(), userid)
	if err != nil {
		return nil, err
	}
	return publicUser(u, rev), nil
}

func (m *Module) checkGroupsExist(ctx context.Context, groups []string) error {
	st, err := m.st()
	if err != nil {
		return err
	}
	for _, g := range groups {
		if _, err := st.Get(ctx, store.KeyGroup(g)); err != nil {
			if api.IsCode(err, api.CodeNotFound) {
				return api.Validation(map[string]string{"groups": "group " + g + " does not exist"})
			}
			return err
		}
	}
	return nil
}

func validateUser(u api.User) error {
	f := map[string]string{}
	if !api.UserIDRe.MatchString(u.UserID) {
		f["userid"] = "must be name@realm with realm pam, local or tailscale"
	}
	if u.Password != "" && realmOf(u.UserID) != "local" {
		f["password"] = "only local-realm users have an archmox password"
	}
	if u.Password != "" && len(u.Password) < 8 {
		f["password"] = "at least 8 characters"
	}
	for _, g := range u.Groups {
		if !groupIDRe(g) {
			f["groups"] = "invalid group id " + g
		}
	}
	if len(f) > 0 {
		return api.Validation(f)
	}
	return nil
}

func groupIDRe(s string) bool { return api.TokenIDRe.MatchString(s) }

// putUser writes a user (create when rev == MustNotExist), hashing a
// password if one is set.
func (m *Module) putUser(ctx context.Context, u userDoc, rev uint64) (uint64, error) {
	st, err := m.st()
	if err != nil {
		return 0, err
	}
	if u.Password != "" {
		h, err := hashPassword(u.Password)
		if err != nil {
			return 0, err
		}
		u.PasswordHash = h
	}
	u.Password = ""
	u.Digest = ""
	u.Groups = sortStrings(u.Groups)
	if len(u.Groups) == 0 {
		u.Groups = nil
	}
	return putJSON(ctx, st, store.KeyUser(u.UserID), u, rev)
}

func (m *Module) createUser(req *server.Request) (any, error) {
	raw, err := readRaw(req)
	if err != nil {
		return nil, err
	}
	var in api.User
	if err := strictInto(raw, &in); err != nil {
		return nil, err
	}
	if !apply.HasField(raw, "enable") {
		in.Enable = true // OpenAPI default
	}
	in.ManagedBy = api.ManagedByAPI
	if err := validateUser(in); err != nil {
		return nil, err
	}
	if err := m.checkGroupsExist(req.Context(), in.Groups); err != nil {
		return nil, err
	}
	rev, err := m.putUser(req.Context(), userDoc{User: in}, store.MustNotExist)
	if err != nil {
		if api.IsCode(err, api.CodeConflict) {
			return nil, api.Conflict("user %s already exists", in.UserID)
		}
		return nil, err
	}
	return publicUser(userDoc{User: in}, rev), nil
}

// readRaw reads a JSON object body, keeping field presence.
func readRaw(req *server.Request) (json.RawMessage, error) {
	b, err := io.ReadAll(http.MaxBytesReader(req.W, req.HTTP.Body, 1<<20))
	if err != nil {
		return nil, api.BadRequest("reading body: %v", err)
	}
	if t := strings.TrimSpace(string(b)); t == "" {
		return json.RawMessage("{}"), nil
	}
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(b, &probe); err != nil {
		return nil, api.BadRequest("invalid JSON body: %v", err)
	}
	return b, nil
}

// strictInto decodes raw into v rejecting unknown fields.
func strictInto(raw json.RawMessage, v any) error {
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return api.BadRequest("invalid JSON body: %v", err)
	}
	return nil
}

func (m *Module) updateUser(req *server.Request) (any, error) {
	userid := req.PathValue("userid")
	raw, err := readRaw(req)
	if err != nil {
		return nil, err
	}
	var in api.User
	if err := strictInto(raw, &in); err != nil {
		return nil, err
	}
	if in.UserID != "" && in.UserID != userid {
		return nil, api.BadRequest("userid in body differs from the path")
	}
	cur, rev, err := m.getUser(req.Context(), userid)
	if err != nil {
		return nil, err
	}
	if in.Digest != "" && in.Digest != api.Digest(rev) {
		return nil, api.Conflict("user %s was modified (digest mismatch)", userid)
	}
	return m.mergeUser(req.Context(), cur, rev, raw)
}

// mergeUser overlays the fields present in raw onto cur and stores it.
func (m *Module) mergeUser(ctx context.Context, cur userDoc, rev uint64, raw json.RawMessage) (api.Updated, error) {
	var patch map[string]json.RawMessage
	_ = json.Unmarshal(raw, &patch)
	delete(patch, "digest")
	delete(patch, "userid")
	delete(patch, "managed_by")
	clean, _ := json.Marshal(patch)
	view := publicUser(cur, rev)
	view.Digest = ""
	diff, err := apply.Fields(clean, view)
	if err != nil {
		return api.Updated{}, err
	}
	if len(diff) == 0 {
		return api.Updated{Changed: false, Digest: api.Digest(rev)}, nil
	}
	var next api.User
	if err := apply.Overlay(view, clean, &next); err != nil {
		return api.Updated{}, err
	}
	next.UserID = cur.UserID
	next.ManagedBy = cur.ManagedBy
	if err := validateUser(next); err != nil {
		return api.Updated{}, err
	}
	if err := m.checkGroupsExist(ctx, next.Groups); err != nil {
		return api.Updated{}, err
	}
	doc := userDoc{User: next, PasswordHash: cur.PasswordHash}
	nrev, err := m.putUser(ctx, doc, rev)
	if err != nil {
		return api.Updated{}, err
	}
	return api.Updated{Changed: true, Digest: api.Digest(nrev)}, nil
}

func (m *Module) deleteUser(req *server.Request) (any, error) {
	return nil, m.removeUser(req.Context(), req.PathValue("userid"))
}

// removeUser deletes a user, its tokens and every ACL entry naming it.
func (m *Module) removeUser(ctx context.Context, userid string) error {
	st, err := m.st()
	if err != nil {
		return err
	}
	if err := st.Delete(ctx, store.KeyUser(userid), store.AnyRevision); err != nil {
		return err
	}
	toks, err := st.List(ctx, "/access/tokens/"+userid+"/")
	if err != nil {
		return err
	}
	for _, t := range toks {
		_ = st.Delete(ctx, t.Key, store.AnyRevision)
	}
	_, _, err = m.updateACL(ctx, func(acl []api.ACLEntry) ([]api.ACLEntry, bool, error) {
		n := len(acl)
		acl = slices.DeleteFunc(acl, func(e api.ACLEntry) bool {
			return (e.Type == api.ACLUser && e.UGID == userid) || (e.Type == api.ACLToken && strings.HasPrefix(e.UGID, userid+"!"))
		})
		return acl, len(acl) != n, nil
	})
	return err
}

// ---------------------------------------------------------------- tokens

func (m *Module) getToken(ctx context.Context, userid, tokenid string) (tokenDoc, error) {
	st, err := m.st()
	if err != nil {
		return tokenDoc{}, err
	}
	var td tokenDoc
	if _, err := getJSON(ctx, st, store.KeyToken(userid, tokenid), &td); err != nil {
		if api.IsCode(err, api.CodeNotFound) {
			return tokenDoc{}, api.NotFound("token %s!%s not found", userid, tokenid)
		}
		return tokenDoc{}, err
	}
	return td, nil
}

func tokenParams(req *server.Request) (string, string, error) {
	userid, tokenid := req.PathValue("userid"), req.PathValue("tokenid")
	if !api.UserIDRe.MatchString(userid) {
		return "", "", api.BadRequest("invalid userid %q", userid)
	}
	if tokenid != "" && !api.TokenIDRe.MatchString(tokenid) {
		return "", "", api.BadRequest("invalid tokenid %q", tokenid)
	}
	if err := selfOrToken(req, userid); err != nil {
		return "", "", err
	}
	// A token may manage only tokens of its own user, never itself escalate:
	// creating a token through a privsep token would let it widen its own
	// privileges, so tokens need User.Modify for token management.
	if req.Principal.TokenID != "" {
		if err := req.Check("/access", auth.UserModify); err != nil {
			return "", "", err
		}
	}
	return userid, tokenid, nil
}

func (m *Module) listTokens(req *server.Request) (any, error) {
	userid, _, err := tokenParams(req)
	if err != nil {
		return nil, err
	}
	st, err := m.st()
	if err != nil {
		return nil, err
	}
	ents, err := st.List(req.Context(), "/access/tokens/"+userid+"/")
	if err != nil {
		return nil, err
	}
	out := []api.APIToken{}
	for _, e := range ents {
		var td tokenDoc
		if json.Unmarshal(e.Value, &td) == nil {
			out = append(out, td.APIToken)
		}
	}
	return out, nil
}

func (m *Module) createToken(req *server.Request) (any, error) {
	userid, tokenid, err := tokenParams(req)
	if err != nil {
		return nil, err
	}
	raw, err := readRaw(req)
	if err != nil {
		return nil, err
	}
	var in api.APIToken
	if err := strictInto(raw, &in); err != nil {
		return nil, err
	}
	if userid != "root@pam" {
		if _, _, err := m.getUser(req.Context(), userid); err != nil {
			return nil, err
		}
	}
	privsep := true // default (ARCHITECTURE §8.2)
	if apply.HasField(raw, "privsep") {
		privsep = in.Privsep
	}
	secret, err := newTokenSecret()
	if err != nil {
		return nil, err
	}
	td := tokenDoc{
		APIToken: api.APIToken{TokenID: tokenid, UserID: userid, Comment: in.Comment, Expire: in.Expire,
			Privsep: privsep, CreatedAt: m.now().UTC().Truncate(1e9)},
		SecretSHA256: hashSecret(secret),
	}
	st, err := m.st()
	if err != nil {
		return nil, err
	}
	if _, err := putJSON(req.Context(), st, store.KeyToken(userid, tokenid), td, store.MustNotExist); err != nil {
		if api.IsCode(err, api.CodeConflict) {
			return nil, api.Conflict("token %s!%s already exists", userid, tokenid)
		}
		return nil, err
	}
	return api.APITokenSecret{FullTokenID: userid + "!" + tokenid, Value: secret}, nil
}

func (m *Module) getTokenH(req *server.Request) (any, error) {
	userid, tokenid, err := tokenParams(req)
	if err != nil {
		return nil, err
	}
	td, err := m.getToken(req.Context(), userid, tokenid)
	if err != nil {
		return nil, err
	}
	return td.APIToken, nil
}

func (m *Module) updateToken(req *server.Request) (any, error) {
	userid, tokenid, err := tokenParams(req)
	if err != nil {
		return nil, err
	}
	raw, err := readRaw(req)
	if err != nil {
		return nil, err
	}
	var in api.APIToken
	if err := strictInto(raw, &in); err != nil {
		return nil, err
	}
	st, err := m.st()
	if err != nil {
		return nil, err
	}
	var td tokenDoc
	rev, err := getJSON(req.Context(), st, store.KeyToken(userid, tokenid), &td)
	if err != nil {
		return nil, err
	}
	var patch map[string]json.RawMessage
	_ = json.Unmarshal(raw, &patch)
	for _, k := range []string{"tokenid", "userid", "created_at"} {
		delete(patch, k)
	}
	clean, _ := json.Marshal(patch)
	diff, err := apply.Fields(clean, td.APIToken)
	if err != nil {
		return nil, err
	}
	if len(diff) == 0 {
		return api.Updated{Changed: false, Digest: api.Digest(rev)}, nil
	}
	var next api.APIToken
	if err := apply.Overlay(td.APIToken, clean, &next); err != nil {
		return nil, err
	}
	next.TokenID, next.UserID, next.CreatedAt = td.TokenID, td.UserID, td.CreatedAt
	td.APIToken = next
	nrev, err := putJSON(req.Context(), st, store.KeyToken(userid, tokenid), td, rev)
	if err != nil {
		return nil, err
	}
	return api.Updated{Changed: true, Digest: api.Digest(nrev)}, nil
}

func (m *Module) deleteToken(req *server.Request) (any, error) {
	userid, tokenid, err := tokenParams(req)
	if err != nil {
		return nil, err
	}
	st, err := m.st()
	if err != nil {
		return nil, err
	}
	if err := st.Delete(req.Context(), store.KeyToken(userid, tokenid), store.AnyRevision); err != nil {
		return nil, err
	}
	full := userid + "!" + tokenid
	_, _, err = m.updateACL(req.Context(), func(acl []api.ACLEntry) ([]api.ACLEntry, bool, error) {
		n := len(acl)
		acl = slices.DeleteFunc(acl, func(e api.ACLEntry) bool { return e.Type == api.ACLToken && e.UGID == full })
		return acl, len(acl) != n, nil
	})
	return nil, err
}
