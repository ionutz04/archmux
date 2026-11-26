// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package system

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/apply"
	"archmox.dev/archmox/internal/auth"
	"archmox.dev/archmox/internal/config"
	"archmox.dev/archmox/internal/server"
	"archmox.dev/archmox/internal/tasks"
)

// applyHandler serves POST /apply. The plan is computed synchronously
// (dry_run returns it). Real changes run in an "apply" task whose UPID is
// returned in the result; an unchanged plan needs no task.
func (m *Module) applyHandler(req *server.Request) (any, error) {
	if m.deps.Apply == nil {
		return nil, api.Unavailable("apply registry not configured")
	}
	body, err := io.ReadAll(http.MaxBytesReader(req.W, req.HTTP.Body, 8<<20))
	if err != nil {
		return nil, api.BadRequest("reading body: %v", err)
	}
	ar, err := apply.ParseRequest(body)
	if err != nil {
		return nil, err
	}
	return m.runApply(req.Context(), ar, req.Principal, func(path string, privs []auth.Priv) error {
		return req.Check(path, privs...)
	})
}

// runApply plans ar, checks every change with check (nil = no check, used
// for the config file which is root-authored), and starts the apply task.
func (m *Module) runApply(ctx context.Context, ar *apply.Request, p auth.Principal, check func(string, []auth.Priv) error) (api.ApplyResult, error) {
	plan, err := m.deps.Apply.Plan(ctx, ar)
	if err != nil {
		return api.ApplyResult{}, err
	}
	if check != nil && !p.IsRoot() {
		if err := plan.CheckPerms(check); err != nil {
			return api.ApplyResult{}, err
		}
	}
	res := plan.Result()
	if ar.DryRun || !res.Changed {
		return res, nil
	}
	if m.deps.Tasks == nil {
		return api.ApplyResult{}, api.Unavailable("task manager not configured")
	}
	id := ar.Owner
	if id == "" {
		id = "api"
	}
	id = strings.NewReplacer(":", "_", "/", "_").Replace(id)
	user := p.ID()
	if user == "" {
		user = "root@pam"
	}
	upid, err := m.deps.Tasks.Start(ctx, tasks.Spec{Type: "apply", ID: id, User: user}, func(tctx context.Context, log tasks.Logger) error {
		// Applies never run concurrently: two plans computed from the same
		// state would otherwise race each other.
		m.applyMu.Lock()
		defer m.applyMu.Unlock()
		return plan.Execute(tctx, log.Printf)
	})
	if err != nil {
		return api.ApplyResult{}, err
	}
	res.UPID = upid
	return res, nil
}

// applyConfig reconciles the resources: section of cfg (owner "config").
func (m *Module) applyConfig(ctx context.Context, cfg *config.Config) error {
	if cfg == nil || len(cfg.ResourcesJSON) == 0 || m.deps.Apply == nil {
		return nil
	}
	ar, err := apply.ParseRequest(cfg.ResourcesJSON)
	if err != nil {
		return fmt.Errorf("config resources: %w", err)
	}
	ar.SkipMissing = true
	res, err := m.runApply(ctx, ar, auth.Principal{UserID: "root@pam", Method: auth.MethodPeerCred}, nil)
	if err != nil {
		return fmt.Errorf("config resources: %w", err)
	}
	log := server.Logger(m.deps)
	if res.UPID != "" {
		log.Info("applying config resources", "upid", res.UPID, "changes", len(res.Changes))
	} else {
		log.Info("config resources up to date")
	}
	return nil
}
