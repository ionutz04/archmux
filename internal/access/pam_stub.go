// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

//go:build !pam

package access

import "errors"

// PAMAvailable reports whether this build links libpam (build tag "pam").
const PAMAvailable = false

func pamAuthenticate(_, _, _ string) error {
	return errors.New("PAM support not compiled in (build with -tags pam)")
}
