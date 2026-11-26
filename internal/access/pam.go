// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

//go:build pam

package access

import (
	"errors"

	"github.com/msteinert/pam/v2"
)

// PAMAvailable reports whether this build links libpam (build tag "pam").
const PAMAvailable = true

// pamAuthenticate runs auth + account management of service for user.
func pamAuthenticate(service, user, password string) error {
	tx, err := pam.StartFunc(service, user, func(s pam.Style, _ string) (string, error) {
		switch s {
		case pam.PromptEchoOff, pam.PromptEchoOn:
			return password, nil
		case pam.ErrorMsg, pam.TextInfo:
			return "", nil
		}
		return "", errors.New("unsupported PAM conversation style")
	})
	if err != nil {
		return err
	}
	defer tx.End()
	if err := tx.Authenticate(pam.DisallowNullAuthtok); err != nil {
		return err
	}
	return tx.AcctMgmt(pam.DisallowNullAuthtok)
}
