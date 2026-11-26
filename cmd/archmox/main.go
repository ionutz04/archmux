// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

// Command archmox is the CLI (qm/pct/pvesm/pvesh/pveum/pvecm-like). It is
// a client of the REST API only.
package main

import (
	"os"

	"archmox.dev/archmox/internal/cli"
)

func main() { os.Exit(cli.Main(os.Args[1:])) }
