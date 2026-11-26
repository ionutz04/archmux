// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package system

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/auth"
	"archmox.dev/archmox/internal/server"
)

// SSEHeartbeat is the interval of comment lines that keep idle SSE
// connections (and the proxies in front of them) alive.
var SSEHeartbeat = 15 * time.Second

// events streams api.Event as server-sent events. Every event is filtered
// by the caller's Audit privilege on the object it describes.
func (m *Module) events(req *server.Request) (any, error) {
	w := req.W
	fl, ok := w.(http.Flusher)
	if !ok {
		server.WriteError(w, api.Errorf(http.StatusInternalServerError, api.CodeInternal, "streaming not supported"))
		return nil, nil
	}
	if m.deps.Events == nil {
		server.WriteError(w, api.Unavailable("event bus not configured"))
		return nil, nil
	}
	var types map[string]bool
	if t := req.HTTP.URL.Query().Get("types"); t != "" {
		types = map[string]bool{}
		for _, x := range strings.Split(t, ",") {
			if x = strings.TrimSpace(x); x != "" {
				types[x] = true
			}
		}
	}
	ctx, cancel := context.WithCancel(req.Context())
	defer cancel()
	ch := m.deps.Events.Subscribe(ctx, func(e api.Event) bool { return types == nil || types[e.Type] })

	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	_, _ = fmt.Fprint(w, ": archmox events\n\n")
	fl.Flush()

	vis := newVisibility(req, m.deps.RBAC)
	tick := time.NewTicker(SSEHeartbeat)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil, nil
		case <-tick.C:
			if _, err := fmt.Fprint(w, ": ping\n\n"); err != nil {
				return nil, nil
			}
			fl.Flush()
		case e, ok := <-ch:
			if !ok {
				return nil, nil
			}
			if !vis.allowed(e) {
				continue
			}
			b, err := json.Marshal(e)
			if err != nil {
				continue
			}
			if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", sanitizeSSE(e.Type), b); err != nil {
				return nil, nil
			}
			fl.Flush()
		}
	}
}

func sanitizeSSE(s string) string {
	return strings.NewReplacer("\n", "", "\r", "").Replace(s)
}

// visibility caches permission decisions per ACL path for a short time,
// so a busy event stream doesn't evaluate ACLs for every event.
type visibility struct {
	req  *server.Request
	rbac auth.Checker
	mu   sync.Mutex
	memo map[string]visEntry
}

type visEntry struct {
	ok  bool
	exp time.Time
}

func newVisibility(req *server.Request, rbac auth.Checker) *visibility {
	return &visibility{req: req, rbac: rbac, memo: map[string]visEntry{}}
}

func (v *visibility) can(path string, priv auth.Priv) bool {
	if v.req.Principal.IsRoot() {
		return true
	}
	if v.rbac == nil {
		return false
	}
	key := path + "|" + string(priv)
	v.mu.Lock()
	defer v.mu.Unlock()
	if e, ok := v.memo[key]; ok && time.Now().Before(e.exp) {
		return e.ok
	}
	ok := v.rbac.Check(v.req.Context(), v.req.Principal, path, []auth.Priv{priv}, false) == nil
	v.memo[key] = visEntry{ok: ok, exp: time.Now().Add(10 * time.Second)}
	return ok
}

// EventPerm returns the ACL path and privilege needed to see e.
// Resource IDs follow api.Resource.ID ("qemu/100", "storage/<node>/<id>").
func EventPerm(e api.Event) (string, auth.Priv) {
	cat, _, _ := strings.Cut(e.Type, ".")
	parts := strings.Split(e.ID, "/")
	switch cat {
	case "guest":
		if len(parts) == 2 {
			return "/vms/" + parts[1], auth.VMAudit
		}
		return "/vms", auth.VMAudit
	case "node":
		return "/nodes/" + e.Node, auth.SysAudit
	case "storage":
		if len(parts) == 3 {
			return "/storage/" + parts[2], auth.DatastoreAudit
		}
		return "/storage", auth.DatastoreAudit
	case "network":
		if len(parts) == 3 {
			return "/network/" + parts[1] + "/" + parts[2], auth.NetworkAudit
		}
		return "/network/" + e.Node, auth.NetworkAudit
	case "cluster":
		return "/cluster", auth.ClusterAudit
	case "task":
		return "/nodes/" + e.Node, auth.SysAudit
	}
	return "/", auth.SysAudit
}

func (v *visibility) allowed(e api.Event) bool {
	if strings.HasPrefix(e.Type, "task.") {
		var t api.Task
		if json.Unmarshal(e.Data, &t) == nil && t.User != "" && t.User == v.req.Principal.ID() {
			return true
		}
	}
	path, priv := EventPerm(e)
	return v.can(path, priv)
}
