// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package cluster

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"
)

// Node identity and PKI (docs/ARCHITECTURE.md §7.3):
//
//	<state_dir>/cluster/node.json   {id, name, created_at}
//	<state_dir>/cluster/pki/node.key node private key (ECDSA P-256), never replicated
//	<state_dir>/cluster/pki/node.crt node certificate signed by the cluster CA
//	<state_dir>/cluster/pki/ca.crt   the cluster CA certificate (also in the store)
//
// The CA private key lives in the replicated store (/ca/key) so any leader
// can sign join requests. On first start it is generated here.

const (
	caValidity   = 10 * 365 * 24 * time.Hour
	certValidity = 365 * 24 * time.Hour
	// certRenewBefore is how long before expiry a member asks the leader for
	// a new certificate.
	certRenewBefore = 30 * 24 * time.Hour
)

type nodeIdentity struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	CreatedAt time.Time `json:"created_at"`
}

func loadOrCreateIdentity(path, name string) (nodeIdentity, error) {
	var id nodeIdentity
	b, err := os.ReadFile(path)
	switch {
	case err == nil:
		if err := json.Unmarshal(b, &id); err != nil {
			return id, fmt.Errorf("%s: %w", path, err)
		}
		if id.ID == "" {
			return id, fmt.Errorf("%s: empty node id", path)
		}
		if id.Name != name {
			// The config file renamed the node. The id is what matters for
			// Raft; the name is informational and follows the config.
			id.Name = name
			_ = writeJSONFile(path, id, 0o600)
		}
		return id, nil
	case errors.Is(err, os.ErrNotExist):
		id = nodeIdentity{ID: newUUID(), Name: name, CreatedAt: time.Now().UTC()}
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return id, err
		}
		return id, writeJSONFile(path, id, 0o600)
	default:
		return id, err
	}
}

func writeJSONFile(path string, v any, mode os.FileMode) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, mode); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// newUUID returns a random UUIDv4.
func newUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// tlsMaterial is the current certificate set. It is swapped atomically when
// the node joins another cluster or renews its certificate.
type tlsMaterial struct {
	cert        tls.Certificate
	leaf        *x509.Certificate
	ca          *x509.Certificate
	caPEM       []byte
	pool        *x509.CertPool
	fingerprint string
}

// pki holds the node key and the current material.
type pki struct {
	dir string
	key *ecdsa.PrivateKey
	cur atomic.Pointer[tlsMaterial]
}

func (p *pki) material() *tlsMaterial { return p.cur.Load() }

func (p *pki) keyPath() string  { return filepath.Join(p.dir, "node.key") }
func (p *pki) certPath() string { return filepath.Join(p.dir, "node.crt") }
func (p *pki) caPath() string   { return filepath.Join(p.dir, "ca.crt") }

// loadPKI reads the node key and certificates from dir. Missing key: a new
// key is generated. Missing cert or CA: ok is false and the caller must
// bootstrap a CA with newCA + issue.
func loadPKI(dir string) (p *pki, ok bool, err error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, false, err
	}
	p = &pki{dir: dir}
	kb, err := os.ReadFile(p.keyPath())
	switch {
	case err == nil:
		p.key, err = parseECKey(kb)
		if err != nil {
			return nil, false, fmt.Errorf("%s: %w", p.keyPath(), err)
		}
	case errors.Is(err, os.ErrNotExist):
		p.key, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			return nil, false, err
		}
		der, err := x509.MarshalECPrivateKey(p.key)
		if err != nil {
			return nil, false, err
		}
		if err := os.WriteFile(p.keyPath(), pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der}), 0o600); err != nil {
			return nil, false, err
		}
	default:
		return nil, false, err
	}
	certPEM, err1 := os.ReadFile(p.certPath())
	caPEM, err2 := os.ReadFile(p.caPath())
	if err1 != nil || err2 != nil {
		if (err1 != nil && !errors.Is(err1, os.ErrNotExist)) || (err2 != nil && !errors.Is(err2, os.ErrNotExist)) {
			return nil, false, errors.Join(err1, err2)
		}
		return p, false, nil
	}
	if err := p.install(certPEM, caPEM); err != nil {
		return nil, false, err
	}
	return p, true, nil
}

// install verifies that certPEM matches the node key and chains to caPEM,
// writes both files and makes them current.
func (p *pki) install(certPEM, caPEM []byte) error {
	m, err := buildMaterial(p.key, certPEM, caPEM)
	if err != nil {
		return err
	}
	if err := os.WriteFile(p.certPath(), certPEM, 0o600); err != nil {
		return err
	}
	if err := os.WriteFile(p.caPath(), caPEM, 0o644); err != nil {
		return err
	}
	p.cur.Store(m)
	return nil
}

func buildMaterial(key *ecdsa.PrivateKey, certPEM, caPEM []byte) (*tlsMaterial, error) {
	leaf, err := parseCertPEM(certPEM)
	if err != nil {
		return nil, fmt.Errorf("node cert: %w", err)
	}
	ca, err := parseCertPEM(caPEM)
	if err != nil {
		return nil, fmt.Errorf("ca cert: %w", err)
	}
	pub, ok := leaf.PublicKey.(*ecdsa.PublicKey)
	if !ok || !pub.Equal(&key.PublicKey) {
		return nil, errors.New("node cert does not match node key")
	}
	pool := x509.NewCertPool()
	pool.AddCert(ca)
	if _, err := leaf.Verify(x509.VerifyOptions{Roots: pool, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}); err != nil {
		return nil, fmt.Errorf("node cert does not chain to ca: %w", err)
	}
	return &tlsMaterial{
		cert:        tls.Certificate{Certificate: [][]byte{leaf.Raw}, PrivateKey: key, Leaf: leaf},
		leaf:        leaf,
		ca:          ca,
		caPEM:       caPEM,
		pool:        pool,
		fingerprint: fingerprintOf(leaf),
	}, nil
}

// fingerprintOf is the SHA-256 of the DER certificate, hex encoded.
func fingerprintOf(c *x509.Certificate) string {
	sum := sha256.Sum256(c.Raw)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func parseECKey(pemBytes []byte) (*ecdsa.PrivateKey, error) {
	blk, _ := pem.Decode(pemBytes)
	if blk == nil {
		return nil, errors.New("no PEM block")
	}
	if blk.Type == "EC PRIVATE KEY" {
		return x509.ParseECPrivateKey(blk.Bytes)
	}
	k, err := x509.ParsePKCS8PrivateKey(blk.Bytes)
	if err != nil {
		return nil, err
	}
	ek, ok := k.(*ecdsa.PrivateKey)
	if !ok {
		return nil, errors.New("not an ECDSA key")
	}
	return ek, nil
}

func parseCertPEM(pemBytes []byte) (*x509.Certificate, error) {
	blk, _ := pem.Decode(pemBytes)
	if blk == nil || blk.Type != "CERTIFICATE" {
		return nil, errors.New("no CERTIFICATE PEM block")
	}
	return x509.ParseCertificate(blk.Bytes)
}

func certToPEM(der []byte) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func keyToPEM(k *ecdsa.PrivateKey) ([]byte, error) {
	der, err := x509.MarshalECPrivateKey(k)
	if err != nil {
		return nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der}), nil
}

// clusterCA is a CA certificate with its private key (PEM in the store).
type clusterCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pem  []byte // certificate
}

func newCA(clusterName string) (*clusterCA, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	serial, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "archmox cluster CA " + clusterName, Organization: []string{"archmox"}},
		NotBefore:             now.Add(-5 * time.Minute),
		NotAfter:              now.Add(caValidity),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign | x509.KeyUsageDigitalSignature,
		MaxPathLenZero:        true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, err
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, err
	}
	return &clusterCA{cert: cert, key: key, pem: certToPEM(der)}, nil
}

func loadCA(certPEM, keyPEM []byte) (*clusterCA, error) {
	cert, err := parseCertPEM(certPEM)
	if err != nil {
		return nil, err
	}
	key, err := parseECKey(keyPEM)
	if err != nil {
		return nil, err
	}
	if !cert.PublicKey.(*ecdsa.PublicKey).Equal(&key.PublicKey) {
		return nil, errors.New("ca key does not match ca cert")
	}
	return &clusterCA{cert: cert, key: key, pem: certPEM}, nil
}

// csrInfo is what goes into a node certificate.
type csrInfo struct {
	NodeID string
	Name   string
	IPs    []net.IP
	DNS    []string
}

// newCSR builds a PEM CSR for the node key.
func (p *pki) newCSR(info csrInfo) ([]byte, error) {
	tmpl := &x509.CertificateRequest{
		Subject:     pkix.Name{CommonName: info.NodeID, Organization: []string{"archmox"}},
		DNSNames:    info.DNS,
		IPAddresses: info.IPs,
	}
	der, err := x509.CreateCertificateRequest(rand.Reader, tmpl, p.key)
	if err != nil {
		return nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der}), nil
}

// sign issues a node certificate for a CSR. The CN must equal nodeID (the
// Raft server id); names and IPs are taken from the CSR with the ones the
// leader knows added.
func (ca *clusterCA) sign(csrPEM []byte, nodeID string, extraIPs []net.IP, extraDNS []string) ([]byte, error) {
	blk, _ := pem.Decode(csrPEM)
	if blk == nil || blk.Type != "CERTIFICATE REQUEST" {
		return nil, errors.New("no CERTIFICATE REQUEST PEM block")
	}
	csr, err := x509.ParseCertificateRequest(blk.Bytes)
	if err != nil {
		return nil, err
	}
	if err := csr.CheckSignature(); err != nil {
		return nil, fmt.Errorf("csr signature: %w", err)
	}
	if csr.Subject.CommonName != nodeID {
		return nil, fmt.Errorf("csr CN %q does not match node id %q", csr.Subject.CommonName, nodeID)
	}
	if _, ok := csr.PublicKey.(*ecdsa.PublicKey); !ok {
		return nil, errors.New("csr: only ECDSA keys are accepted")
	}
	ips := append([]net.IP{}, csr.IPAddresses...)
	for _, ip := range extraIPs {
		if !containsIP(ips, ip) {
			ips = append(ips, ip)
		}
	}
	dns := append([]string{}, csr.DNSNames...)
	for _, d := range extraDNS {
		if d != "" && !containsStr(dns, d) {
			dns = append(dns, d)
		}
	}
	return ca.issue(csr.PublicKey, nodeID, ips, dns)
}

// issue creates a node certificate directly from a public key (used for the
// first node, which signs its own certificate at bootstrap).
func (ca *clusterCA) issue(pub any, nodeID string, ips []net.IP, dns []string) ([]byte, error) {
	serial, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: nodeID, Organization: []string{"archmox"}},
		NotBefore:    now.Add(-5 * time.Minute),
		NotAfter:     now.Add(certValidity),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		DNSNames:     dns,
		IPAddresses:  ips,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, pub, ca.key)
	if err != nil {
		return nil, err
	}
	return certToPEM(der), nil
}

func containsIP(ips []net.IP, ip net.IP) bool {
	for _, x := range ips {
		if x.Equal(ip) {
			return true
		}
	}
	return false
}

func containsStr(ss []string, s string) bool {
	for _, x := range ss {
		if x == s {
			return true
		}
	}
	return false
}

// verifyMemberCert checks that a presented certificate chain is a node
// certificate issued by the current cluster CA and returns its node id (CN).
func (m *tlsMaterial) verifyMemberCert(chain []*x509.Certificate, usage x509.ExtKeyUsage) (nodeID string, ok bool) {
	if m == nil || len(chain) == 0 {
		return "", false
	}
	inter := x509.NewCertPool()
	for _, c := range chain[1:] {
		inter.AddCert(c)
	}
	if _, err := chain[0].Verify(x509.VerifyOptions{Roots: m.pool, Intermediates: inter, KeyUsages: []x509.ExtKeyUsage{usage}}); err != nil {
		return "", false
	}
	if chain[0].IsCA {
		return "", false
	}
	return chain[0].Subject.CommonName, true
}
