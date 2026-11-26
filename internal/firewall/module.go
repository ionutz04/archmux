// Package firewall compiles archmox firewall rules (cluster, node, guest
// levels) into nftables tables "inet archmox" and "bridge archmox". It never
// flushes or edits tables it does not own (ufw, Docker, libvirt keep theirs).
// Owned by WP-net.
package firewall

import "archmox.dev/archmox/internal/server"

type Module struct{ server.NopModule }

func NewModule() *Module { return &Module{NopModule: server.NopModule{ModName: "firewall"}} }
