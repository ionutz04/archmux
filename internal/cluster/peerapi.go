// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package cluster

import (
	"net/http"
	"strings"

	"archmox.dev/archmox/internal/api"
)

// peerHandler is the HTTP side of the cluster port (§7.8).
//
//	GET  /peer/v1/hello          TLS; caller must be a tagged tailnet peer (WhoIs)
//	POST /peer/v1/join-offer     mTLS member cert of the offered cluster + WhoIs tag
//	POST /peer/v1/join           TLS + single-use secret; client cert pinned to the hello fingerprint
//	POST /peer/v1/join-decline   same binding as join
//	GET  /peer/v1/ping           member
//	POST /peer/v1/store/apply    member (follower -> leader writes)
//	GET  /peer/v1/store/index    member (read barrier)
//	POST /peer/v1/renew          member (certificate renewal)
//	POST /peer/v1/leader/{op}    member (leader-only operations)
//	*    /api/v1/...             member (forwarded API with principal)
func (n *Node) peerHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /peer/v1/hello", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := n.tagged(r.Context(), r.RemoteAddr); !ok {
			writeProblem(w, api.Forbidden("caller is not a tagged tailnet peer"))
			return
		}
		writeJSON(w, http.StatusOK, n.hello())
	})
	mux.HandleFunc("POST /peer/v1/join-offer", func(w http.ResponseWriter, r *http.Request) {
		var o joinOffer
		if err := decodeJSON(r, &o); err != nil {
			writeProblem(w, api.AsError(err))
			return
		}
		reply, err := n.handleJoinOffer(r.Context(), r, n.tr.peerInfoOf(r), o)
		if err != nil {
			writeProblem(w, api.AsError(err))
			return
		}
		writeJSON(w, http.StatusAccepted, reply)
	})
	mux.HandleFunc("POST /peer/v1/join", func(w http.ResponseWriter, r *http.Request) {
		var req joinRequest
		if err := decodeJSON(r, &req); err != nil {
			writeProblem(w, api.AsError(err))
			return
		}
		resp, err := n.handleJoin(r.Context(), n.tr.peerInfoOf(r), req)
		if err != nil {
			writeProblem(w, api.AsError(err))
			return
		}
		writeJSON(w, http.StatusOK, resp)
	})
	mux.HandleFunc("POST /peer/v1/join-decline", func(w http.ResponseWriter, r *http.Request) {
		var d joinDecline
		if err := decodeJSON(r, &d); err != nil {
			writeProblem(w, api.AsError(err))
			return
		}
		if err := n.handleJoinDecline(n.tr.peerInfoOf(r), d); err != nil {
			writeProblem(w, api.AsError(err))
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})

	// Everything below needs a member certificate.
	member := func(fn func(w http.ResponseWriter, r *http.Request, pi peerInfo, d memberDoc)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			pi := n.tr.peerInfoOf(r)
			d, ok := n.memberByID(pi.memberID)
			if pi.memberID == "" || !ok {
				writeProblem(w, api.Unauthorized("cluster member certificate required"))
				return
			}
			fn(w, r, pi, d)
		}
	}
	mux.HandleFunc("GET /peer/v1/ping", member(func(w http.ResponseWriter, _ *http.Request, _ peerInfo, _ memberDoc) {
		var applied uint64
		if r := n.currentRaft(); r != nil {
			applied = r.AppliedIndex()
		}
		writeJSON(w, http.StatusOK, pingReply{Node: n.id.Name, ID: n.id.ID, Leader: n.isLeader(), Applied: applied})
	}))
	mux.HandleFunc("POST /peer/v1/store/apply", member(func(w http.ResponseWriter, r *http.Request, _ peerInfo, _ memberDoc) {
		var c command
		if err := decodeJSON(r, &c); err != nil {
			writeProblem(w, api.AsError(err))
			return
		}
		if !n.isLeader() {
			writeProblem(w, noQuorum("not the leader"))
			return
		}
		rev, err := n.apply(r.Context(), c)
		if err != nil {
			writeProblem(w, api.AsError(err))
			return
		}
		writeJSON(w, http.StatusOK, applyReply{Rev: rev})
	}))
	mux.HandleFunc("GET /peer/v1/store/index", member(func(w http.ResponseWriter, r *http.Request, _ peerInfo, _ memberDoc) {
		rf := n.currentRaft()
		if rf == nil || !n.isLeader() {
			writeProblem(w, noQuorum("not the leader"))
			return
		}
		if err := rf.Barrier(applyTimeout(r.Context())).Error(); err != nil {
			writeProblem(w, noQuorum("barrier: %v", err))
			return
		}
		writeJSON(w, http.StatusOK, indexReply{Index: rf.AppliedIndex()})
	}))
	mux.HandleFunc("POST /peer/v1/renew", member(func(w http.ResponseWriter, r *http.Request, pi peerInfo, _ memberDoc) {
		var req struct {
			CSR string `json:"csr"`
		}
		if err := decodeJSON(r, &req); err != nil {
			writeProblem(w, api.AsError(err))
			return
		}
		cert, err := n.handleRenew(pi, req.CSR)
		if err != nil {
			writeProblem(w, api.AsError(err))
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"node_cert": cert})
	}))
	mux.HandleFunc("POST /peer/v1/leader/{op}", member(func(w http.ResponseWriter, r *http.Request, _ peerInfo, _ memberDoc) {
		var args leaderArgs
		if err := decodeJSON(r, &args); err != nil {
			writeProblem(w, api.AsError(err))
			return
		}
		if !n.isLeader() {
			writeProblem(w, noQuorum("not the leader"))
			return
		}
		out, err := n.leaderOp(r, args)
		if err != nil {
			writeProblem(w, api.AsError(err))
			return
		}
		if out == nil {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		writeJSON(w, http.StatusOK, out)
	}))
	mux.HandleFunc("/api/v1/", func(w http.ResponseWriter, r *http.Request) {
		n.serveForwardedAPI(w, r, n.tr.peerInfoOf(r))
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		writeProblem(w, api.NotFound("no such peer endpoint"))
	})
	return mux
}

// leaderOp dispatches POST /peer/v1/leader/{op} to the local leader-only
// implementations.
func (n *Node) leaderOp(r *http.Request, a leaderArgs) (any, error) {
	ctx := r.Context()
	switch op := strings.ToLower(r.PathValue("op")); op {
	case "pending":
		return n.disc.list(a.All), nil
	case "scan":
		list, err := n.discover(ctx)
		if err != nil {
			return nil, err
		}
		return filterRejected(list), nil
	case "accept":
		upid, err := n.acceptLocal(ctx, a.ID, a.User, a.Role)
		if err != nil {
			return nil, err
		}
		return api.TaskRef{UPID: upid}, nil
	case "reject":
		return nil, n.Reject(ctx, a.ID)
	case "unreject":
		return nil, n.Unreject(ctx, a.ID)
	case "remove":
		return nil, n.removeLocal(ctx, a.Node, a.Force)
	default:
		return nil, api.NotFound("unknown leader operation %q", op)
	}
}
