// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

// Package config defines the schema of /etc/archmox/archmox.yaml.
//
// CONTRACT: the yaml keys are documented in docs/ARCHITECTURE.md §6 and used
// by the Ansible role template (ansible/.../archmox_node/templates/archmox.yaml.j2).
// Owned by WP-core.
//
// Loading: the file is decoded with gopkg.in/yaml.v3 over Defaults() with
// KnownFields (unknown keys are errors). The "resources" section is decoded
// through encoding/json into api.ApplyRequest, so it uses exactly the JSON
// field names of the API types (snake_case) and rejects unknown fields too.
package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"archmox.dev/archmox/internal/api"
)

const (
	DefaultPath         = "/etc/archmox/archmox.yaml"
	DefaultStateDir     = "/var/lib/archmox"
	DefaultRunDir       = "/run/archmox"
	DefaultSocket       = "/run/archmox/archmoxd.sock"
	DefaultProxySocket  = "/run/archmox/proxy/proxy.sock"
	DefaultClusterPort  = 8007
	DefaultServePort    = 8006
	DefaultTSSocket     = "/run/tailscale/tailscaled.sock"
	DefaultLibvirtURI   = "qemu:///system"
	DefaultDiscoveryTag = "tag:archmox"
)

// Duration marshals as a Go duration string ("30s", "2h").
type Duration time.Duration

func (d Duration) D() time.Duration { return time.Duration(d) }

func (d Duration) MarshalText() ([]byte, error) { return []byte(time.Duration(d).String()), nil }

func (d *Duration) UnmarshalText(b []byte) error {
	v, err := time.ParseDuration(string(b))
	if err != nil {
		return err
	}
	*d = Duration(v)
	return nil
}

type Config struct {
	Version   int             `yaml:"version" json:"version"` // must be 1
	Node      NodeConfig      `yaml:"node" json:"node"`
	Paths     PathsConfig     `yaml:"paths" json:"paths"`
	Listen    ListenConfig    `yaml:"listen" json:"listen"`
	Tailscale TailscaleConfig `yaml:"tailscale" json:"tailscale"`
	Auth      AuthConfig      `yaml:"auth" json:"auth"`
	Cluster   ClusterConfig   `yaml:"cluster" json:"cluster"`
	Libvirt   LibvirtConfig   `yaml:"libvirt" json:"libvirt"`
	LXC       LXCConfig       `yaml:"lxc" json:"lxc"`
	Network   NetworkConfig   `yaml:"network" json:"network"`
	Firewall  FirewallConfig  `yaml:"firewall" json:"firewall"`
	Tasks     TasksConfig     `yaml:"tasks" json:"tasks"`
	Log       LogConfig       `yaml:"log" json:"log"`
	// Resources are reconciled on startup and on `archmox config apply`
	// through the same engine as POST /api/v1/apply. The yaml tag is "-"
	// because Load decodes this section separately (JSON field names of
	// api.ApplyRequest); the file key is still "resources".
	Resources *api.ApplyRequest `yaml:"-" json:"resources,omitempty"`
	// ResourcesJSON is the same section as JSON, exactly as written (with
	// "owner" filled in). The apply engine uses it because field presence
	// matters: a field omitted from a desired object is left unchanged.
	ResourcesJSON json.RawMessage `yaml:"-" json:"-"`
}

type NodeConfig struct {
	Name      string   `yaml:"name" json:"name"` // default: lowercased short hostname
	VMIDRange [2]int   `yaml:"vmid_range" json:"vmid_range"`
	Tags      []string `yaml:"tags,omitempty" json:"tags,omitempty"` // free-form labels shown in the UI
}

type PathsConfig struct {
	StateDir string `yaml:"state_dir" json:"state_dir"`
	RunDir   string `yaml:"run_dir" json:"run_dir"`
}

type ListenConfig struct {
	Socket      string `yaml:"socket" json:"socket"`             // privileged daemon API socket
	ProxySocket string `yaml:"proxy_socket" json:"proxy_socket"` // tailscale serve target
	// HTTP is an optional plain-HTTP listener of the proxy, e.g. "127.0.0.1:8006".
	// Tailscale identity headers are NEVER trusted on it. Empty = disabled.
	HTTP        string `yaml:"http,omitempty" json:"http,omitempty"`
	ClusterPort int    `yaml:"cluster_port" json:"cluster_port"` // peer port, bound to the Tailscale IPs only
}

type TailscaleConfig struct {
	Socket string      `yaml:"socket" json:"socket"`
	Serve  ServeConfig `yaml:"serve" json:"serve"`
}

type ServeConfig struct {
	// Enabled makes `archmox setup serve` / archmox-serve.service publish the UI.
	Enabled   bool `yaml:"enabled" json:"enabled"`
	HTTPSPort int  `yaml:"https_port" json:"https_port"`
}

type AuthConfig struct {
	Tailscale      TailscaleAuth `yaml:"tailscale" json:"tailscale"`
	PAM            PAMAuth       `yaml:"pam" json:"pam"`
	TicketLifetime Duration      `yaml:"ticket_lifetime" json:"ticket_lifetime"`
}

type TailscaleAuth struct {
	Enabled bool `yaml:"enabled" json:"enabled"`
	// Users maps Tailscale logins to roles granted on Path (default "/").
	Users []TailscaleUserMapping `yaml:"users" json:"users"`
	// Autocreate creates <login>@tailscale users on first visit with DefaultRoles.
	Autocreate   bool     `yaml:"autocreate" json:"autocreate"`
	DefaultRoles []string `yaml:"default_roles,omitempty" json:"default_roles,omitempty"`
	// AppCapability, if set, reads roles from the Tailscale-App-Capabilities
	// header (tailscale serve --accept-app-caps=<cap>). Grants in the tailnet
	// policy then become the source of roles: {"roles":["Administrator"],"path":"/"}.
	AppCapability string `yaml:"app_capability,omitempty" json:"app_capability,omitempty"`
}

type TailscaleUserMapping struct {
	Login string   `yaml:"login" json:"login"`
	Roles []string `yaml:"roles" json:"roles"`
	Path  string   `yaml:"path,omitempty" json:"path,omitempty"`
}

type PAMAuth struct {
	Enabled bool   `yaml:"enabled" json:"enabled"`
	Service string `yaml:"service" json:"service"` // /etc/pam.d/<service>
}

type ClusterConfig struct {
	Name      string          `yaml:"name,omitempty" json:"name,omitempty"` // default: first node's name
	Discovery DiscoveryConfig `yaml:"discovery" json:"discovery"`
	// AutoAccept: "none" | "all" | a list of tags (comma separated) whose
	// candidates are accepted without an admin click.
	AutoAccept string     `yaml:"auto_accept" json:"auto_accept"`
	Join       JoinConfig `yaml:"join" json:"join"`
	// MaxVoters caps raft voters (odd, default 5); further nodes are nonvoters.
	MaxVoters int `yaml:"max_voters" json:"max_voters"`
}

type DiscoveryConfig struct {
	Enabled  bool     `yaml:"enabled" json:"enabled"`
	Tags     []string `yaml:"tags" json:"tags"`
	Interval Duration `yaml:"interval" json:"interval"`
}

type JoinConfig struct {
	// AcceptInvitations decides what this node does with an incoming join offer:
	//   "fresh"  - accept automatically only while the node is fresh (no guests,
	//              no other members, no non-default resources); else ask locally
	//   "always" - accept from any tagged peer (lab use)
	//   "never"  - always ask locally (UI/CLI on this node)
	//   "cluster:<id>[,<id>]" - accept only these cluster IDs
	AcceptInvitations string `yaml:"accept_invitations" json:"accept_invitations"`
}

type LibvirtConfig struct {
	URI    string `yaml:"uri" json:"uri"`
	Socket string `yaml:"socket" json:"socket"` // "" = autodetect libvirt-sock / virtqemud-sock
	// DomainPrefix names new domains "<prefix><vmid>".
	DomainPrefix string `yaml:"domain_prefix" json:"domain_prefix"`
	// BackupDir receives XML backups before any adoption or redefine.
	BackupDir string `yaml:"backup_dir" json:"backup_dir"`
}

type LXCConfig struct {
	Path          string `yaml:"path" json:"path"` // lxc.lxcpath
	TemplateIndex string `yaml:"template_index" json:"template_index"`
}

type NetworkConfig struct {
	// Backend: "auto" | "networkmanager" | "networkd". auto picks the one that is active.
	Backend      string   `yaml:"backend" json:"backend"`
	ApplyTimeout Duration `yaml:"apply_timeout" json:"apply_timeout"` // auto-revert window
	// DockerCompat: "auto" | "on" | "off". When on, archmox adds ACCEPT rules
	// for its bridges to Docker's DOCKER-USER chain (Docker sets FORWARD DROP).
	DockerCompat string `yaml:"docker_compat" json:"docker_compat"`
	// UFWAllowBridges: when ufw is active, archmox adds
	// `ufw allow in on <bridge>` (comment "archmox:<bridge>") for each
	// bridge and libvirt network it creates, so guests get DHCP/DNS from
	// the host, and deletes that rule with the bridge. No other ufw rule is
	// touched. Unset = true (only acts while ufw is active); false = never
	// run ufw.
	UFWAllowBridges *bool `yaml:"ufw_allow_bridges,omitempty" json:"ufw_allow_bridges,omitempty"`
}

type FirewallConfig struct {
	Enabled bool `yaml:"enabled" json:"enabled"`
	// ManagementCIDRs are always allowed to reach SSH and the cluster port (anti-lockout).
	ManagementCIDRs []string `yaml:"management_cidrs" json:"management_cidrs"`
}

type TasksConfig struct {
	MaxWorkers int      `yaml:"max_workers" json:"max_workers"`
	KeepFor    Duration `yaml:"keep_for" json:"keep_for"`
}

type LogConfig struct {
	Level string `yaml:"level" json:"level"` // debug | info | warn | error
}

// Defaults returns the built-in configuration. Load overlays the file on it.
func Defaults() *Config {
	host, _ := os.Hostname()
	if i := strings.IndexByte(host, '.'); i > 0 {
		host = host[:i]
	}
	return &Config{
		Version: 1,
		Node:    NodeConfig{Name: strings.ToLower(host), VMIDRange: [2]int{100, 999999}},
		Paths:   PathsConfig{StateDir: DefaultStateDir, RunDir: DefaultRunDir},
		Listen: ListenConfig{
			Socket:      DefaultSocket,
			ProxySocket: DefaultProxySocket,
			ClusterPort: DefaultClusterPort,
		},
		Tailscale: TailscaleConfig{
			Socket: DefaultTSSocket,
			Serve:  ServeConfig{Enabled: true, HTTPSPort: DefaultServePort},
		},
		Auth: AuthConfig{
			Tailscale:      TailscaleAuth{Enabled: true},
			PAM:            PAMAuth{Enabled: true, Service: "archmox"},
			TicketLifetime: Duration(2 * time.Hour),
		},
		Cluster: ClusterConfig{
			Discovery:  DiscoveryConfig{Enabled: true, Tags: []string{DefaultDiscoveryTag}, Interval: Duration(30 * time.Second)},
			AutoAccept: "none",
			Join:       JoinConfig{AcceptInvitations: "fresh"},
			MaxVoters:  5,
		},
		Libvirt: LibvirtConfig{
			URI:          DefaultLibvirtURI,
			DomainPrefix: "vm-",
			BackupDir:    DefaultStateDir + "/backup/libvirt-xml",
		},
		LXC:      LXCConfig{Path: "/var/lib/lxc", TemplateIndex: "https://images.linuxcontainers.org/meta/1.0/index-system"},
		Network:  NetworkConfig{Backend: "auto", ApplyTimeout: Duration(120 * time.Second), DockerCompat: "auto"},
		Firewall: FirewallConfig{Enabled: false},
		Tasks:    TasksConfig{MaxWorkers: 8, KeepFor: Duration(30 * 24 * time.Hour)},
		Log:      LogConfig{Level: "info"},
	}
}

// Load reads path (DefaultPath if empty) over Defaults() and validates it.
// A missing or empty file is not an error: the defaults describe a working
// single node. Errors from parsing are plain errors with the file name and
// line; semantic errors are *api.Error (CodeValidation) with Fields set.
func Load(path string) (*Config, error) {
	if path == "" {
		path = DefaultPath
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			c := Defaults()
			return c, c.Validate()
		}
		return nil, err
	}
	c, err := Parse(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return c, nil
}

// fileConfig adds the raw resources node to Config for decoding.
type fileConfig struct {
	Config    `yaml:",inline"`
	Resources yaml.Node `yaml:"resources"`
}

// Parse decodes YAML over Defaults() and validates the result.
func Parse(data []byte) (*Config, error) {
	fc := fileConfig{Config: *Defaults()}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&fc); err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	// A second document in the file is almost certainly a mistake.
	var extra yaml.Node
	if err := dec.Decode(&extra); err == nil {
		return nil, errors.New("multiple YAML documents are not supported")
	}
	c := fc.Config
	if fc.Resources.Kind != 0 && !(fc.Resources.Kind == yaml.ScalarNode && fc.Resources.Tag == "!!null") {
		res, raw, err := decodeResources(&fc.Resources)
		if err != nil {
			return nil, err
		}
		c.Resources = res
		c.ResourcesJSON = raw
	}
	if err := c.Validate(); err != nil {
		return nil, err
	}
	return &c, nil
}

// decodeResources converts the YAML node to JSON and decodes it strictly
// into api.ApplyRequest. Owner defaults to api.ManagedByConfig.
func decodeResources(n *yaml.Node) (*api.ApplyRequest, json.RawMessage, error) {
	var generic any
	if err := n.Decode(&generic); err != nil {
		return nil, nil, fmt.Errorf("resources: %w", err)
	}
	js, err := json.Marshal(generic)
	if err != nil {
		return nil, nil, fmt.Errorf("resources (line %d): %w", n.Line, err)
	}
	var req api.ApplyRequest
	dec := json.NewDecoder(bytes.NewReader(js))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		return nil, nil, fmt.Errorf("resources (line %d): %w", n.Line, err)
	}
	if req.DryRun {
		return nil, nil, fmt.Errorf("resources (line %d): dry_run is not allowed in the config file", n.Line)
	}
	if req.Owner == "" {
		req.Owner = api.ManagedByConfig
		if m, ok := generic.(map[string]any); ok {
			m["owner"] = api.ManagedByConfig
			if js, err = json.Marshal(m); err != nil {
				return nil, nil, err
			}
		}
	}
	return &req, js, nil
}

// Validate checks semantic constraints. It returns *api.Error with Fields set.
func (c *Config) Validate() error {
	f := map[string]string{}
	if c.Version != 1 {
		f["version"] = "must be 1"
	}
	if !api.NodeNameRe.MatchString(c.Node.Name) {
		f["node.name"] = "must be a lowercase DNS label"
	}
	if c.Node.VMIDRange[0] < int(api.MinVMID) || c.Node.VMIDRange[1] > int(api.MaxVMID) || c.Node.VMIDRange[1] < c.Node.VMIDRange[0] {
		f["node.vmid_range"] = fmt.Sprintf("must be [lo, hi] with %d <= lo <= hi <= %d", api.MinVMID, api.MaxVMID)
	}
	abs := func(key, v string, required bool) {
		if v == "" {
			if required {
				f[key] = "required"
			}
			return
		}
		if !filepath.IsAbs(v) {
			f[key] = "must be an absolute path"
		}
	}
	abs("paths.state_dir", c.Paths.StateDir, true)
	abs("paths.run_dir", c.Paths.RunDir, true)
	abs("listen.socket", c.Listen.Socket, true)
	abs("listen.proxy_socket", c.Listen.ProxySocket, true)
	abs("tailscale.socket", c.Tailscale.Socket, true)
	abs("libvirt.socket", c.Libvirt.Socket, false)
	abs("libvirt.backup_dir", c.Libvirt.BackupDir, true)
	abs("lxc.path", c.LXC.Path, true)
	if c.Listen.Socket != "" && c.Listen.Socket == c.Listen.ProxySocket {
		f["listen.proxy_socket"] = "must differ from listen.socket"
	}
	if c.Listen.HTTP != "" {
		if _, port, err := net.SplitHostPort(c.Listen.HTTP); err != nil {
			f["listen.http"] = "must be host:port"
		} else if p, err := strconv.Atoi(port); err != nil || p < 1 || p > 65535 {
			f["listen.http"] = "invalid port"
		}
	}
	if c.Listen.ClusterPort < 1 || c.Listen.ClusterPort > 65535 {
		f["listen.cluster_port"] = "must be 1..65535"
	}
	if c.Tailscale.Serve.HTTPSPort < 1 || c.Tailscale.Serve.HTTPSPort > 65535 {
		f["tailscale.serve.https_port"] = "must be 1..65535"
	}
	for i, u := range c.Auth.Tailscale.Users {
		k := fmt.Sprintf("auth.tailscale.users[%d]", i)
		if u.Login == "" || strings.ContainsAny(u.Login, " \t:/!") {
			f[k+".login"] = "must be a Tailscale login name"
		}
		if len(u.Roles) == 0 {
			f[k+".roles"] = "at least one role required"
		}
		if u.Path != "" && !strings.HasPrefix(u.Path, "/") {
			f[k+".path"] = "must start with /"
		}
	}
	if c.Auth.PAM.Enabled && (c.Auth.PAM.Service == "" || strings.Contains(c.Auth.PAM.Service, "/")) {
		f["auth.pam.service"] = "must be a PAM service name"
	}
	if c.Auth.TicketLifetime.D() < time.Minute {
		f["auth.ticket_lifetime"] = "must be at least 1m"
	}
	if c.Cluster.MaxVoters < 1 || c.Cluster.MaxVoters%2 == 0 {
		f["cluster.max_voters"] = "must be an odd number >= 1"
	}
	if c.Cluster.Name != "" && !api.NodeNameRe.MatchString(c.Cluster.Name) {
		f["cluster.name"] = "must be a lowercase DNS label"
	}
	if c.Cluster.Discovery.Enabled && c.Cluster.Discovery.Interval.D() < time.Second {
		f["cluster.discovery.interval"] = "must be at least 1s"
	}
	for i, t := range c.Cluster.Discovery.Tags {
		if !strings.HasPrefix(t, "tag:") {
			f[fmt.Sprintf("cluster.discovery.tags[%d]", i)] = "must start with tag:"
		}
	}
	switch aa := c.Cluster.AutoAccept; aa {
	case "none", "all":
	default:
		for _, t := range strings.Split(aa, ",") {
			if !strings.HasPrefix(strings.TrimSpace(t), "tag:") {
				f["cluster.auto_accept"] = `must be "none", "all" or comma-separated tags (tag:...)`
				break
			}
		}
	}
	switch ai := c.Cluster.Join.AcceptInvitations; {
	case ai == "fresh", ai == "always", ai == "never":
	case strings.HasPrefix(ai, "cluster:") && len(ai) > len("cluster:"):
	default:
		f["cluster.join.accept_invitations"] = `must be "fresh", "always", "never" or "cluster:<id>[,<id>]"`
	}
	if c.Libvirt.URI == "" {
		f["libvirt.uri"] = "required"
	}
	if c.Libvirt.DomainPrefix == "" {
		f["libvirt.domain_prefix"] = "required"
	}
	switch c.Network.Backend {
	case "auto", "networkmanager", "networkd":
	default:
		f["network.backend"] = "must be auto, networkmanager or networkd"
	}
	switch c.Network.DockerCompat {
	case "auto", "on", "off":
	default:
		f["network.docker_compat"] = "must be auto, on or off"
	}
	if c.Network.ApplyTimeout.D() < 5*time.Second {
		f["network.apply_timeout"] = "must be at least 5s"
	}
	for i, cidr := range c.Firewall.ManagementCIDRs {
		if _, _, err := net.ParseCIDR(cidr); err != nil {
			f[fmt.Sprintf("firewall.management_cidrs[%d]", i)] = "invalid CIDR"
		}
	}
	if c.Tasks.MaxWorkers < 1 {
		f["tasks.max_workers"] = "must be >= 1"
	}
	if c.Tasks.KeepFor.D() < time.Hour {
		f["tasks.keep_for"] = "must be at least 1h"
	}
	switch c.Log.Level {
	case "debug", "info", "warn", "error":
	default:
		f["log.level"] = "must be debug, info, warn or error"
	}
	if r := c.Resources; r != nil {
		for i, s := range r.Storages {
			if !api.StorageIDRe.MatchString(s.ID) {
				f[fmt.Sprintf("resources.storages[%d].storage", i)] = "invalid storage id"
			}
		}
	}
	if len(f) > 0 {
		return api.Validation(f)
	}
	return nil
}

// StateFile returns a path below paths.state_dir.
func (c *Config) StateFile(elem ...string) string {
	return filepath.Join(append([]string{c.Paths.StateDir}, elem...)...)
}

// FormatError renders a Load/Validate error for humans, listing per-field
// validation messages one per line.
func FormatError(err error) string {
	var e *api.Error
	if !errors.As(err, &e) || len(e.Fields) == 0 {
		return err.Error()
	}
	keys := make([]string, 0, len(e.Fields))
	for k := range e.Fields {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteString(err.Error())
	for _, k := range keys {
		fmt.Fprintf(&b, "\n  %s: %s", k, e.Fields[k])
	}
	return b.String()
}
