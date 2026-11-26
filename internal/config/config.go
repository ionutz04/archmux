// Package config defines the schema of /etc/archmox/archmox.yaml.
//
// CONTRACT: the yaml keys are documented in docs/ARCHITECTURE.md §6 and used
// by the Ansible role template (ansible/.../archmox_node/templates/archmox.yaml.j2).
// Owned by WP-core. YAML parsing (gopkg.in/yaml.v3) is added by WP-core;
// the skeleton only defines the types and defaults.
package config

import (
	"os"
	"strings"
	"time"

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
	// through the same engine as POST /api/v1/apply.
	Resources *api.ApplyRequest `yaml:"resources,omitempty" json:"resources,omitempty"`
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
// A missing file is not an error: the defaults describe a working single node.
//
// TODO(WP-core): parse YAML with gopkg.in/yaml.v3 (KnownFields(true)).
func Load(path string) (*Config, error) {
	if path == "" {
		path = DefaultPath
	}
	c := Defaults()
	if _, err := os.Stat(path); err != nil {
		if os.IsNotExist(err) {
			return c, c.Validate()
		}
		return nil, err
	}
	return nil, api.ErrNotImplemented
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
	if c.Node.VMIDRange[0] < int(api.MinVMID) || c.Node.VMIDRange[1] < c.Node.VMIDRange[0] {
		f["node.vmid_range"] = "invalid range"
	}
	if c.Cluster.MaxVoters < 1 || c.Cluster.MaxVoters%2 == 0 {
		f["cluster.max_voters"] = "must be an odd number >= 1"
	}
	if len(f) > 0 {
		return api.Validation(f)
	}
	return nil
}
