// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package vm

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kdomanski/iso9660"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/server"
	"archmox.dev/archmox/internal/storage"
	"archmox.dev/archmox/internal/store"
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

// ciStorage: Alloc reports that the seed volume already exists (left behind
// by an earlier guest with the same VMID); Path maps it into a temp dir.
type ciStorage struct {
	storage.Manager
	dir string
}

func (s ciStorage) Alloc(context.Context, string, api.VMID, string, int64, string) (string, error) {
	return "", api.Conflict("volume teststore:9001/vm-9001-cloudinit.raw already exists")
}

func (s ciStorage) Path(_ context.Context, volid string) (string, string, error) {
	return filepath.Join(s.dir, strings.ReplaceAll(volid, "/", "_")), "raw", nil
}

// Found live: a stale vm-<id>-cloudinit.raw made every start log "cloud-init
// ISO not regenerated: conflict" and boot the guest without its seed.
func TestCloudInitReusesExistingSeedVolume(t *testing.T) {
	dir := t.TempDir()
	m := &Module{Storage: ciStorage{dir: dir}, deps: &server.Deps{Store: store.NewMemory()}}
	cfg := &api.VMConfig{
		VMID: 9001, Name: "amxtest-9001", Machine: "pc-q35-11.1",
		Disks:     map[string]api.DiskConfig{"scsi0": {Volume: "teststore:9001/vm-9001-disk-0.qcow2"}},
		Nets:      map[string]api.NICConfig{"net0": {MAC: "52:54:00:00:90:01"}},
		CloudInit: &api.CloudInitConfig{User: "amxtest", IPConfig: map[string]api.CloudInitIP{"net0": {IP: "dhcp"}}},
	}
	wrote, err := m.ensureCloudInit(context.Background(), cfg, false)
	if err != nil || !wrote {
		t.Fatalf("ensureCloudInit: wrote=%v err=%v", wrote, err)
	}
	slot, ok := cloudInitDiskSlot(cfg)
	if !ok || cfg.Disks[slot].Volume != "teststore:9001/vm-9001-cloudinit.raw" {
		t.Fatalf("seed not attached: %+v", cfg.Disks)
	}
	if fi, err := os.Stat(filepath.Join(dir, "teststore:9001_vm-9001-cloudinit.raw")); err != nil || fi.Size() == 0 {
		t.Fatalf("seed ISO not written: %v", err)
	}
}

func TestCloneGetsOneSeedInTheSourceSlot(t *testing.T) {
	disks := map[string]api.DiskConfig{
		"scsi0": {Volume: "teststore:9003/vm-9003-disk-0.qcow2"},
		"sata1": {Volume: "teststore:9002/vm-9002-cloudinit.raw", Media: "cdrom", Format: "raw"},
	}
	dropCloudInitSeeds(disks)
	m := &Module{Storage: ciStorage{dir: t.TempDir()}, deps: &server.Deps{Store: store.NewMemory()}}
	cfg := &api.VMConfig{VMID: 9001, Machine: "pc-q35-11.1", Disks: disks, CloudInit: &api.CloudInitConfig{User: "amxtest"}}
	if _, err := m.ensureCloudInit(context.Background(), cfg, true); err != nil {
		t.Fatal(err)
	}
	cds := 0
	for slot, d := range cfg.Disks {
		if d.Media == "cdrom" {
			cds++
			if !strings.HasPrefix(slot, "scsi") || !strings.Contains(d.Volume, "-cloudinit.") {
				t.Errorf("unexpected CD-ROM %s: %+v", slot, d)
			}
		}
	}
	if cds != 1 {
		t.Fatalf("want exactly one CD-ROM (the seed), got %d: %+v", cds, cfg.Disks)
	}
}
