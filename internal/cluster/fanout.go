// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package cluster

import (
	"context"
	"encoding/json"
	"time"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/auth"
)

// FanoutTimeout bounds the /cluster/resources and /cluster/tasks fan-out
// per member.
const FanoutTimeout = 3 * time.Second

// RemoteResources is the system.ClusterResourceSource: it asks every other
// member for GET /cluster/resources as principal p and keeps only the rows
// each member is authoritative for (Node == member). The member answers
// without fanning out again (its principal is Method cluster). An
// unreachable member is reported as a node row with status "offline".
func (n *Node) RemoteResources(ctx context.Context, p auth.Principal) ([]api.Resource, error) {
	var out []api.Resource
	for _, r := range n.Fanout(ctx, p, "/cluster/resources", FanoutTimeout) {
		if r.Node == n.id.Name {
			continue
		}
		var rows []api.Resource
		if r.Err != nil || r.Status != 200 || json.Unmarshal(r.Body, &rows) != nil {
			if r.Err != nil || r.Status >= 500 {
				out = append(out, api.Resource{ID: "node/" + r.Node, Type: "node", Node: r.Node, Name: r.Node, Status: string(api.NodeOffline)})
			}
			continue
		}
		for _, row := range rows {
			if row.Node == r.Node {
				out = append(out, row)
			}
		}
	}
	return out, nil
}

// RemoteTasks is the system.TaskSource for GET /cluster/tasks: the tasks
// of every other member, as principal p (each member filters by its own
// RBAC).
func (n *Node) RemoteTasks(ctx context.Context, p auth.Principal) ([]api.Task, error) {
	var out []api.Task
	for _, r := range n.Fanout(ctx, p, "/cluster/tasks", FanoutTimeout) {
		if r.Node == n.id.Name || r.Err != nil || r.Status != 200 {
			continue
		}
		var list []api.Task
		if json.Unmarshal(r.Body, &list) != nil {
			continue
		}
		for _, t := range list {
			if t.Node == r.Node {
				out = append(out, t)
			}
		}
	}
	return out, nil
}
