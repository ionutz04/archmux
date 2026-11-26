// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package host

import (
	"bufio"
	"os"
	"os/exec"
	"strings"
	"syscall"

	"archmox.dev/archmox/internal/config"
)

// Check is one host prerequisite result (OpenAPI schema Check).
type Check struct {
	ID      string `json:"id"`
	Status  string `json:"status"` // ok | warning | missing | error
	Message string `json:"message"`
	Fix     string `json:"fix,omitempty"` // suggested command, never run automatically
}

const (
	CheckOK      = "ok"
	CheckWarning = "warning"
	CheckMissing = "missing"
	CheckError   = "error"
)

// Env abstracts the host for prerequisite checks (tests replace it).
type Env struct {
	Stat     func(string) (os.FileInfo, error)
	LookPath func(string) (string, error)
	ReadFile func(string) ([]byte, error)
	FSType   func(string) (int64, error)
}

// HostEnv is the real host.
func HostEnv() Env {
	return Env{
		Stat:     os.Stat,
		LookPath: exec.LookPath,
		ReadFile: os.ReadFile,
		FSType: func(p string) (int64, error) {
			var st syscall.Statfs_t
			if err := syscall.Statfs(p, &st); err != nil {
				return 0, err
			}
			return int64(st.Type), nil
		},
	}
}

const btrfsMagic = 0x9123683e

// Prereqs runs the read-only host checks (GET /nodes/{node}/prereqs,
// `archmoxd check`). Nothing is changed; Fix holds a suggestion.
func Prereqs(cfg *config.Config, env Env) []Check {
	var out []Check
	add := func(id, status, msg, fix string) {
		out = append(out, Check{ID: id, Status: status, Message: msg, Fix: fix})
	}
	exists := func(p string) bool { _, err := env.Stat(p); return err == nil }
	bin := func(id, name, pkg, why string, required bool) {
		if p, err := env.LookPath(name); err == nil {
			add(id, CheckOK, name+" found at "+p, "")
			return
		}
		st := CheckWarning
		if required {
			st = CheckMissing
		}
		add(id, st, name+" not found ("+why+")", "pacman -S "+pkg)
	}

	if exists("/dev/kvm") {
		add("kvm", CheckOK, "/dev/kvm present", "")
	} else {
		add("kvm", CheckError, "/dev/kvm missing: no hardware virtualization", "enable VT-x/AMD-V in firmware; modprobe kvm_intel or kvm_amd")
	}
	sock := cfg.Libvirt.Socket
	if sock == "" {
		for _, s := range []string{"/run/libvirt/libvirt-sock", "/run/libvirt/virtqemud-sock"} {
			if exists(s) {
				sock = s
				break
			}
		}
	}
	if sock != "" && exists(sock) {
		add("libvirt", CheckOK, "libvirt socket "+sock, "")
	} else {
		add("libvirt", CheckMissing, "no libvirt socket (libvirtd or virtqemud not running)", "systemctl enable --now libvirtd.socket")
	}
	bin("qemu", "qemu-system-x86_64", "qemu-base", "VMs", true)
	if exists("/usr/share/edk2/x64/OVMF_CODE.4m.fd") {
		add("ovmf", CheckOK, "OVMF firmware present", "")
	} else {
		add("ovmf", CheckWarning, "OVMF firmware missing (UEFI guests)", "pacman -S edk2-ovmf")
	}
	bin("swtpm", "swtpm", "swtpm", "virtual TPM", false)
	bin("dnsmasq", "dnsmasq", "dnsmasq", "libvirt NAT networks", false)
	bin("nft", "nft", "nftables", "firewall", false)
	bin("lxc", "lxc-start", "lxc", "containers", false)
	bin("lxcfs", "lxcfs", "lxcfs", "container /proc views", false)
	if b, err := env.ReadFile("/etc/subuid"); err == nil && hasSubID(b, "root") {
		add("subuid", CheckOK, "root has subordinate uids", "")
	} else {
		add("subuid", CheckWarning, "no /etc/subuid range for root (unprivileged containers)", "usermod --add-subuids 100000-165535 --add-subgids 100000-165535 root")
	}
	if t, err := env.FSType(cfg.Paths.StateDir); err == nil && t == btrfsMagic {
		add("btrfs-nocow", CheckWarning, cfg.Paths.StateDir+" is on btrfs: image directories get chattr +C (nodatacow) when storages are created", "")
	} else if err == nil {
		add("btrfs-nocow", CheckOK, cfg.Paths.StateDir+" is not on btrfs", "")
	}
	if exists(cfg.Tailscale.Socket) {
		add("tailscale", CheckOK, "tailscaled LocalAPI socket present", "")
	} else {
		add("tailscale", CheckWarning, "tailscaled socket "+cfg.Tailscale.Socket+" missing: no UI access via tailscale serve, no clustering", "systemctl enable --now tailscaled")
	}
	if _, err := env.LookPath("ufw"); err == nil {
		add("ufw-8007", CheckWarning, "ufw is installed: once a second node joins, allow the cluster port on tailscale0 (archmox never edits ufw)",
			"ufw allow in on tailscale0 to any port "+itoa(cfg.Listen.ClusterPort)+" proto tcp")
	}
	if exists("/run/docker.sock") {
		add("docker-forward", CheckWarning, "Docker is present: its FORWARD DROP policy blocks bridged guests unless network.docker_compat adds DOCKER-USER accepts (current: "+cfg.Network.DockerCompat+")", "")
	}
	return out
}

func hasSubID(b []byte, user string) bool {
	sc := bufio.NewScanner(strings.NewReader(string(b)))
	for sc.Scan() {
		if strings.HasPrefix(sc.Text(), user+":") {
			return true
		}
	}
	return false
}
