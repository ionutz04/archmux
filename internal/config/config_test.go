// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"archmox.dev/archmox/internal/api"
)

func writeFile(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "archmox.yaml")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestDefaultsValid(t *testing.T) {
	c := Defaults()
	c.Node.Name = "node1" // the test host name may not be a DNS label
	if err := c.Validate(); err != nil {
		t.Fatalf("defaults invalid: %s", FormatError(err))
	}
}

func TestLoadMissingAndEmpty(t *testing.T) {
	if h, _ := os.Hostname(); !api.NodeNameRe.MatchString(strings.ToLower(strings.SplitN(h, ".", 2)[0])) {
		t.Skip("hostname is not a DNS label")
	}
	c, err := Load(filepath.Join(t.TempDir(), "nope.yaml"))
	if err != nil {
		t.Fatalf("missing file: %v", err)
	}
	if c.Listen.Socket != DefaultSocket {
		t.Errorf("socket = %q", c.Listen.Socket)
	}
	for _, content := range []string{"", "# only a comment\n", "version: 1\n"} {
		c, err := Load(writeFile(t, content))
		if err != nil {
			t.Fatalf("%q: %v", content, err)
		}
		if c.Tasks.MaxWorkers != 8 || c.Resources != nil {
			t.Errorf("%q: unexpected config %+v", content, c.Tasks)
		}
	}
}

func TestLoadDevConfigOverlaysDefaults(t *testing.T) {
	c, err := Load("../../dev/dev.yaml")
	if err != nil {
		t.Fatal(FormatError(err))
	}
	if c.Paths.StateDir != "/var/lib/archmox-dev" || c.Listen.ClusterPort != 18007 || c.Listen.HTTP != "127.0.0.1:18006" {
		t.Errorf("file values not applied: %+v %+v", c.Paths, c.Listen)
	}
	if c.Tailscale.Serve.Enabled {
		t.Error("serve.enabled should be false")
	}
	// Keys absent from the file keep their defaults.
	if c.Node.VMIDRange != [2]int{100, 999999} || c.Tailscale.Socket != DefaultTSSocket || c.Tailscale.Serve.HTTPSPort != 8006 {
		t.Errorf("defaults lost: %+v %+v", c.Node, c.Tailscale)
	}
	if c.Cluster.Discovery.Interval.D() != 30*time.Second {
		t.Errorf("interval = %v", c.Cluster.Discovery.Interval.D())
	}
}

func TestLoadFullExample(t *testing.T) {
	for _, p := range []string{"../../packaging/archmox.yaml.example", "../../packaging/archmox.yaml.default"} {
		c, err := Load(p)
		if err != nil {
			if strings.Contains(err.Error(), "node.name") {
				t.Skip("hostname is not a DNS label")
			}
			t.Fatalf("%s: %s", p, FormatError(err))
		}
		if u := c.Auth.Tailscale.Users; len(u) != 1 || u[0].Login != "ionutz.jr@gmail.com" || len(u[0].Roles) != 1 || u[0].Roles[0] != "Administrator" || u[0].Path != "/" || c.Auth.Tailscale.Autocreate {
			t.Errorf("%s: Administrator mapping = %+v autocreate=%v", p, u, c.Auth.Tailscale.Autocreate)
		}
		if !strings.HasSuffix(p, ".example") {
			continue
		}
		if c.Node.Name != "omarchyhq" || c.Node.Tags[0] != "workstation" {
			t.Errorf("node = %+v", c.Node)
		}
		if c.Auth.TicketLifetime.D() != 2*time.Hour || len(c.Auth.Tailscale.Users) != 1 || c.Auth.Tailscale.Users[0].Roles[0] != "Administrator" {
			t.Errorf("auth = %+v", c.Auth)
		}
		r := c.Resources
		if r == nil {
			t.Fatal("resources not decoded")
		}
		if r.Owner != api.ManagedByConfig {
			t.Errorf("owner = %q, want config", r.Owner)
		}
		if len(r.Storages) != 2 || r.Storages[0].ID != "local" || r.Storages[0].NoCoW != nil {
			t.Fatalf("storages = %+v", r.Storages)
		}
		if s := r.Storages[1]; s.ID != "libvirt-images" || s.NoCoW == nil || *s.NoCoW || len(s.Content) != 2 {
			t.Errorf("storage[1] = %+v", s)
		}
		if len(r.Users) != 1 || r.Users[0].UserID != "ionutz@pam" || len(r.ACL) != 1 || r.ACL[0].RoleID != "Administrator" || !r.ACL[0].Propagate {
			t.Errorf("access = %+v %+v", r.Users, r.ACL)
		}
	}
}

func TestLoadErrors(t *testing.T) {
	cases := map[string]struct{ yaml, want string }{
		"unknown top key":      {"version: 1\nbogus: 1\n", "field bogus not found"},
		"unknown nested key":   {"listen:\n  sockett: /x\n", "field sockett not found"},
		"unknown resource key": {"resources:\n  storages:\n    - storage: a\n      typo: 1\n", `unknown field "typo"`},
		"bad duration":         {"tasks:\n  keep_for: forever\n", "invalid duration"},
		"bad vmid_range len":   {"node:\n  name: n1\n  vmid_range: [1, 2, 3]\n", "vmid_range"},
		"two documents":        {"version: 1\n---\nversion: 1\n", "multiple YAML documents"},
		"dry run in file":      {"node: {name: n1}\nresources:\n  dry_run: true\n", "dry_run"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := Load(writeFile(t, tc.yaml))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want containing %q", err, tc.want)
			}
		})
	}
}

func TestValidationFields(t *testing.T) {
	_, err := Load(writeFile(t, `
version: 2
node: {name: Bad_Name, vmid_range: [50, 10]}
paths: {state_dir: relative}
listen: {http: "nohostport", cluster_port: 70000}
cluster:
  max_voters: 4
  auto_accept: sometimes
  join: {accept_invitations: maybe}
network: {backend: systemd, docker_compat: yes}
firewall: {management_cidrs: [not-a-cidr]}
tasks: {max_workers: 0}
log: {level: verbose}
auth:
  tailscale:
    users: [{login: "", roles: []}]
resources:
  storages: [{storage: "Bad ID", type: dir}]
`))
	var e *api.Error
	if err == nil || !errors.As(err, &e) || e.Code != api.CodeValidation {
		t.Fatalf("want validation error, got %v", err)
	}
	for _, k := range []string{
		"version", "node.name", "node.vmid_range", "paths.state_dir", "listen.http", "listen.cluster_port",
		"cluster.max_voters", "cluster.auto_accept", "cluster.join.accept_invitations", "network.backend",
		"network.docker_compat", "firewall.management_cidrs[0]", "tasks.max_workers", "log.level",
		"auth.tailscale.users[0].login", "auth.tailscale.users[0].roles", "resources.storages[0].storage",
	} {
		if _, ok := e.Fields[k]; !ok {
			t.Errorf("missing field error %q", k)
		}
	}
	if s := FormatError(err); !strings.Contains(s, "\n  node.name: ") {
		t.Errorf("FormatError = %q", s)
	}
}

func TestAutoAcceptTags(t *testing.T) {
	c := Defaults()
	c.Node.Name = "n1"
	for _, v := range []string{"none", "all", "tag:a", "tag:a, tag:b"} {
		c.Cluster.AutoAccept = v
		if err := c.Validate(); err != nil {
			t.Errorf("%q: %s", v, FormatError(err))
		}
	}
	c.Cluster.AutoAccept = "all"
	c.Cluster.Join.AcceptInvitations = "cluster:abc,def"
	if err := c.Validate(); err != nil {
		t.Error(FormatError(err))
	}
}
