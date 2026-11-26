// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package auth

import (
	"encoding/base64"
	"encoding/json"
	"errors"
)

// EncodeForwarded encodes p for the HdrForwarded header: base64url (no
// padding) of the JSON encoding of Principal. Used by the cluster
// forwarder and fan-out; decoded by the authenticator with DecodeForwarded.
func EncodeForwarded(p Principal) (string, error) {
	b, err := json.Marshal(p)
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// DecodeForwarded is the inverse of EncodeForwarded. The returned
// principal has Method = MethodCluster. The caller must only use it when
// the transport authenticated a cluster member (ConnInfo.ClusterPeer).
func DecodeForwarded(h string) (Principal, error) {
	b, err := base64.RawURLEncoding.DecodeString(h)
	if err != nil {
		return Principal{}, errors.New("invalid forwarded principal encoding")
	}
	var p Principal
	if err := json.Unmarshal(b, &p); err != nil || p.UserID == "" {
		return Principal{}, errors.New("invalid forwarded principal")
	}
	p.Method = MethodCluster
	return p, nil
}
