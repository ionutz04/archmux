// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package backup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/auth"
	"archmox.dev/archmox/internal/server"
	"archmox.dev/archmox/internal/tasks"
	"archmox.dev/archmox/internal/version"
)

// vzdumpRun is one backup run (API call or job).
type vzdumpRun struct {
	api.BackupRequest
	Job       string             // job id ("" = manual)
	Retention *api.PruneSettings // prune after each guest (jobs)
}

func validMode(mode string) bool {
	return mode == "" || mode == "snapshot" || mode == "suspend" || mode == "stop"
}

// checkBackupStorage verifies that storage exists here and holds backups.
func (m *Module) checkBackupStorage(ctx context.Context, id string) error {
	if id == "" {
		return api.Validation(map[string]string{"storage": "required"})
	}
	sc, err := m.Storage.Get(ctx, id)
	if err != nil {
		return err
	}
	for _, c := range sc.Content {
		if c == api.ContentBackup {
			if len(sc.Nodes) > 0 && !contains(sc.Nodes, m.node) {
				return api.Validation(map[string]string{"storage": fmt.Sprintf("storage %s is not available on node %s", id, m.node)})
			}
			return nil
		}
	}
	return api.Validation(map[string]string{"storage": fmt.Sprintf("storage %s does not allow content backup", id)})
}

func contains[T comparable](xs []T, x T) bool {
	for _, y := range xs {
		if y == x {
			return true
		}
	}
	return false
}

func (m *Module) hVzdump(r *server.Request) (any, error) {
	if err := m.ready(); err != nil {
		return nil, err
	}
	var req api.BackupRequest
	if err := r.Decode(&req); err != nil {
		return nil, err
	}
	ctx := r.Context()
	if len(req.VMIDs) == 0 {
		return nil, api.Validation(map[string]string{"vmids": "at least one VMID is required"})
	}
	if !validMode(req.Mode) {
		return nil, api.Validation(map[string]string{"mode": "must be snapshot, suspend or stop"})
	}
	if _, err := compressor(req.Compress); err != nil {
		return nil, err
	}
	if err := m.checkBackupStorage(ctx, req.Storage); err != nil {
		return nil, err
	}
	if err := r.Check("/storage/"+req.Storage, auth.DatastoreAllocateSpace); err != nil {
		return nil, err
	}
	seen := map[api.VMID]bool{}
	for _, id := range req.VMIDs {
		if seen[id] {
			return nil, api.Validation(map[string]string{"vmids": fmt.Sprintf("duplicate VMID %d", id)})
		}
		seen[id] = true
		g, ok := m.lookupGuest(ctx, id)
		if !ok {
			return nil, api.NotFound("guest %d not found", id)
		}
		if g.Node != m.node {
			return nil, api.BadRequest("guest %d is on node %s; back it up there", id, g.Node)
		}
		if err := r.Check("/vms/"+id.String(), auth.VMBackup); err != nil {
			return nil, err
		}
	}
	return m.startVzdump(ctx, r.Principal.ID(), vzdumpRun{BackupRequest: req})
}

// startVzdump starts the vzdump task for a validated run.
func (m *Module) startVzdump(ctx context.Context, user string, run vzdumpRun) (api.TaskRef, error) {
	spec := tasks.Spec{Type: "vzdump", User: user}
	if len(run.VMIDs) == 1 {
		spec.VMID = run.VMIDs[0]
	} else if run.Job != "" {
		spec.ID = run.Job
	}
	upid, err := m.deps.Tasks.Start(ctx, spec, func(ctx context.Context, log tasks.Logger) error {
		return m.runVzdump(ctx, run, log)
	})
	if err != nil {
		return api.TaskRef{}, err
	}
	return api.TaskRef{UPID: upid}, nil
}

// runVzdump backs up every guest of run, one after the other. A failed
// guest does not stop the others; the task fails if any failed.
func (m *Module) runVzdump(ctx context.Context, run vzdumpRun, log tasks.Logger) error {
	if run.Mode == "" {
		run.Mode = "snapshot"
	}
	if run.Compress == "" {
		run.Compress = "zstd"
	}
	if run.Job != "" {
		log.Printf("backup job %s: %d guest(s) to storage %s (mode %s, compress %s)", run.Job, len(run.VMIDs), run.Storage, run.Mode, run.Compress)
	}
	var failed []string
	for i, vmid := range run.VMIDs {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		g, ok := m.lookupGuest(ctx, vmid)
		if !ok {
			failed = append(failed, fmt.Sprintf("%d: not found", vmid))
			log.Printf("ERROR: guest %d not found", vmid)
			continue
		}
		log.Printf("== %s %d (%s): backup started (%d/%d)", kindName(g.Type), vmid, g.Name, i+1, len(run.VMIDs))
		start := m.Now()
		volid, size, err := m.backupGuest(ctx, g, run, log)
		if err != nil {
			failed = append(failed, fmt.Sprintf("%d: %v", vmid, err))
			log.Printf("ERROR: %s %d: backup failed: %v", kindName(g.Type), vmid, err)
			continue
		}
		log.Printf("== %s %d: archive %s (%s) written in %s", kindName(g.Type), vmid, volid, humanBytes(size), m.Now().Sub(start).Round(time.Second))
		if run.Retention != nil && !PruneEmpty(*run.Retention) {
			if err := m.pruneGuest(ctx, run.Storage, g, *run.Retention, log); err != nil {
				log.Printf("WARNING: prune of %d failed: %v", vmid, err)
			}
		}
	}
	if len(failed) > 0 {
		return fmt.Errorf("backup failed for %d of %d guest(s): %s", len(failed), len(run.VMIDs), strings.Join(failed, "; "))
	}
	return nil
}

// notes expands the notes template ({{guestname}} {{vmid}} {{node}} {{cluster}}).
func (m *Module) notes(tmpl string, g guestRef) string {
	r := strings.NewReplacer("{{guestname}}", g.Name, "{{vmid}}", g.VMID.String(), "{{node}}", m.node, "{{cluster}}", m.node)
	return r.Replace(tmpl)
}

// backupGuest writes one archive and returns its volid and size.
func (m *Module) backupGuest(ctx context.Context, g guestRef, run vzdumpRun, log tasks.Logger) (string, int64, error) {
	release, err := m.lockGuest(ctx, g, api.LockBackup)
	if err != nil {
		return "", 0, err
	}
	defer release()
	at := m.Now()
	name := ArchiveName(g.Type, g.VMID, at, run.Compress)
	volid := run.Storage + ":backup/" + name
	path, _, err := m.Storage.Path(ctx, volid)
	if err != nil {
		return "", 0, err
	}
	if _, err := os.Stat(path); err == nil {
		return "", 0, api.Conflict("archive %s exists", volid)
	}
	dumpDir := filepath.Dir(path)
	if err := os.MkdirAll(dumpDir, 0o755); err != nil {
		return "", 0, err
	}
	stage, err := os.MkdirTemp(dumpDir, ".vzdump-"+g.VMID.String()+"-")
	if err != nil {
		return "", 0, err
	}
	defer os.RemoveAll(stage)
	// QEMU (running as its own user) writes the push-backup targets: the
	// stage must be traversable, not listable.
	if err := os.Chmod(stage, 0o711); err != nil {
		return "", 0, err
	}
	man := &api.BackupManifest{Version: 1, Type: g.Type, VMID: g.VMID, Node: m.node, Time: at.UTC(), Mode: run.Mode, Tool: "archmox " + version.Version}
	switch g.Type {
	case api.GuestQEMU:
		err = m.backupVM(ctx, g, stage, run.Mode, man, log)
	default:
		err = m.backupCT(ctx, g, stage, run.Mode, man, log)
	}
	if err != nil {
		return "", 0, err
	}
	notes := m.notes(run.Notes, g)
	man.Notes = notes
	if err := writeManifest(stage, man); err != nil {
		return "", 0, err
	}
	members := []string{}
	for _, f := range man.Files {
		top := strings.SplitN(f.Name, "/", 2)[0]
		if !contains(members, top) {
			members = append(members, top)
		}
	}
	log.Printf("writing %s (%s)", name, run.Compress)
	size, err := writeArchive(ctx, stage, members, path, run.Compress)
	if err != nil {
		return "", 0, err
	}
	if m.cl != nil && (notes != "" || run.Protect) {
		var np *string
		if notes != "" {
			np = &notes
		}
		var pp *bool
		if run.Protect {
			t := true
			pp = &t
		}
		if _, err := m.cl.SetVolumeAttrs(ctx, volid, np, pp); err != nil {
			log.Printf("WARNING: notes/protection of %s: %v", volid, err)
		}
	}
	return volid, size, nil
}

// backupVM copies the disks (live with a libvirt backup job, offline with
// qemu-img), the EFI vars and the TPM state into stage.
func (m *Module) backupVM(ctx context.Context, g guestRef, stage, mode string, man *api.BackupManifest, log tasks.Logger) error {
	if m.vmd == nil || m.VM == nil {
		return api.Unavailable("VM driver not available")
	}
	cfg, err := m.vmd.Config(ctx, g.VMID)
	if err != nil {
		return err
	}
	if cfg.Template {
		log.Printf("VM %d is a template", g.VMID)
	}
	st, err := m.VM.Status(ctx, g.VMID)
	if err != nil {
		return err
	}
	if err := os.Mkdir(filepath.Join(stage, "disks"), 0o711); err != nil {
		return err
	}
	type disk struct{ slot, src, dst string }
	var disks []disk
	slots := make([]string, 0, len(cfg.Disks))
	for s := range cfg.Disks {
		slots = append(slots, s)
	}
	sort.Strings(slots)
	for _, slot := range slots {
		d := cfg.Disks[slot]
		if d.Media == "cdrom" || d.Volume == "" || d.Volume == "none" || strings.HasPrefix(slot, "unused") {
			continue
		}
		if d.Backup != nil && !*d.Backup {
			log.Printf("%s: excluded from backup (backup=0)", slot)
			continue
		}
		src, _, err := m.Storage.Path(ctx, d.Volume)
		if err != nil {
			return fmt.Errorf("%s: %w", slot, err)
		}
		disks = append(disks, disk{slot, src, filepath.Join(stage, "disks", slot+".qcow2")})
		man.Files = append(man.Files, api.BackupFile{Slot: slot, Name: "disks/" + slot + ".qcow2", Format: "qcow2", Size: d.SizeB, Volume: d.Volume})
	}
	running := st.Status == api.StatusRunning || st.Status == api.StatusPaused
	restart := false
	if running && mode == "stop" {
		log.Printf("stop mode: shutting down VM %d", g.VMID)
		if err := m.VM.Shutdown(ctx, g.VMID, 3*time.Minute, false); err != nil {
			return fmt.Errorf("shutdown: %w", err)
		}
		running, restart = false, true
	}
	defer func() {
		if restart {
			log.Printf("starting VM %d again", g.VMID)
			if err := m.VM.Start(context.WithoutCancel(ctx), g.VMID); err != nil {
				log.Printf("ERROR: restart of VM %d failed: %v", g.VMID, err)
			}
		}
	}()
	if running && len(disks) > 0 {
		targets := map[string]string{}
		for _, d := range disks {
			targets[d.slot] = d.dst
		}
		var after func()
		switch {
		case mode == "suspend" && st.Status == api.StatusRunning:
			log.Printf("suspend mode: pausing VM %d for the duration of the backup", g.VMID)
			if err := m.VM.Suspend(ctx, g.VMID); err != nil {
				return fmt.Errorf("suspend: %w", err)
			}
			defer func() {
				if err := m.VM.Resume(context.WithoutCancel(ctx), g.VMID); err != nil {
					log.Printf("ERROR: resume of VM %d failed: %v", g.VMID, err)
				} else {
					log.Printf("VM %d resumed", g.VMID)
				}
			}()
		case cfg.Agent.Enabled && st.Status == api.StatusRunning:
			if err := m.VM.FSFreeze(ctx, g.VMID); err != nil {
				log.Printf("guest agent fs-freeze failed (%v); backup is crash-consistent", err)
			} else {
				log.Printf("guest file systems frozen (guest agent)")
				var once sync.Once
				after = func() {
					once.Do(func() {
						if err := m.VM.FSThaw(context.WithoutCancel(ctx), g.VMID); err != nil {
							log.Printf("ERROR: fs-thaw failed: %v", err)
						} else {
							log.Printf("guest file systems thawed")
						}
					})
				}
				defer after()
			}
		default:
			log.Printf("no guest agent: the backup is crash-consistent")
		}
		if err := m.vmd.BackupPush(ctx, g.VMID, targets, after, log); err != nil {
			return err
		}
	} else {
		for _, d := range disks {
			log.Printf("%s: copying %s (VM not running)", d.slot, d.src)
			if err := qemuImg(ctx, "convert", "-O", "qcow2", d.src, d.dst); err != nil {
				return fmt.Errorf("%s: %w", d.slot, err)
			}
		}
	}
	for i, f := range man.Files {
		p := filepath.Join(stage, f.Name)
		size, err := virtualSize(ctx, p)
		if err != nil {
			return fmt.Errorf("%s: backup image missing or unreadable: %w", f.Slot, err)
		}
		man.Files[i].Size = size
	}
	if cfg.EFIDisk != nil && cfg.EFIDisk.Volume != "" {
		src, _, err := m.Storage.Path(ctx, cfg.EFIDisk.Volume)
		if err != nil {
			return fmt.Errorf("efidisk: %w", err)
		}
		n, err := copyFile(src, filepath.Join(stage, "disks", "efidisk.raw"))
		if err != nil {
			return fmt.Errorf("efidisk: %w", err)
		}
		man.Files = append(man.Files, api.BackupFile{Slot: "efidisk", Name: "disks/efidisk.raw", Format: "raw", Size: n, Volume: cfg.EFIDisk.Volume})
	}
	if dir := m.vmd.TPMStateDir(cfg); dir != "" {
		if _, err := os.Stat(dir); err == nil {
			if err := runCmd(ctx, "tar", "-C", dir, "-cf", filepath.Join(stage, "tpm.tar"), "--numeric-owner", "."); err != nil {
				return fmt.Errorf("tpm state: %w", err)
			}
			man.Files = append(man.Files, api.BackupFile{Slot: "tpm", Name: "tpm.tar", Format: "tar"})
			log.Printf("TPM state included")
		} else {
			log.Printf("WARNING: TPM state %s not found; not included", dir)
		}
	}
	saved := *cfg
	saved.Lock, saved.Digest = "", ""
	man.VM = &saved
	return nil
}

// backupCT archives the container volumes into stage/volumes.
func (m *Module) backupCT(ctx context.Context, g guestRef, stage, mode string, man *api.BackupManifest, log tasks.Logger) error {
	if m.ctd == nil || m.CT == nil {
		return api.Unavailable("container driver not available")
	}
	cfg, err := m.ctd.Config(ctx, g.VMID)
	if err != nil {
		return err
	}
	st, err := m.CT.Status(ctx, g.VMID)
	if err != nil {
		return err
	}
	dir := filepath.Join(stage, "volumes")
	if err := os.Mkdir(dir, 0o700); err != nil {
		return err
	}
	running := st.Status == api.StatusRunning
	restart := false
	unfreeze := func() {}
	switch {
	case running && mode == "stop":
		log.Printf("stop mode: shutting down CT %d", g.VMID)
		if err := m.CT.Shutdown(ctx, g.VMID, 2*time.Minute, false); err != nil {
			return fmt.Errorf("shutdown: %w", err)
		}
		restart = true
	case running:
		if mode == "snapshot" {
			log.Printf("snapshot mode: CT %d is frozen while its volumes are archived (storage snapshots are not used)", g.VMID)
		} else {
			log.Printf("suspend mode: freezing CT %d", g.VMID)
		}
		if err := m.CT.Freeze(ctx, g.VMID); err != nil {
			return fmt.Errorf("freeze: %w", err)
		}
		var once sync.Once
		unfreeze = func() {
			once.Do(func() {
				if err := m.CT.Unfreeze(context.WithoutCancel(ctx), g.VMID); err != nil {
					log.Printf("ERROR: unfreeze of CT %d failed: %v", g.VMID, err)
				} else {
					log.Printf("CT %d thawed", g.VMID)
				}
			})
		}
		defer unfreeze()
	}
	defer func() {
		if restart {
			log.Printf("starting CT %d again", g.VMID)
			if err := m.CT.Start(context.WithoutCancel(ctx), g.VMID); err != nil {
				log.Printf("ERROR: restart of CT %d failed: %v", g.VMID, err)
			}
		}
	}()
	start := time.Now()
	tars, err := m.ctd.ArchiveVolumes(ctx, g.VMID, dir, log)
	unfreeze()
	if err != nil {
		return err
	}
	if running && mode != "stop" {
		log.Printf("CT %d was frozen for %s", g.VMID, time.Since(start).Round(100*time.Millisecond))
	}
	for _, t := range tars {
		man.Files = append(man.Files, api.BackupFile{Slot: t.Slot, Name: "volumes/" + t.Slot + ".tar", Format: "tar", Size: t.Size, Volume: t.Volume})
	}
	saved := cfg
	saved.Lock, saved.Digest = "", ""
	man.CT = &saved
	return nil
}

func qemuImg(ctx context.Context, args ...string) error {
	return runCmd(ctx, "qemu-img", args...)
}

func runCmd(ctx context.Context, name string, args ...string) error {
	out, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s: %v: %s", name, err, strings.TrimSpace(string(out)))
	}
	return nil
}

func virtualSize(ctx context.Context, path string) (int64, error) {
	out, err := exec.CommandContext(ctx, "qemu-img", "info", "-U", "--output=json", path).Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return 0, fmt.Errorf("qemu-img info: %s", strings.TrimSpace(string(ee.Stderr)))
		}
		return 0, err
	}
	var info struct {
		VirtualSize int64 `json:"virtual-size"`
	}
	if err := json.Unmarshal(out, &info); err != nil {
		return 0, err
	}
	return info.VirtualSize, nil
}

func copyFile(src, dst string) (int64, error) {
	in, err := os.Open(src)
	if err != nil {
		return 0, err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return 0, err
	}
	n, err := io.Copy(out, in)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	return n, err
}
