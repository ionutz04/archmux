// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

// Package tailscale is a minimal client for tailscaled's LocalAPI over its
// unix socket (/run/tailscale/tailscaled.sock). Owned by WP-cluster.
//
// We deliberately do not import tailscale.com/client/local: it pulls in a
// large dependency tree and tracks tailscaled's internal versions. Only the
// stable, read-only endpoints below are used:
//
//	GET /localapi/v0/status           peers, tags, our own IPs and DNS name
//	GET /localapi/v0/whois?addr=IP:P  identity of a tailnet connection
//
// archmox never writes tailscaled configuration through the LocalAPI. The
// serve config is managed with the `tailscale serve` CLI by
// archmox-serve.service, restricted to archmox's own port.
package tailscale

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"time"
)

type Client struct {
	Socket string
	hc     *http.Client
}

func New(socket string) *Client {
	return &Client{
		Socket: socket,
		hc: &http.Client{
			Timeout: 10 * time.Second,
			Transport: &http.Transport{
				DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
					var d net.Dialer
					return d.DialContext(ctx, "unix", socket)
				},
			},
		},
	}
}

// Peer is the subset of ipnstate.PeerStatus we use.
type Peer struct {
	ID           string   `json:"ID"`
	PublicKey    string   `json:"PublicKey"`
	HostName     string   `json:"HostName"`
	DNSName      string   `json:"DNSName"`
	OS           string   `json:"OS"`
	TailscaleIPs []string `json:"TailscaleIPs"`
	Tags         []string `json:"Tags"`
	Online       bool     `json:"Online"`
	UserID       int64    `json:"UserID"`
}

type Status struct {
	Version        string          `json:"Version"`
	BackendState   string          `json:"BackendState"` // "Running" when usable
	Self           *Peer           `json:"Self"`
	Peer           map[string]Peer `json:"Peer"`
	CurrentTailnet *struct {
		Name           string `json:"Name"`
		MagicDNSSuffix string `json:"MagicDNSSuffix"`
	} `json:"CurrentTailnet"`
}

type WhoIs struct {
	Node *struct {
		ID        int64    `json:"ID"`
		Name      string   `json:"Name"` // FQDN with trailing dot
		Tags      []string `json:"Tags"`
		Addresses []string `json:"Addresses"`
	} `json:"Node"`
	UserProfile *struct {
		LoginName   string `json:"LoginName"`
		DisplayName string `json:"DisplayName"`
	} `json:"UserProfile"`
	CapMap map[string][]json.RawMessage `json:"CapMap"`
}

func (c *Client) get(ctx context.Context, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://local-tailscaled.sock"+path, nil)
	if err != nil {
		return err
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("tailscale localapi %s: %s", path, resp.Status)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

func (c *Client) Status(ctx context.Context) (*Status, error) {
	var s Status
	if err := c.get(ctx, "/localapi/v0/status", &s); err != nil {
		return nil, err
	}
	return &s, nil
}

// WhoIs identifies the tailnet peer behind addr ("100.x.y.z:port").
func (c *Client) WhoIs(ctx context.Context, addr string) (*WhoIs, error) {
	var w WhoIs
	if err := c.get(ctx, "/localapi/v0/whois?addr="+url.QueryEscape(addr), &w); err != nil {
		return nil, err
	}
	return &w, nil
}

// HasAnyTag reports whether tags contains one of want.
func HasAnyTag(tags, want []string) bool {
	for _, t := range tags {
		for _, w := range want {
			if t == w {
				return true
			}
		}
	}
	return false
}
