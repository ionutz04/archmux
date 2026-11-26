// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

// Package host serves node-level endpoints: /nodes, /nodes/{node}/status,
// services, journal, DNS/time, power, host shell (termproxy), stats/RRD,
// startall/stopall. Owned by WP-core.
package host

import "archmox.dev/archmox/internal/server"

type Module struct{ server.NopModule }

func NewModule() *Module { return &Module{NopModule: server.NopModule{ModName: "host"}} }
