// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package access

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"time"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/store"
)

// Ticket format (ARCHITECTURE §8.2):
//
//	AMX:<userid>:<expiry-hex>::<base64url HMAC-SHA256(key, "AMX:<userid>:<expiry-hex>")>
//
// The HMAC key lives in the replicated store (/access/authkeys). It is
// rotated every KeyRotation; the previous key stays valid so tickets
// survive one rotation. CSRF tokens are "<issued-hex>:<HMAC(key,
// "CSRF:<userid>:<issued-hex>")>" and are bound to the ticket's user.

// KeyRotation is the HMAC key rotation interval.
const KeyRotation = 24 * time.Hour

const ticketPrefix = "AMX:"

type authKey struct {
	Key     []byte    `json:"key"`
	Created time.Time `json:"created"`
}

type authKeys struct {
	Current  authKey  `json:"current"`
	Previous *authKey `json:"previous,omitempty"`
}

func newAuthKey(now time.Time) (authKey, error) {
	k := make([]byte, 32)
	if _, err := rand.Read(k); err != nil {
		return authKey{}, err
	}
	return authKey{Key: k, Created: now.UTC()}, nil
}

// keys returns the current ticket keys, creating or rotating them when
// needed (CAS on the store document; a lost race re-reads).
func (m *Module) keys(ctx context.Context, force bool) (authKeys, error) {
	st, err := m.st()
	if err != nil {
		return authKeys{}, err
	}
	for attempt := 0; attempt < 5; attempt++ {
		var ks authKeys
		rev, err := getJSON(ctx, st, store.KeyAuthKeys, &ks)
		switch {
		case api.IsCode(err, api.CodeNotFound):
			k, err := newAuthKey(m.now())
			if err != nil {
				return authKeys{}, err
			}
			ks = authKeys{Current: k}
			if _, err := putJSON(ctx, st, store.KeyAuthKeys, ks, store.MustNotExist); err != nil {
				if api.IsCode(err, api.CodeConflict) {
					continue
				}
				return authKeys{}, err
			}
			return ks, nil
		case err != nil:
			return authKeys{}, err
		}
		if !force && m.now().Sub(ks.Current.Created) < KeyRotation {
			return ks, nil
		}
		k, err := newAuthKey(m.now())
		if err != nil {
			return authKeys{}, err
		}
		prev := ks.Current
		ks = authKeys{Current: k, Previous: &prev}
		if _, err := putJSON(ctx, st, store.KeyAuthKeys, ks, rev); err != nil {
			if api.IsCode(err, api.CodeConflict) {
				force = false
				continue
			}
			return authKeys{}, err
		}
		return ks, nil
	}
	return authKeys{}, api.Conflict("could not update ticket keys")
}

func mac(key []byte, msg string) string {
	h := hmac.New(sha256.New, key)
	h.Write([]byte(msg))
	return base64.RawURLEncoding.EncodeToString(h.Sum(nil))
}

// issueTicket creates a ticket and CSRF token for userid.
func (m *Module) issueTicket(ctx context.Context, userid string) (api.Ticket, error) {
	ks, err := m.keys(ctx, false)
	if err != nil {
		return api.Ticket{}, err
	}
	now := m.now()
	exp := now.Add(m.ticketLifetime()).Truncate(time.Second)
	body := fmt.Sprintf("%s%s:%x", ticketPrefix, userid, exp.Unix())
	t := body + "::" + mac(ks.Current.Key, body)
	issued := fmt.Sprintf("%x", now.Unix())
	csrf := issued + ":" + mac(ks.Current.Key, "CSRF:"+userid+":"+issued)
	return api.Ticket{Username: userid, Ticket: t, CSRFToken: csrf, Expires: exp.UTC()}, nil
}

// verifyTicket returns the userid of a valid, unexpired ticket.
func (m *Module) verifyTicket(ctx context.Context, t string) (string, error) {
	bad := api.Unauthorized("invalid or expired ticket")
	if !strings.HasPrefix(t, ticketPrefix) {
		return "", bad
	}
	parts := strings.Split(t, ":")
	// AMX, userid, expiry, "", sig
	if len(parts) != 5 || parts[3] != "" {
		return "", bad
	}
	userid, expHex, sig := parts[1], parts[2], parts[4]
	if !api.UserIDRe.MatchString(userid) {
		return "", bad
	}
	exp, err := strconv.ParseInt(expHex, 16, 64)
	if err != nil {
		return "", bad
	}
	if m.now().Unix() >= exp {
		return "", bad
	}
	ks, err := m.keys(ctx, false)
	if err != nil {
		return "", err
	}
	body := ticketPrefix + userid + ":" + expHex
	if !ks.matches(body, sig) {
		return "", bad
	}
	return userid, nil
}

// verifyCSRF checks a CSRF token for userid.
func (m *Module) verifyCSRF(ctx context.Context, userid, tok string) bool {
	issued, sig, ok := strings.Cut(tok, ":")
	if !ok || issued == "" || sig == "" {
		return false
	}
	ts, err := strconv.ParseInt(issued, 16, 64)
	if err != nil {
		return false
	}
	age := m.now().Sub(time.Unix(ts, 0))
	if age < -5*time.Minute || age > m.ticketLifetime()+5*time.Minute {
		return false
	}
	ks, err := m.keys(ctx, false)
	if err != nil {
		return false
	}
	return ks.matches("CSRF:"+userid+":"+issued, sig)
}

func (ks authKeys) matches(body, sig string) bool {
	cands := [][]byte{ks.Current.Key}
	if ks.Previous != nil {
		cands = append(cands, ks.Previous.Key)
	}
	for _, k := range cands {
		if subtle.ConstantTimeCompare([]byte(mac(k, body)), []byte(sig)) == 1 {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------- tokens

// parseTokenHeader splits "ArchmoxAPIToken=<userid>!<tokenid>=<secret>".
func parseTokenHeader(v string) (userid, tokenid, secret string, ok bool) {
	rest, found := strings.CutPrefix(v, "ArchmoxAPIToken=")
	if !found {
		return "", "", "", false
	}
	bang := strings.LastIndexByte(rest, '!')
	if bang < 0 {
		return "", "", "", false
	}
	userid = rest[:bang]
	tokenid, secret, ok = strings.Cut(rest[bang+1:], "=")
	if !ok || !api.UserIDRe.MatchString(userid) || !api.TokenIDRe.MatchString(tokenid) || secret == "" {
		return "", "", "", false
	}
	return userid, tokenid, secret, true
}

func newTokenSecret() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func hashSecret(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}
