// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

// Package version carries build metadata. Values are set with
// -ldflags "-X archmox.dev/archmox/internal/version.Version=...".
package version

var (
	Version = "0.0.0-dev"
	Commit  = "unknown"
)

// APIVersion is the REST API path version (/api/v1).
const APIVersion = "v1"

// ProtocolVersion is the cluster peer protocol version. Nodes refuse to
// join a cluster whose protocol version differs in the major number.
const ProtocolVersion = "1.0"
