// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

//go:build !linux

package server

import (
	"errors"
	"net"
)

func peerUID(*net.UnixConn) (int, error) { return -1, errors.New("SO_PEERCRED is linux-only") }
