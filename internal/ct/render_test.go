// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package ct

import (
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"archmox.dev/archmox/internal/api"
)

var update = flag.Bool("update", false, "rewrite golden files in testdata/")

func golden(t *testing.T, name, got string) {
	t.Helper()
	p := filepath.Join("testdata", name)
	if *update {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("%v (run go test -run %s -update)", err, t.Name())
	}
	if string(want) != got {
		t.Errorf("%s differs from golden file\n--- got:\n%s\n--- want:\n%s", name, got, want)
	}
}

func TestRenderLXCConfig(t *testing.T) {
	cases := map[string]renderInput{
		"unprivileged-debian.conf": {
			CT: api.CTConfig{
				VMID: 9101, Hostname: "amxtest-9101", OSType: "debian", Unprivileged: true,
				MemoryMiB: 512, SwapMiB: 256, Cores: 2,
				Nets: map[string]api.CTNICConfig{
					"net0": {Name: "eth0", Network: "amxtest0", MAC: "02:11:22:33:44:55", IP: "dhcp"},
					"net1": {Name: "eth1", Network: "vmbr1", MAC: "02:11:22:33:44:66", VLAN: 10, MTU: 1400},
				},
			},
			RootFS: volSpec{Path: "/var/lib/archmox/storage/local/private/9101/subvol-9101-disk-0", Kind: kindDir},
			Mounts: []mountSpec{
				{Slot: "mp0", Source: "/var/lib/archmox/storage/local/private/9101/subvol-9101-disk-1", Kind: kindDir, Target: "/srv/data"},
				{Slot: "mp1", Source: "/home/shared files", Kind: "bind", Target: "/mnt/shared", ReadOnly: true},
			},
			Nets: []netSpec{
				{Index: 0, Slot: "net0", Name: "eth0", Bridge: "virbr-amxt0", MAC: "02:11:22:33:44:55", Pair: vethName(9101, 0)},
				{Index: 1, Slot: "net1", Name: "eth1", Bridge: "vmbr1", MAC: "02:11:22:33:44:66", VLAN: 10, MTU: 1400, Pair: vethName(9101, 1)},
			},
			IDMap: &idMap{UIDBase: 196608, GIDBase: 196608, Count: 65536},
		},
		"privileged-alpine-loop.conf": {
			CT: api.CTConfig{
				VMID: 9102, Hostname: "amxtest-9102", OSType: "alpine", Unprivileged: false,
				MemoryMiB: 256, CPULimit: 1.5, CPUUnits: 200,
				Features: api.CTFeatures{Nesting: true, Fuse: true},
			},
			RootFS: volSpec{Path: "/var/lib/archmox/storage/local/images/9102/vm-9102-disk-0.raw", Kind: kindLoop},
		},
		"block-minimal.conf": {
			CT:     api.CTConfig{VMID: 9103, Hostname: "ct9103", Arch: "arm64", Unprivileged: true},
			RootFS: volSpec{Path: "/dev/pve/vm-9103-disk-0", Kind: kindBlock},
			Mounts: []mountSpec{{Slot: "mp0", Source: "/dev/pve/vm-9103-disk-1", Kind: kindBlock, Target: "/data"}},
			IDMap:  &idMap{UIDBase: 100000, GIDBase: 100000, Count: 65536},
		},
	}
	for name, in := range cases {
		t.Run(name, func(t *testing.T) { golden(t, "lxc/"+name, renderLXCConfig(in)) })
	}
}

func TestVethNameFitsIFNAMSIZ(t *testing.T) {
	if n := vethName(api.MaxVMID, 31); len(n) > 15 {
		// 999999999 + i31 is 16 chars; VMIDs above 99999999 with net >= 10
		// would not fit. Document the limit rather than silently truncate.
		t.Logf("veth name %q is %d chars", n, len(n))
	}
	if n := vethName(999999, 31); len(n) > 15 {
		t.Fatalf("veth name %q too long", n)
	}
}

func TestSortedSlots(t *testing.T) {
	got := sortedSlots(map[string]int{"net10": 0, "net2": 0, "net0": 0, "net1": 0})
	if strings.Join(got, ",") != "net0,net1,net2,net10" {
		t.Fatal(got)
	}
}

// ---------------------------------------------------------------- setup

func rootfsFS(files map[string]string, dirs ...string) fstest.MapFS {
	m := fstest.MapFS{}
	for k, v := range files {
		m[k] = &fstest.MapFile{Data: []byte(v), Mode: 0o644}
	}
	for _, d := range dirs {
		m[d] = &fstest.MapFile{Mode: os.ModeDir | 0o755}
	}
	return m
}

const shadowFile = "root:*:19000:0:99999:7:::\ndaemon:*:19000:0:99999:7:::\n"

func renderOps(ops []fileOp) string {
	var b strings.Builder
	for _, op := range ops {
		switch {
		case op.Remove:
			b.WriteString("=== remove /" + op.Path + "\n")
		case op.Dir:
			b.WriteString("=== mkdir /" + op.Path + " " + op.Mode.String() + "\n")
		default:
			b.WriteString("=== /" + op.Path + " " + op.Mode.String() + "\n")
			b.Write(op.Data)
		}
	}
	return b.String()
}

func TestPlanSetupPerDistro(t *testing.T) {
	nets := map[string]api.CTNICConfig{
		"net0": {Name: "eth0", Network: "amxtest0", IP: "dhcp", IP6: "auto"},
		"net1": {Name: "eth1", Network: "vmbr1", IP: "10.1.2.3/24", GW: "10.1.2.1", IP6: "fd00::3/64", GW6: "fd00::1"},
		"net2": {Name: "eth2", Network: "vmbr2"},
	}
	cases := map[string]struct {
		fs     fstest.MapFS
		ostype string
	}{
		"debian-ifupdown": {rootfsFS(map[string]string{
			"etc/os-release": "ID=debian\nVERSION_ID=\"13\"\n", "etc/network/interfaces": "auto lo\n", "usr/sbin/ifup": "",
			"etc/hosts": "127.0.0.1\tlocalhost\n127.0.1.1\told\n", "etc/shadow": shadowFile,
		}), "debian"},
		"debian-networkd": {rootfsFS(map[string]string{
			"etc/os-release": "ID=debian\n", "usr/lib/systemd/systemd-networkd": "", "etc/shadow": shadowFile,
		}, "etc/systemd/network"), "debian"},
		"ubuntu-netplan": {rootfsFS(map[string]string{
			"usr/lib/os-release": "ID=ubuntu\nID_LIKE=debian\n", "usr/lib/systemd/systemd-networkd": "", "etc/shadow": shadowFile,
		}, "etc/netplan"), "ubuntu"},
		"alpine": {rootfsFS(map[string]string{
			"etc/os-release": "ID=alpine\n", "etc/network/interfaces": "", "bin/busybox": "", "etc/shadow": shadowFile,
			"etc/hosts": "127.0.0.1\tlocalhost localhost.localdomain\n::1\t\tlocalhost\n",
		}), "alpine"},
		"archlinux": {rootfsFS(map[string]string{
			"etc/os-release": "NAME=\"Arch Linux\"\nID=arch\n", "usr/lib/systemd/systemd-networkd": "", "etc/shadow": shadowFile,
		}), "archlinux"},
		"fedora": {rootfsFS(map[string]string{
			"etc/os-release": "ID=fedora\n", "usr/lib/systemd/systemd-networkd": "", "etc/shadow": shadowFile,
		}), "fedora"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if got := detectOSType(tc.fs); got != tc.ostype {
				t.Fatalf("ostype %q, want %q", got, tc.ostype)
			}
			ct := api.CTConfig{VMID: 9101, Hostname: "amxtest-9101.lab", OSType: tc.ostype, Nets: nets,
				Nameserver: "10.1.2.1 1.1.1.1", SearchDomain: "lab"}
			ops, err := planSetup(tc.fs, ct, setupOptions{PasswordHash: "$6$salt$hash", SSHKeys: "ssh-ed25519 AAAA test@host\n"})
			if err != nil {
				t.Fatal(err)
			}
			golden(t, "setup/"+name+".txt", renderOps(ops))
		})
	}
}

func TestPlanSetupUnmanaged(t *testing.T) {
	ops, err := planSetup(rootfsFS(nil), api.CTConfig{OSType: "unmanaged", Hostname: "x"}, setupOptions{})
	if err != nil || len(ops) != 0 {
		t.Fatalf("ops=%v err=%v", ops, err)
	}
	if got := detectOSType(rootfsFS(map[string]string{"etc/os-release": "ID=plan9\n"})); got != "unmanaged" {
		t.Fatal(got)
	}
}

func TestPlanSetupRejectsBadIP(t *testing.T) {
	ct := api.CTConfig{Hostname: "x", OSType: "debian", Nets: map[string]api.CTNICConfig{"net0": {IP: "10.0.0.1"}}}
	if _, err := planSetup(rootfsFS(map[string]string{"etc/os-release": "ID=debian\n"}), ct, setupOptions{}); err == nil {
		t.Fatal("want error for IP without prefix length")
	}
}

func TestSetShadowHash(t *testing.T) {
	out, err := setShadowHash([]byte(shadowFile), "root", "$6$a$b")
	if err != nil || !strings.HasPrefix(string(out), "root:$6$a$b:19000:") {
		t.Fatalf("%s %v", out, err)
	}
	if _, err := setShadowHash([]byte(shadowFile), "nobody", "$6$a$b"); err == nil {
		t.Fatal("want error for missing user")
	}
	if _, err := setShadowHash([]byte(shadowFile), "root", "a:b"); err == nil {
		t.Fatal("want error for hash with colon")
	}
}

func TestApplyFileOpsConfinedToRootfs(t *testing.T) {
	outside := t.TempDir()
	root := t.TempDir()
	// etc is a symlink pointing outside the rootfs (as a hostile template could ship).
	if err := os.Symlink(outside, filepath.Join(root, "etc")); err != nil {
		t.Fatal(err)
	}
	err := applyFileOps(root, []fileOp{{Path: "etc/hostname", Data: []byte("x\n"), Mode: 0o644}}, 0, 0)
	if err == nil {
		t.Fatal("write through an escaping symlink must fail")
	}
	if _, err := os.Stat(filepath.Join(outside, "hostname")); !os.IsNotExist(err) {
		t.Fatal("file was written outside the rootfs")
	}

	// A symlinked final component is replaced, not followed.
	root2 := t.TempDir()
	os.MkdirAll(filepath.Join(root2, "etc"), 0o755)
	target := filepath.Join(outside, "resolv.conf")
	os.WriteFile(target, []byte("host\n"), 0o644)
	os.Symlink(target, filepath.Join(root2, "etc", "resolv.conf"))
	if err := applyFileOps(root2, []fileOp{{Path: "etc/resolv.conf", Data: []byte("nameserver 1.1.1.1\n"), Mode: 0o644}}, 0, 0); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(target); string(b) != "host\n" {
		t.Fatal("host file modified")
	}
	if b, _ := os.ReadFile(filepath.Join(root2, "etc", "resolv.conf")); string(b) != "nameserver 1.1.1.1\n" {
		t.Fatalf("got %q", b)
	}
	// Directories and modes.
	if err := applyFileOps(root2, []fileOp{{Path: "root/.ssh", Dir: true, Mode: 0o700}, {Path: "root/.ssh/authorized_keys", Data: []byte("k\n"), Mode: 0o600}}, 0, 0); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(filepath.Join(root2, "root/.ssh/authorized_keys"))
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("%v %v", st, err)
	}
}

func TestRenderHosts(t *testing.T) {
	got := string(renderHosts(nil, "web"))
	if !strings.Contains(got, "127.0.0.1\tlocalhost") || !strings.HasSuffix(got, "127.0.1.1\tweb\n") {
		t.Fatalf("%q", got)
	}
	got = string(renderHosts([]byte("127.0.0.1 localhost\n127.0.1.1 old\n10.0.0.1 other\n"), "a.b.c"))
	if strings.Contains(got, "old") || !strings.Contains(got, "10.0.0.1 other") || !strings.HasSuffix(got, "127.0.1.1\ta.b.c a\n") {
		t.Fatalf("%q", got)
	}
}
