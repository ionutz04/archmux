// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package cluster

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/hashicorp/raft"
)

// ALPN protocol ids on the cluster port (docs/ARCHITECTURE.md §3, §7.8).
const (
	alpnRaft = "archmox-raft/1"
	alpnHTTP = "http/1.1"
)

const handshakeTimeout = 10 * time.Second

// transport owns the cluster port listener. Every accepted connection is
// TLS-terminated here; the negotiated ALPN decides whether it is handed to
// Raft (stream layer) or to the peer HTTP server.
//
// Certificate policy by ALPN (GetConfigForClient):
//   - archmox-raft/1: client certificate required and verified against the
//     current cluster CA.
//   - http/1.1: a client certificate is requested but not required. Handlers
//     check r.TLS themselves: hello and join need none, join-offer and
//     everything else need a member certificate (peerInfo).
type transport struct {
	pki     *pki
	localIP net.IP
	addr    string // host:port the listener is bound to
	ln      net.Listener
	log     *slog.Logger

	raftConns chan net.Conn
	httpConns chan net.Conn
	closed    chan struct{}
	closeOnce sync.Once
	wg        sync.WaitGroup
}

func newTransport(bindIP net.IP, port int, p *pki, log *slog.Logger) (*transport, error) {
	addr := net.JoinHostPort(bindIP.String(), fmt.Sprint(port))
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("cluster port %s: %w", addr, err)
	}
	t := &transport{
		pki:       p,
		localIP:   bindIP,
		addr:      addr,
		ln:        ln,
		log:       log,
		raftConns: make(chan net.Conn),
		httpConns: make(chan net.Conn),
		closed:    make(chan struct{}),
	}
	t.wg.Add(1)
	go t.acceptLoop()
	return t, nil
}

func (t *transport) serverTLSConfig() *tls.Config {
	return &tls.Config{
		MinVersion: tls.VersionTLS13,
		NextProtos: []string{alpnRaft, alpnHTTP},
		GetConfigForClient: func(hi *tls.ClientHelloInfo) (*tls.Config, error) {
			m := t.pki.material()
			if m == nil {
				return nil, errors.New("no node certificate yet")
			}
			// No ClientCAs on the HTTP config on purpose: advertising a CA
			// list makes Go clients withhold certificates issued by another
			// CA (a join offer carries the leader's cert of a foreign
			// cluster). Handlers verify presented chains in peerInfoOf.
			cfg := &tls.Config{
				MinVersion:   tls.VersionTLS13,
				Certificates: []tls.Certificate{m.cert},
				NextProtos:   []string{alpnRaft, alpnHTTP},
				ClientAuth:   tls.RequestClientCert,
			}
			raftOnly := len(hi.SupportedProtos) > 0
			for _, p := range hi.SupportedProtos {
				if p != alpnRaft {
					raftOnly = false
				}
			}
			if raftOnly {
				cfg.ClientAuth = tls.RequireAndVerifyClientCert
				cfg.ClientCAs = m.pool
			}
			return cfg, nil
		},
	}
}

func (t *transport) acceptLoop() {
	defer t.wg.Done()
	cfg := t.serverTLSConfig()
	for {
		c, err := t.ln.Accept()
		if err != nil {
			select {
			case <-t.closed:
				return
			default:
			}
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				continue
			}
			t.log.Warn("cluster port accept", "err", err)
			select {
			case <-t.closed:
				return
			case <-time.After(100 * time.Millisecond):
			}
			continue
		}
		t.wg.Add(1)
		go t.handshake(tls.Server(c, cfg))
	}
}

func (t *transport) handshake(c *tls.Conn) {
	defer t.wg.Done()
	ctx, cancel := context.WithTimeout(context.Background(), handshakeTimeout)
	defer cancel()
	if err := c.HandshakeContext(ctx); err != nil {
		t.log.Debug("cluster port handshake", "remote", c.RemoteAddr(), "err", err)
		c.Close()
		return
	}
	var dst chan net.Conn
	switch c.ConnectionState().NegotiatedProtocol {
	case alpnRaft:
		dst = t.raftConns
	default:
		dst = t.httpConns
	}
	select {
	case dst <- c:
	case <-t.closed:
		c.Close()
	}
}

func (t *transport) close() {
	t.closeOnce.Do(func() {
		close(t.closed)
		t.ln.Close()
	})
	t.wg.Wait()
}

// chanListener adapts one of the demultiplexed channels to net.Listener.
// Close unblocks Accept for this consumer only (http.Server.Shutdown and
// NetworkTransport.Close rely on that); the TCP listener belongs to the
// transport.
type chanListener struct {
	t    *transport
	ch   chan net.Conn
	done chan struct{}
	once sync.Once
}

func (l *chanListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.ch:
		return c, nil
	case <-l.t.closed:
		return nil, net.ErrClosed
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *chanListener) Close() error {
	l.once.Do(func() { close(l.done) })
	return nil
}

func (l *chanListener) Addr() net.Addr { return l.t.ln.Addr() }

// raftLayer implements raft.StreamLayer over the transport.
type raftLayer struct {
	chanListener
}

func (t *transport) raftStream() *raftLayer {
	return &raftLayer{chanListener{t: t, ch: t.raftConns, done: make(chan struct{})}}
}

func (t *transport) httpListener() net.Listener {
	return &chanListener{t: t, ch: t.httpConns, done: make(chan struct{})}
}

// Dial implements raft.StreamLayer: mTLS with the member certificate,
// verifying the peer against the cluster CA.
func (l *raftLayer) Dial(address raft.ServerAddress, timeout time.Duration) (net.Conn, error) {
	ctx := context.Background()
	var cancel context.CancelFunc
	if timeout > 0 {
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	m := l.t.pki.material()
	if m == nil {
		return nil, errors.New("no node certificate yet")
	}
	return l.t.dialTLS(ctx, string(address), &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{m.cert},
		RootCAs:      m.pool,
		NextProtos:   []string{alpnRaft},
	})
}

// dialTLS connects from the node's own IP (so the peer's WhoIs sees this
// node) and completes the TLS handshake with cfg. ServerName is derived
// from address when cfg leaves it empty.
func (t *transport) dialTLS(ctx context.Context, address string, cfg *tls.Config) (*tls.Conn, error) {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	if cfg.ServerName == "" {
		cfg.ServerName = host
	}
	d := &net.Dialer{Timeout: handshakeTimeout}
	if t.localIP != nil && !t.localIP.IsUnspecified() {
		d.LocalAddr = &net.TCPAddr{IP: t.localIP}
	}
	raw, err := d.DialContext(ctx, "tcp", address)
	if err != nil {
		return nil, err
	}
	c := tls.Client(raw, cfg)
	if err := c.HandshakeContext(ctx); err != nil {
		raw.Close()
		return nil, err
	}
	return c, nil
}

// memberClient is an HTTP client for the peer API that authenticates with
// the member certificate and verifies peers against the cluster CA. The
// material is read at dial time, so a swap (join) takes effect for new
// connections; swapMaterial closes the idle ones.
func (t *transport) memberClient(timeout time.Duration) *http.Client {
	tr := &http.Transport{
		DialTLSContext: func(ctx context.Context, _, addr string) (net.Conn, error) {
			m := t.pki.material()
			if m == nil {
				return nil, errors.New("no node certificate yet")
			}
			cert := m.cert
			return t.dialTLS(ctx, addr, &tls.Config{
				MinVersion:           tls.VersionTLS13,
				GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) { return &cert, nil },
				RootCAs:              m.pool,
				NextProtos:           []string{alpnHTTP},
			})
		},
		MaxIdleConnsPerHost: 4,
		IdleConnTimeout:     30 * time.Second,
		ForceAttemptHTTP2:   false,
	}
	return &http.Client{Transport: tr, Timeout: timeout}
}

// pinnedClient talks to a peer whose certificate is not (yet) issued by our
// CA: hello (any certificate; the fingerprint is recorded) and the join
// handshake (fingerprint pinned from hello, optionally a CA from the offer).
// It presents our current certificate as the client certificate so the
// peer can bind the conversation to our fingerprint.
func (t *transport) pinnedClient(fingerprint string, ca *x509.Certificate, timeout time.Duration) *http.Client {
	tr := &http.Transport{
		DialTLSContext: func(ctx context.Context, _, addr string) (net.Conn, error) {
			cfg := &tls.Config{
				MinVersion:         tls.VersionTLS13,
				InsecureSkipVerify: true, // verified in VerifyPeerCertificate below
				NextProtos:         []string{alpnHTTP},
			}
			if m := t.pki.material(); m != nil {
				cert := m.cert
				cfg.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) { return &cert, nil }
			}
			cfg.VerifyPeerCertificate = func(raw [][]byte, _ [][]*x509.Certificate) error {
				if len(raw) == 0 {
					return errors.New("peer presented no certificate")
				}
				leaf, err := x509.ParseCertificate(raw[0])
				if err != nil {
					return err
				}
				if fingerprint != "" && fingerprintOf(leaf) != fingerprint {
					return fmt.Errorf("peer certificate fingerprint changed (expected %s)", fingerprint)
				}
				if ca != nil {
					pool := x509.NewCertPool()
					pool.AddCert(ca)
					if _, err := leaf.Verify(x509.VerifyOptions{Roots: pool, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}); err != nil {
						return fmt.Errorf("peer certificate is not issued by the offered CA: %w", err)
					}
				}
				return nil
			}
			return t.dialTLS(ctx, addr, cfg)
		},
		DisableKeepAlives: true,
	}
	return &http.Client{Transport: tr, Timeout: timeout}
}

// peerInfo describes the authenticated side of a peer API request.
type peerInfo struct {
	fingerprint string // of the presented client cert, "" if none
	leaf        *x509.Certificate
	memberID    string // node id when the client cert is a current member cert
}

// peerInfoOf inspects the TLS state of a request on the peer listener.
func (t *transport) peerInfoOf(r *http.Request) peerInfo {
	var pi peerInfo
	if r.TLS == nil || len(r.TLS.PeerCertificates) == 0 {
		return pi
	}
	pi.leaf = r.TLS.PeerCertificates[0]
	pi.fingerprint = fingerprintOf(pi.leaf)
	if id, ok := t.pki.material().verifyMemberCert(r.TLS.PeerCertificates, x509.ExtKeyUsageClientAuth); ok {
		pi.memberID = id
	}
	return pi
}
