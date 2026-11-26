// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package network

import (
	"context"

	"archmox.dev/archmox/internal/api"
)

// Resources returns live /cluster/resources rows for the networks archmox
// manages on this node (created or adopted), with status "active" or
// "inactive". Discovered networks and physical NICs are not resources:
// the store has no row for them, so they are left out here as well.
func (m *Module) Resources(ctx context.Context) ([]api.Resource, error) {
	if m.ready() != nil {
		return nil, nil
	}
	list, err := m.view(ctx)
	if err != nil {
		return nil, err
	}
	var out []api.Resource
	for _, c := range list {
		if c.Digest == "" { // physical NIC or discovered libvirt network
			continue
		}
		status := "inactive"
		if c.Active {
			status = "active"
		}
		out = append(out, api.Resource{ID: "network/" + m.node + "/" + c.ID, Type: "network", Node: m.node, Name: c.ID, Status: status, ManagedBy: c.ManagedBy})
	}
	return out, nil
}
