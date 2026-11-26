// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"time"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/auth"
	"archmox.dev/archmox/internal/server"
)

// Forward proxies an authenticated API request (including WebSocket
// upgrades) to another member over the cluster port with the principal
// attached (server.Forward hook, §7.6). The target trusts the principal
// header only on a connection authenticated with a member certificate.
func (n *Node) Forward(w http.ResponseWriter, r *http.Request, node string, p auth.Principal) {
	d, ok := n.memberByName(node)
	if !ok {
		writeProblem(w, api.NotFound("node %s is not a cluster member", node))
		return
	}
	pj, err := json.Marshal(p)
	if err != nil {
		writeProblem(w, api.AsError(err))
		return
	}
	target := &url.URL{Scheme: "https", Host: d.Addr}
	rp := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
			pr.Out.Host = d.Addr
			pr.Out.Header.Del(auth.HdrForwarded)
			pr.Out.Header.Set(auth.HdrForwarded, string(pj))
			pr.Out.Header.Set("X-Archmox-Forwarded-By", n.id.Name)
		},
		Transport:     n.memberHTTP.Transport,
		FlushInterval: -1,
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			if errors.Is(err, context.Canceled) {
				return
			}
			writeProblem(w, api.Errorf(http.StatusBadGateway, api.CodeNodeOffline, "node %s unreachable: %v", node, err))
		},
	}
	rp.ServeHTTP(w, r)
}

// FanoutResult is one member's answer to a fan-out request.
type FanoutResult struct {
	Node   string
	Status int
	Body   []byte
	Err    error
}

// Fanout performs GET <path> (relative to /api/v1) on every member in
// parallel, as principal p, within timeout (the /cluster/resources and
// /cluster/tasks hook, §7.6). Offline members return Err.
func (n *Node) Fanout(ctx context.Context, p auth.Principal, path string, timeout time.Duration) []FanoutResult {
	if timeout <= 0 {
		timeout = 2 * time.Second
	}
	pj, _ := json.Marshal(p)
	docs := n.memberDocs()
	out := make([]FanoutResult, len(docs))
	var wg sync.WaitGroup
	for i, d := range docs {
		wg.Add(1)
		go func(i int, d memberDoc) {
			defer wg.Done()
			out[i].Node = d.Name
			fctx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()
			req, err := http.NewRequestWithContext(fctx, http.MethodGet, "https://"+d.Addr+server.Prefix+path, nil)
			if err != nil {
				out[i].Err = err
				return
			}
			req.Header.Set(auth.HdrForwarded, string(pj))
			req.Header.Set("Accept", "application/json")
			resp, err := n.memberHTTP.Do(req)
			if err != nil {
				out[i].Err = api.Errorf(http.StatusBadGateway, api.CodeNodeOffline, "node %s unreachable: %v", d.Name, err)
				return
			}
			defer resp.Body.Close()
			out[i].Status = resp.StatusCode
			out[i].Body, out[i].Err = io.ReadAll(io.LimitReader(resp.Body, 16<<20))
		}(i, d)
	}
	wg.Wait()
	return out
}

// serveForwardedAPI handles /api/v1/... on the peer listener: only member
// certificates are accepted, and the request runs through the normal API
// handler with ConnInfo.ClusterPeer set so the authenticator may trust the
// forwarded principal header.
func (n *Node) serveForwardedAPI(w http.ResponseWriter, r *http.Request, pi peerInfo) {
	hp := n.api.Load()
	if hp == nil {
		writeProblem(w, api.Unavailable("API not ready on this node"))
		return
	}
	d, ok := n.memberByID(pi.memberID)
	if pi.memberID == "" || !ok {
		r.Header.Del(auth.HdrForwarded)
		writeProblem(w, api.Unauthorized("cluster member certificate required"))
		return
	}
	ci := auth.ConnInfo{PeerUID: -1, ClusterPeer: d.Name}
	(*hp).ServeHTTP(w, r.WithContext(server.WithConnInfo(r.Context(), ci)))
}

func writeProblem(w http.ResponseWriter, e *api.Error) {
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(e.Status)
	_ = json.NewEncoder(w).Encode(e)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func decodeJSON(r *http.Request, v any) error {
	dec := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 8<<20))
	if err := dec.Decode(v); err != nil {
		return api.BadRequest("invalid JSON body: %v", err)
	}
	return nil
}

func isJSON(r *http.Request) bool {
	return strings.HasPrefix(r.Header.Get("Content-Type"), "application/json")
}
