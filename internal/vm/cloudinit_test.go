// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package vm

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/kdomanski/iso9660"

	"archmox.dev/archmox/internal/api"
)

func TestCloudInitRender(t *testing.T) {
	cfg := &api.VMConfig{VMID: 9001, Name: "amx-test-9001",
		Nets: map[string]api.NICConfig{"net0": {MAC: "52:54:00:AA:BB:CC", Network: "amxtest0"}, "net1": {MAC: "52:54:00:00:00:01", Network: "amxtest0"}},
		CloudInit: &api.CloudInitConfig{User: "ubuntu", Password: "s3cret", SSHKeys: []string{"ssh-ed25519 AAAA test"},
			IPConfig:   map[string]api.CloudInitIP{"net0": {IP: "10.250.1.5/24", GW: "10.250.1.1", IP6: "auto"}},
			Nameserver: "10.250.1.1 1.1.1.1", SearchDomain: "lab.local", Upgrade: true}}
	ud := renderUserData(cfg)
	for _, want := range []string{"#cloud-config", `hostname: "amx-test-9001"`, `user: "ubuntu"`, `password: "s3cret"`, "ssh_authorized_keys:", `  - "ssh-ed25519 AAAA test"`, "package_upgrade: true", `fqdn: "amx-test-9001.lab.local"`} {
		if !strings.Contains(ud, want) {
			t.Errorf("user-data missing %q:\n%s", want, ud)
		}
	}
	nd := renderNetworkData(cfg)
	for _, want := range []string{"version: 1", "name: eth0", `mac_address: "52:54:00:aa:bb:cc"`, `address: "10.250.1.5/24"`, `gateway: "10.250.1.1"`, "type: ipv6_slaac", "name: eth1", "- type: dhcp\n", "type: nameserver", `- "1.1.1.1"`, `- "lab.local"`} {
		if !strings.Contains(nd, want) {
			t.Errorf("network-config missing %q:\n%s", want, nd)
		}
	}
	id1 := cloudInitInstanceID(cfg)
	cfg.CloudInit.User = "other"
	if id2 := cloudInitInstanceID(cfg); id1 == id2 {
		t.Error("instance-id did not change with the config")
	}
}

// TestISOWriter: the NoCloud image parses with an independent reader and
// keeps the exact file names through Rock Ridge.
func TestISOWriter(t *testing.T) {
	img, err := buildISO(cloudInitData{UserData: "#cloud-config\nhostname: x\n", MetaData: "instance-id: i-1\n", NetworkData: strings.Repeat("version: 1\n", 300)})
	if err != nil {
		t.Fatal(err)
	}
	if len(img)%isoSector != 0 {
		t.Fatalf("image size %d is not sector aligned", len(img))
	}
	if p := os.Getenv("ARCHMOX_ISO_DUMP"); p != "" {
		if err := os.WriteFile(p, img, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	im, err := iso9660.OpenImage(bytes.NewReader(img))
	if err != nil {
		t.Fatal(err)
	}
	if label, _ := im.Label(); strings.TrimSpace(label) != "CIDATA" {
		t.Errorf("label %q", label)
	}
	root, err := im.RootDir()
	if err != nil {
		t.Fatal(err)
	}
	kids, err := root.GetChildren()
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, k := range kids {
		b, err := io.ReadAll(k.Reader())
		if err != nil {
			t.Fatal(err)
		}
		got[k.Name()] = string(b)
	}
	if got["user-data"] != "#cloud-config\nhostname: x\n" || got["meta-data"] != "instance-id: i-1\n" || len(got["network-config"]) != 11*300 {
		t.Errorf("files: %v", keysOf(got))
	}
}

func keysOf(m map[string]string) []string {
	var out []string
	for k, v := range m {
		out = append(out, fmt.Sprintf("%s(%d)", k, len(v)))
	}
	sortStrings(out)
	return out
}
