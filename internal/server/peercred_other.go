//go:build !linux

package server

import (
	"errors"
	"net"
)

func peerUID(*net.UnixConn) (int, error) { return -1, errors.New("SO_PEERCRED is linux-only") }
