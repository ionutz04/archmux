// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

//go:build tools

// This file pins the phase 0 baseline dependencies (docs/WORKPLAN.md §3) in
// go.mod so `go mod tidy` keeps them before every work package imports them.
// It is never compiled: the "tools" build tag is not set by any build.
package main

import (
	_ "github.com/coder/websocket"
	_ "github.com/coreos/go-systemd/v22/daemon"
	_ "github.com/digitalocean/go-libvirt"
	_ "github.com/godbus/dbus/v5"
	_ "github.com/hashicorp/raft"
	_ "github.com/hashicorp/raft-boltdb/v2"
	_ "github.com/kdomanski/iso9660"
	_ "github.com/msteinert/pam/v2"
	_ "github.com/spf13/cobra"
	_ "go.etcd.io/bbolt"
	_ "golang.org/x/crypto/argon2"
	_ "gopkg.in/yaml.v3"
)
