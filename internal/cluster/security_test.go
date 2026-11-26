// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package cluster

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/auth"
)

func rootPrincipal() auth.Principal {
	return auth.Principal{UserID: "root@pam", Method: auth.MethodPeerCred}
}

// anonClient connects to a peer port from srcIP without a client certificate.
func anonClient(srcIP string) *http.Client {
	return &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{
		DialTLSContext: func(ctx context.Context, _, addr string) (net.Conn, error) {
			d := &net.Dialer{LocalAddr: &net.TCPAddr{IP: net.ParseIP(srcIP)}}
			raw, err := d.DialContext(ctx, "tcp", addr)
			if err != nil {
				return nil, err
			}
			c := tls.Client(raw, &tls.Config{InsecureSkipVerify: true, NextProtos: []string{alpnHTTP}, MinVersion: tls.VersionTLS13})
			if err := c.HandshakeContext(ctx); err != nil {
				raw.Close()
				return nil, err
			}
			return c, nil
		},
		DisableKeepAlives: true,
	}}
}

func get(t *testing.T, hc *http.Client, url string, headers ...string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, url, nil)
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	resp, err := hc.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close()
	var sb strings.Builder
	buf := make([]byte, 4096)
	for {
		n, err := resp.Body.Read(buf)
		sb.Write(buf[:n])
		if err != nil {
			break
		}
	}
	return resp.StatusCode, sb.String()
}

func post(t *testing.T, hc *http.Client, url string, body any) (int, string) {
	t.Helper()
	b := mustJSON(body)
	req, _ := http.NewRequest(http.MethodPost, url, strings.NewReader(string(b)))
	req.Header.Set("Content-Type", "application/json")
	resp, err := hc.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", url, err)
	}
	defer resp.Body.Close()
	var sb strings.Builder
	buf := make([]byte, 4096)
	for {
		n, err := resp.Body.Read(buf)
		sb.Write(buf[:n])
		if err != nil {
			break
		}
	}
	return resp.StatusCode, sb.String()
}

// TestSecurityHelloNeedsTag: hello is answered only to tagged tailnet peers
// (WhoIs); an unknown or untagged source gets 403.
func TestSecurityHelloNeedsTag(t *testing.T) {
	tc := newTestCluster(t)
	n1 := tc.add(1)
	base := "https://" + n1.node.addr
	// 127.0.0.9 is not in the fake tailnet at all.
	if code, body := get(t, anonClient("127.0.0.9"), base+"/peer/v1/hello"); code != 403 || !strings.Contains(body, api.CodeForbidden) {
		t.Fatalf("hello from unknown: %d %s", code, body)
	}
	// 127.0.0.8 is a tailnet peer without the tag.
	tc.tn.add("127.0.0.8", "laptop")
	if code, _ := get(t, anonClient("127.0.0.8"), base+"/peer/v1/hello"); code != 403 {
		t.Fatalf("hello from untagged: %d", code)
	}
	tc.tn.setTags("127.0.0.8", "tag:archmox")
	code, body := get(t, anonClient("127.0.0.8"), base+"/peer/v1/hello")
	if code != 200 || !strings.Contains(body, `"node":"n1"`) || !strings.Contains(body, `"fresh":true`) {
		t.Fatalf("hello from tagged: %d %s", code, body)
	}
	// Discovery ignores a tagged peer that does not answer hello and never
	// errors because of it.
	list, err := n1.node.discover(context.Background())
	if err != nil || len(list) != 0 {
		t.Fatalf("discover with a silent tagged peer: %v %+v", err, list)
	}
}

// TestSecurityJoinOfferNeedsMemberCert: an offer without a client
// certificate, or with a certificate that is not issued by the offered CA,
// is refused; member-only endpoints are 401 without a member certificate.
func TestSecurityJoinOfferNeedsMemberCert(t *testing.T) {
	tc := newTestCluster(t)
	n1 := tc.add(1)
	n2 := tc.add(2)
	base := "https://" + n2.node.addr
	m := n1.pkiMaterial()
	offer := joinOffer{OfferID: "x", ClusterID: "c", ClusterName: "c", CACert: string(m.caPEM), JoinSecret: "s",
		LeaderAddr: n1.node.addr, LeaderFingerprint: m.fingerprint, ExpiresAt: time.Now().Add(time.Minute)}
	// no client certificate
	if code, body := post(t, anonClient("127.0.0.1"), base+"/peer/v1/join-offer", offer); code != 401 {
		t.Fatalf("offer without cert: %d %s", code, body)
	}
	// n2's own (self-signed, other-CA) certificate is not a member of the offered cluster
	if code, body := post(t, n2.node.tr.pinnedClient("", nil, 5*time.Second), base+"/peer/v1/join-offer", offer); code != 401 {
		t.Fatalf("offer with foreign cert: %d %s", code, body)
	}
	// member-only endpoints
	for _, p := range []string{"/peer/v1/ping", "/peer/v1/store/index", "/api/v1/nodes/n2/echo"} {
		if code, body := get(t, anonClient("127.0.0.1"), base+p, auth.HdrForwarded, `{"UserID":"root@pam"}`); code != 401 {
			t.Fatalf("%s without member cert: %d %s", p, code, body)
		}
	}
	// A certificate from another cluster's CA is not a member either
	// (n1's member client would not even trust n2's server certificate;
	// the pinned client skips that and still gets 401).
	if _, err := n1.node.tr.memberClient(5 * time.Second).Get(base + "/peer/v1/ping"); err == nil || !strings.Contains(err.Error(), "certificate") {
		t.Fatalf("member client must reject a foreign server cert, got %v", err)
	}
	if code, _ := get(t, n1.node.tr.pinnedClient("", nil, 5*time.Second), base+"/peer/v1/ping"); code != 401 {
		t.Fatalf("ping with foreign member cert: %d", code)
	}
}

// TestSecurityJoinSecret: the join secret is single-use, bound to the
// candidate's fingerprint, and expires.
func TestSecurityJoinSecret(t *testing.T) {
	tc := newTestCluster(t)
	n1 := tc.add(1)
	n2 := tc.add(2)
	n3 := tc.add(3)
	base := "https://" + n1.node.addr
	// Plant an offer on the leader as runJoin would.
	o := &offer{id: "offer-1", secret: "secret-1", candidateID: n2.node.id.ID, candidate: "n2",
		candidateFP: n2.pkiMaterial().fingerprint, addr: n2.node.addr, role: "auto",
		expires: time.Now().Add(time.Minute), done: make(chan struct{})}
	n1.node.joins.mu.Lock()
	n1.node.joins.offers[o.id] = o
	n1.node.joins.mu.Unlock()
	csr, _ := n2.node.pki.newCSR(csrInfo{NodeID: n2.node.id.ID, Name: "n2"})
	req := joinRequest{OfferID: o.id, JoinSecret: "secret-1", CSR: string(csr), Node: api.Node{Name: "n2", ID: n2.node.id.ID, TailscaleIP: "127.0.0.2"}}
	n2c := n2.node.tr.pinnedClient("", nil, 5*time.Second)
	n3c := n3.node.tr.pinnedClient("", nil, 5*time.Second)

	// wrong secret
	bad := req
	bad.JoinSecret = "nope"
	if code, _ := post(t, n2c, base+"/peer/v1/join", bad); code != 403 {
		t.Fatalf("wrong secret: %d", code)
	}
	// right secret, wrong client certificate (n3 presents its own)
	if code, _ := post(t, n3c, base+"/peer/v1/join", req); code != 403 {
		t.Fatalf("secret from another node: %d", code)
	}
	// no client certificate at all
	if code, _ := post(t, anonClient("127.0.0.2"), base+"/peer/v1/join", req); code != 403 {
		t.Fatalf("secret without cert: %d", code)
	}
	// the real thing
	code, body := post(t, n2c, base+"/peer/v1/join", req)
	if code != 200 || !strings.Contains(body, "node_cert") {
		t.Fatalf("join: %d %s", code, body)
	}
	// reuse
	if code, _ := post(t, n2c, base+"/peer/v1/join", req); code != 403 {
		t.Fatalf("reused secret: %d", code)
	}
	// expired
	o2 := *o
	o2.id, o2.used, o2.expires, o2.done = "offer-2", false, time.Now().Add(-time.Second), make(chan struct{})
	n1.node.joins.mu.Lock()
	n1.node.joins.offers[o2.id] = &o2
	n1.node.joins.mu.Unlock()
	req2 := req
	req2.OfferID = "offer-2"
	if code, _ := post(t, n2c, base+"/peer/v1/join", req2); code != 403 {
		t.Fatalf("expired secret: %d", code)
	}
	// Unknown offer ids and malformed bodies are refused too.
	req3 := req
	req3.OfferID = "nope"
	if code, _ := post(t, n2c, base+"/peer/v1/join", req3); code != 403 {
		t.Fatalf("unknown offer: %d", code)
	}
	// n2 was added as a member by the successful join (raft + record), even
	// though it never switched over in this test.
	if _, ok := n1.node.memberByName("n2"); !ok {
		t.Fatalf("member record missing after join")
	}
}

// TestSecurityForwardedPrincipalNeedsMTLS: the forwarded-principal header
// is only honoured on the peer port with a member certificate; the normal
// API ignores it (ConnInfo.ClusterPeer empty).
func TestSecurityForwardedPrincipalNeedsMTLS(t *testing.T) {
	tc := newTestCluster(t)
	n1 := tc.add(1)
	n2 := tc.add(2)
	tc.accept(n1, n2)
	tc.waitMembers(n2, 2)
	base := "https://" + n2.node.addr
	// member cert + header: accepted with the forwarded principal
	code, body := get(t, n1.node.tr.memberClient(5*time.Second), base+"/api/v1/nodes/n2/echo", auth.HdrForwarded, `{"UserID":"root@pam"}`)
	if code != 200 || !strings.Contains(body, `"method":"cluster"`) {
		t.Fatalf("member forwarded: %d %s", code, body)
	}
	// member cert without header: 401 (no principal)
	if code, _ := get(t, n1.node.tr.memberClient(5*time.Second), base+"/api/v1/nodes/n2/echo"); code != 401 {
		t.Fatalf("member without principal: %d", code)
	}
	// no cert + header: 401 and the header never reaches the API
	if code, _ := get(t, anonClient("127.0.0.1"), base+"/api/v1/nodes/n2/echo", auth.HdrForwarded, `{"UserID":"root@pam"}`); code != 401 {
		t.Fatalf("anon forwarded: %d", code)
	}
	// Over the ordinary API listener (no transport identity) the header is ignored.
	if code, _ := n2.api("GET", "/nodes/n2/echo", nil, "X-Test-User", "bob@pam", auth.HdrForwarded, `{"UserID":"root@pam"}`); code != 403 {
		t.Fatalf("spoofed header on the API socket: %d", code)
	}
}

func (n *testNode) pkiMaterial() *tlsMaterial { return n.node.pki.material() }
