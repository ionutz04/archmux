// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package adopt

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/tasks"
)

// backupLayout names adoption backup directories (UTC, no colons).
const backupLayout = "20060102T150405Z"

// libvirtGuestsFiles are the places distributions keep libvirt-guests settings.
var libvirtGuestsFiles = []string{"/etc/conf.d/libvirt-guests", "/etc/sysconfig/libvirt-guests", "/etc/default/libvirt-guests"}

// BackupInfo is one entry of GET /nodes/{node}/adopt/backups.
type BackupInfo struct {
	Dir   string    `json:"dir"`
	Time  time.Time `json:"time"`
	Files []string  `json:"files"`
}

func isRoot() bool { return os.Geteuid() == 0 }

// hostFile maps a host path to its test override.
func (m *Module) hostFile(p string) string {
	if o, ok := m.Files[p]; ok {
		return o
	}
	return p
}

// writeBackup records every libvirt definition before an adoption changes
// anything (ARCHITECTURE §15.2). Any write error fails the adoption.
func (m *Module) writeBackup(ctx context.Context, log tasks.Logger) (string, error) {
	if m.BackupDir == "" {
		return "", api.Unavailable("no backup directory configured (libvirt.backup_dir)")
	}
	if err := os.MkdirAll(m.BackupDir, 0o700); err != nil {
		return "", fmt.Errorf("backup: %w", err)
	}
	ts := time.Now().UTC().Format(backupLayout)
	dir := filepath.Join(m.BackupDir, ts)
	for i := 1; ; i++ {
		err := os.Mkdir(dir, 0o700)
		if err == nil {
			break
		}
		if !os.IsExist(err) || i > 100 {
			return "", fmt.Errorf("backup: %w", err)
		}
		dir = filepath.Join(m.BackupDir, fmt.Sprintf("%s.%d", ts, i))
	}
	files := map[string][]byte{}
	put := func(name, content string) { files[name] = []byte(content) }

	doms, err := m.VM.Domains(ctx)
	if err != nil {
		return "", fmt.Errorf("backup: list domains: %w", err)
	}
	sort.Slice(doms, func(i, j int) bool { return doms[i].Name < doms[j].Name })
	var list, auto strings.Builder
	fmt.Fprintf(&list, "%-32s %-10s %-10s %-9s %s\n", "domain", "state", "persistent", "autostart", "archmox-vmid")
	for _, d := range doms {
		fmt.Fprintf(&list, "%-32s %-10s %-10t %-9t %d\n", d.Name, d.State, d.Persistent, d.Autostart, d.VMID)
		fmt.Fprintf(&auto, "domain %s %s\n", d.Name, onOff(d.Autostart))
		if d.Persistent {
			x, err := m.VM.DomainXML(ctx, d.Name, true)
			if err != nil {
				return "", fmt.Errorf("backup: inactive XML of %s: %w", d.Name, err)
			}
			put("domain-"+d.Name+".inactive.xml", x)
		}
		if d.State == api.StatusRunning || d.State == api.StatusPaused || !d.Persistent {
			x, err := m.VM.DomainXML(ctx, d.Name, false)
			if err != nil {
				return "", fmt.Errorf("backup: live XML of %s: %w", d.Name, err)
			}
			put("domain-"+d.Name+".live.xml", x)
		}
	}
	nets, err := m.Host.Networks(ctx)
	if err != nil {
		return "", fmt.Errorf("backup: list networks: %w", err)
	}
	fmt.Fprintf(&list, "\n%-32s %-10s %-10s %s\n", "network", "active", "persistent", "autostart")
	for _, n := range nets {
		fmt.Fprintf(&list, "%-32s %-10t %-10t %t\n", n.Name, n.Active, n.Persistent, n.Autostart)
		fmt.Fprintf(&auto, "network %s %s\n", n.Name, onOff(n.Autostart))
		put("net-"+n.Name+".inactive.xml", n.InactiveXML)
		if n.Active && n.XML != n.InactiveXML {
			put("net-"+n.Name+".live.xml", n.XML)
		}
	}
	pools, err := m.Host.Pools(ctx)
	if err != nil {
		log.Printf("backup: storage pools not readable (%v); continuing", err)
	}
	for _, p := range pools {
		put("pool-"+p.Name+".xml", p.XML)
	}
	put("virsh-list.txt", list.String())
	put("autostart.txt", auto.String())
	for _, f := range libvirtGuestsFiles {
		if b, err := os.ReadFile(m.hostFile(f)); err == nil {
			files["libvirt-guests.conf"] = b
			break
		}
	}
	if m.Root() {
		for name, cmd := range map[string][]string{"nft-ruleset.txt": {"nft", "list", "ruleset"}, "ufw-status.txt": {"ufw", "status", "verbose"}} {
			out, err := m.Run(ctx, cmd[0], cmd[1:]...)
			if err != nil {
				log.Printf("backup: %s: %v (recorded anyway)", strings.Join(cmd, " "), err)
			}
			files[name] = out
		}
	} else {
		log.Printf("backup: not root; nft ruleset and ufw status are not recorded")
	}

	names := make([]string, 0, len(files))
	for n := range files {
		names = append(names, n)
	}
	sort.Strings(names)
	var sums strings.Builder
	for _, n := range names {
		if err := writeFileSync(filepath.Join(dir, n), files[n]); err != nil {
			return "", fmt.Errorf("backup: %w", err)
		}
		h := sha256.Sum256(files[n])
		fmt.Fprintf(&sums, "%s  %s\n", hex.EncodeToString(h[:]), n)
	}
	if err := writeFileSync(filepath.Join(dir, "SHA256SUMS"), []byte(sums.String())); err != nil {
		return "", fmt.Errorf("backup: %w", err)
	}
	log.Printf("backup: %d files and SHA256SUMS written to %s", len(names), dir)
	return dir, nil
}

func onOff(b bool) string {
	if b {
		return "on"
	}
	return "off"
}

func writeFileSync(p string, b []byte) error {
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(b); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// listBackups returns the adoption backup directories, newest first.
func (m *Module) listBackups() ([]BackupInfo, error) {
	out := []BackupInfo{}
	ents, err := os.ReadDir(m.BackupDir)
	if os.IsNotExist(err) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	for _, e := range ents {
		if !e.IsDir() {
			continue
		}
		stamp, _, _ := strings.Cut(e.Name(), ".")
		t, err := time.Parse(backupLayout, stamp)
		if err != nil {
			continue // per-VMID pre-redefine backups of WP-vm live here too
		}
		dir := filepath.Join(m.BackupDir, e.Name())
		fs, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		bi := BackupInfo{Dir: dir, Time: t, Files: []string{}}
		for _, f := range fs {
			bi.Files = append(bi.Files, f.Name())
		}
		out = append(out, bi)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Dir > out[j].Dir })
	return out, nil
}

// backupFile returns the content of a file in a backup directory.
func backupFile(dir, name string) (string, error) {
	b, err := os.ReadFile(filepath.Join(dir, name))
	return string(b), err
}
