// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package ct

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/auth"
	"archmox.dev/archmox/internal/server"
	"archmox.dev/archmox/internal/store"
	"archmox.dev/archmox/internal/tasks"
)

// createRequest is the body of POST /nodes/{node}/lxc. The template is
// api.CTConfig.OSTemplate (create only, never stored).
type createRequest struct {
	api.CTConfig
	Password string `json:"password,omitempty"`
	SSHKeys  string `json:"ssh_public_keys,omitempty"`
	Start    bool   `json:"start,omitempty"`
}

var hostnameRe = regexp.MustCompile(`^[a-zA-Z0-9]([a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?(\.[a-zA-Z0-9]([a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?)*$`)

// decodeStrict decodes a JSON object into v (unknown fields rejected) and
// returns the set of top-level keys present.
func decodeStrict(data []byte, v any) (map[string]json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return nil, api.BadRequest("invalid JSON body: %v", err)
	}
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(data, &keys); err != nil {
		return nil, api.BadRequest("invalid JSON body: %v", err)
	}
	return keys, nil
}

func readBody(r *server.Request) ([]byte, error) {
	var raw json.RawMessage
	if err := r.Decode(&raw); err != nil {
		return nil, err
	}
	return raw, nil
}

// randomMAC returns a locally administered unicast MAC.
func randomMAC() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	b[0] = (b[0] | 0x02) & 0xfe
	return fmt.Sprintf("%02x:%02x:%02x:%02x:%02x:%02x", b[0], b[1], b[2], b[3], b[4], b[5])
}

var macRe = regexp.MustCompile(`^([0-9a-fA-F]{2}:){5}[0-9a-fA-F]{2}$`)

var ifNameRe = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_.-]{0,14}$`)

// normalize fills defaults and validates a config (create and update).
// It does not touch volumes.
func normalize(c *api.CTConfig) error {
	f := map[string]string{}
	if c.Hostname == "" {
		c.Hostname = fmt.Sprintf("CT%d", c.VMID)
	}
	if !hostnameRe.MatchString(c.Hostname) || len(c.Hostname) > 253 {
		f["hostname"] = "invalid hostname"
	}
	if c.Arch == "" {
		c.Arch = "amd64"
	}
	if c.Arch != "amd64" && c.Arch != "arm64" && c.Arch != "i386" {
		f["arch"] = "must be amd64, arm64 or i386"
	}
	if c.MemoryMiB < 0 || (c.MemoryMiB > 0 && c.MemoryMiB < 16) {
		f["memory"] = "must be >= 16 MiB"
	}
	if c.SwapMiB < 0 {
		f["swap"] = "must be >= 0"
	}
	if c.Cores < 0 || c.Cores > 8192 {
		f["cores"] = "must be 0..8192"
	}
	if c.CPULimit < 0 || c.CPULimit > 8192 {
		f["cpulimit"] = "must be 0..8192"
	}
	if c.CPUUnits < 0 || c.CPUUnits > 10000 {
		f["cpuunits"] = "must be 0..10000 (cgroup2 cpu.weight)"
	}
	for slot, n := range c.Nets {
		if !strings.HasPrefix(slot, "net") || slotIndex(slot) < 0 || slotIndex(slot) > 31 {
			f["nets."+slot] = "slot must be net0..net31"
			continue
		}
		if n.Network == "" {
			f["nets."+slot+".network"] = "required"
		}
		if n.Name == "" {
			n.Name = fmt.Sprintf("eth%d", slotIndex(slot))
		}
		if !ifNameRe.MatchString(n.Name) {
			f["nets."+slot+".name"] = "invalid interface name"
		}
		if n.MAC == "" {
			n.MAC = randomMAC()
		} else if !macRe.MatchString(n.MAC) {
			f["nets."+slot+".hwaddr"] = "invalid MAC address"
		}
		n.MAC = strings.ToLower(n.MAC)
		if n.VLAN < 0 || n.VLAN > 4094 {
			f["nets."+slot+".tag"] = "must be 1..4094"
		}
		if err := validateNICIP(n); err != nil {
			f["nets."+slot] = err.Error()
		}
		c.Nets[slot] = n
	}
	names := map[string]string{}
	for slot, n := range c.Nets {
		if other, dup := names[n.Name]; dup {
			f["nets."+slot+".name"] = "duplicate interface name (also " + other + ")"
		}
		names[n.Name] = slot
	}
	for slot, mp := range c.MountPoints {
		if !strings.HasPrefix(slot, "mp") || slotIndex(slot) < 0 || slotIndex(slot) > 255 {
			f["mountpoints."+slot] = "slot must be mp0..mp255"
			continue
		}
		if mp.Volume == "" {
			f["mountpoints."+slot+".volume"] = "required"
		}
		if !strings.HasPrefix(mp.Path, "/") || mp.Path == "/" || strings.Contains(mp.Path, "..") {
			f["mountpoints."+slot+".mp"] = "must be an absolute path below /"
		}
	}
	if len(f) > 0 {
		return api.Validation(f)
	}
	return nil
}

// checkAreaPrivs checks the extra privileges a config needs: Network.Use
// for NIC networks, Datastore.AllocateSpace for new volumes, root for bind
// mounts and privileged containers.
// createAuth is who creates a container: the request's principal for
// POST /nodes/{node}/lxc, or the apply engine (whose permissions were
// checked at plan time through reconciler.Perms; root-only features are
// refused there).
type createAuth struct {
	isRoot bool
	check  func(path string, privs ...auth.Priv) error
	// owner, when set (apply), becomes the config's managed_by.
	owner string
}

func requestAuth(r *server.Request) createAuth {
	return createAuth{isRoot: r.Principal.IsRoot(), check: r.Check}
}

func (m *Module) checkAreaPrivs(a createAuth, c api.CTConfig, newVols map[string]string) error {
	for _, n := range c.Nets {
		if err := a.check("/network/"+m.node+"/"+n.Network, auth.NetworkUse); err != nil {
			return err
		}
	}
	for _, st := range newVols {
		if err := a.check("/storage/"+st, auth.DatastoreAllocateSpace); err != nil {
			return err
		}
	}
	for slot, mp := range c.MountPoints {
		if strings.HasPrefix(mp.Volume, "/") && !a.isRoot {
			return api.Forbidden("%s: bind mounts of host paths need root@pam", slot)
		}
	}
	return nil
}

// allocVMID reserves a VMID cluster-wide (cluster.Service) or, while the
// cluster service is not wired, in the local store index.
func (m *Module) allocVMID(ctx context.Context, want api.VMID, name string) (api.VMID, error) {
	if m.Cluster != nil {
		return m.Cluster.AllocVMID(ctx, want, api.GuestLXC, name, m.node)
	}
	try := func(id api.VMID) error {
		if _, err := m.deps.Store.Get(ctx, store.KeyVM(int(id))); err == nil {
			return api.Conflict("VMID %d is in use by a VM", id)
		}
		if _, err := m.deps.Store.Get(ctx, store.KeyCT(int(id))); err == nil {
			return api.Conflict("VMID %d is in use by a CT", id)
		}
		b, _ := json.Marshal(api.GuestIndexEntry{VMID: id, Type: api.GuestLXC, Node: m.node, Name: name})
		if _, err := m.deps.Store.Put(ctx, store.KeyVMIDIndex(int(id)), b, store.MustNotExist); err != nil {
			if api.IsCode(err, api.CodeConflict) {
				return api.Conflict("VMID %d is already reserved", id)
			}
			return err
		}
		return nil
	}
	if want != 0 {
		return want, try(want)
	}
	lo, hi := 100, 999999
	if m.deps.Config != nil && m.deps.Config.Node.VMIDRange[0] > 0 {
		lo, hi = m.deps.Config.Node.VMIDRange[0], m.deps.Config.Node.VMIDRange[1]
	}
	for id := lo; id <= hi; id++ {
		err := try(api.VMID(id))
		if err == nil {
			return api.VMID(id), nil
		}
		if !api.IsCode(err, api.CodeConflict) {
			return 0, err
		}
	}
	return 0, api.Conflict("no free VMID in %d..%d", lo, hi)
}

func (m *Module) releaseVMID(ctx context.Context, vmid api.VMID) {
	if m.Cluster != nil {
		_ = m.Cluster.ReleaseVMID(ctx, vmid)
		return
	}
	_ = m.deps.Store.Delete(ctx, store.KeyVMIDIndex(int(vmid)), store.AnyRevision)
}

func (m *Module) createCT(r *server.Request) (any, error) {
	if err := m.needStorage(); err != nil {
		return nil, err
	}
	data, err := readBody(r)
	if err != nil {
		return nil, err
	}
	var req createRequest
	keys, err := decodeStrict(data, &req)
	if err != nil {
		return nil, err
	}
	pc, err := m.prepareCreate(r.Context(), req, keys, requestAuth(r))
	if err != nil {
		return nil, err
	}
	upid, err := m.deps.Tasks.Start(r.Context(), tasks.Spec{Type: "vzcreate", User: r.Principal.ID(), VMID: pc.spec.VMID},
		func(ctx context.Context, log tasks.Logger) error { return m.finishCreate(ctx, pc, log) })
	if err != nil {
		m.abortCreate(r.Context(), pc.spec.VMID, nil, nopLog{})
		return nil, err
	}
	return api.TaskRef{UPID: upid}, nil
}

// preparedCreate is a validated create whose VMID is reserved and whose
// config is stored with lock "create"; finishCreate does the work.
type preparedCreate struct {
	spec     api.CTConfig
	tmplPath string
	newVols  map[string]string
	opts     setupOptions
	password string
	start    bool
}

// finishCreate is the vzcreate worker body.
func (m *Module) finishCreate(ctx context.Context, pc *preparedCreate, log tasks.Logger) error {
	if pc.password != "" {
		h, err := m.hashPassword(ctx, pc.password)
		if err != nil {
			m.abortCreate(context.WithoutCancel(ctx), pc.spec.VMID, nil, log)
			return err
		}
		pc.opts.PasswordHash = h
	}
	return m.runCreate(ctx, pc.spec, pc.tmplPath, pc.newVols, pc.opts, pc.start, log)
}

// prepareCreate validates req (keys: the top-level JSON keys present),
// checks the area privileges with a, reserves the VMID and stores the
// config with lock "create".
func (m *Module) prepareCreate(ctx context.Context, req createRequest, keys map[string]json.RawMessage, a createAuth) (*preparedCreate, error) {
	c := req.CTConfig
	c.OSTemplate = ""
	if _, set := keys["unprivileged"]; !set {
		c.Unprivileged = true // unprivileged by default
	}
	if !c.Unprivileged && !a.isRoot {
		return nil, api.Forbidden("privileged containers need root@pam")
	}
	// managed_by may be set by the client, as for VMs: the Ansible modules
	// create guests with managed_by=ansible so apply/prune treats them as
	// theirs. Refusing it made archmox_ct unable to create (found live).
	if c.Lock != "" || c.Digest != "" {
		return nil, api.BadRequest("lock and digest can't be set on create")
	}
	if a.owner != "" {
		c.ManagedBy = a.owner
	}
	if c.VMID != 0 && (c.VMID < api.MinVMID || c.VMID > api.MaxVMID) {
		return nil, api.Validation(map[string]string{"vmid": "out of range"})
	}
	if req.OSTemplate == "" {
		return nil, api.Validation(map[string]string{"ostemplate": "required to create a container"})
	}
	if c.MemoryMiB == 0 {
		c.MemoryMiB = 512
	}
	if _, set := keys["swap"]; !set {
		c.SwapMiB = 512
	}
	if c.Cores == 0 {
		c.Cores = 1
	}
	if c.Nets == nil {
		c.Nets = map[string]api.CTNICConfig{}
	}
	if c.Template {
		return nil, api.BadRequest("create the container first, then convert it with POST .../template")
	}
	// Volumes: rootfs and storage-backed mount points must be "<storage>:<GiB>".
	newVols := map[string]string{}
	st, size, ok := parseNewVolume(c.RootFS.Volume)
	if !ok {
		return nil, api.Validation(map[string]string{"rootfs.volume": `must be "<storage>:<size in GiB>" (e.g. "local:8")`})
	}
	newVols["rootfs"] = st
	c.RootFS.SizeB = size
	c.RootFS.Path = "/"
	for slot, mp := range c.MountPoints {
		if strings.HasPrefix(mp.Volume, "/") {
			continue
		}
		st, size, ok := parseNewVolume(mp.Volume)
		if !ok {
			return nil, api.Validation(map[string]string{"mountpoints." + slot + ".volume": `must be "<storage>:<GiB>" or an absolute host path`})
		}
		newVols[slot] = st
		mp.SizeB = size
		c.MountPoints[slot] = mp
	}
	if err := normalize(&c); err != nil {
		return nil, err
	}
	if err := m.checkAreaPrivs(a, c, newVols); err != nil {
		return nil, err
	}
	tmplPath, _, err := m.Storage.Path(ctx, req.OSTemplate)
	if err != nil {
		return nil, fmt.Errorf("ostemplate: %w", err)
	}
	if vid, err := api.ParseVolID(req.OSTemplate); err == nil && vid.Storage != api.PathStorage {
		if err := a.check("/storage/"+vid.Storage, auth.DatastoreAudit); err != nil {
			return nil, err
		}
	}
	if _, err := os.Stat(tmplPath); err != nil {
		return nil, api.BadRequest("ostemplate %s: %v", req.OSTemplate, err)
	}
	for _, n := range c.Nets {
		if _, err := m.resolveBridge(ctx, n.Network); err != nil {
			return nil, err
		}
	}

	vmid, err := m.allocVMID(ctx, c.VMID, c.Hostname)
	if err != nil {
		return nil, err
	}
	c.VMID = vmid
	if keys["hostname"] == nil && strings.HasPrefix(c.Hostname, "CT0") {
		c.Hostname = fmt.Sprintf("CT%d", vmid)
	}
	c.Node = m.node
	c.Lock = api.LockCreate
	spec := c // volumes filled in by the worker
	c.RootFS.Volume = ""
	for slot, mp := range c.MountPoints {
		if !strings.HasPrefix(mp.Volume, "/") {
			mp.Volume = ""
			c.MountPoints[slot] = mp
		}
	}
	if _, err := m.saveCT(ctx, c, store.MustNotExist); err != nil {
		m.releaseVMID(ctx, vmid)
		if api.IsCode(err, api.CodeConflict) {
			return nil, api.Conflict("CT %d already exists", vmid)
		}
		return nil, err
	}
	return &preparedCreate{spec: spec, tmplPath: tmplPath, newVols: newVols,
		opts: setupOptions{SSHKeys: req.SSHKeys}, password: req.Password, start: req.Start}, nil
}

// runCreate is the vzcreate worker. On failure everything allocated is
// freed and the config and VMID reservation are removed.
func (m *Module) runCreate(ctx context.Context, spec api.CTConfig, tmplPath string, newVols map[string]string, opts setupOptions, startAfter bool, log tasks.Logger) (err error) {
	vmid := spec.VMID
	var allocated []string
	defer func() {
		if err != nil {
			m.abortCreate(context.WithoutCancel(ctx), vmid, allocated, log)
		}
	}()
	var im *idMap
	uid, gid := 0, 0
	if spec.Unprivileged {
		x, err := m.subids.Ensure()
		if err != nil {
			return fmt.Errorf("subuid/subgid: %w", err)
		}
		im = &x
		uid, gid = x.UIDBase, x.GIDBase
		log.Printf("unprivileged: uid/gid 0 maps to host %d/%d", uid, gid)
	}
	rootVol, root, err := m.allocVolume(ctx, vmid, newVols["rootfs"], spec.RootFS.SizeB, uid, gid, log)
	if err != nil {
		return fmt.Errorf("rootfs: %w", err)
	}
	allocated = append(allocated, rootVol)
	spec.RootFS.Volume = rootVol
	log.Printf("extracting %s", filepath.Base(tmplPath))
	err = m.withRootfs(ctx, root, func(dir string) error {
		if err := m.extractTemplate(ctx, tmplPath, dir, im); err != nil {
			return err
		}
		rfs, err := os.OpenRoot(dir)
		if err != nil {
			return err
		}
		defer rfs.Close()
		if spec.OSType == "" {
			spec.OSType = detectOSType(rfs.FS())
		}
		log.Printf("detected ostype %s", spec.OSType)
		return nil
	})
	if err != nil {
		return err
	}
	for _, slot := range sortedSlots(spec.MountPoints) {
		mp := spec.MountPoints[slot]
		if strings.HasPrefix(mp.Volume, "/") {
			continue
		}
		vol, _, err := m.allocVolume(ctx, vmid, newVols[slot], mp.SizeB, uid, gid, log)
		if err != nil {
			return fmt.Errorf("%s: %w", slot, err)
		}
		allocated = append(allocated, vol)
		mp.Volume = vol
		spec.MountPoints[slot] = mp
	}
	if _, err := m.updateCT(ctx, vmid, func(c *api.CTConfig) error {
		lock := c.Lock
		*c = spec
		c.Lock = lock
		return nil
	}); err != nil {
		return err
	}
	if err := m.prepare(ctx, spec, opts, log); err != nil {
		return err
	}
	if _, err := m.updateCT(ctx, vmid, func(c *api.CTConfig) error {
		if c.Lock == api.LockCreate {
			c.Lock = ""
		}
		return nil
	}); err != nil {
		return err
	}
	log.Printf("CT %d created", vmid)
	if startAfter {
		return m.doStart(ctx, vmid, log)
	}
	return nil
}

// abortCreate removes a half-created container.
func (m *Module) abortCreate(ctx context.Context, vmid api.VMID, vols []string, log tasks.Logger) {
	for _, v := range vols {
		if err := m.Storage.Free(ctx, v); err != nil {
			log.Printf("warning: free %s: %v", v, err)
		}
	}
	_ = os.RemoveAll(filepath.Join(m.lxc.Path, vmid.String()))
	_ = m.deps.Store.Delete(ctx, store.KeyCT(int(vmid)), store.AnyRevision)
	_ = m.deps.Store.Delete(ctx, store.KeyCTPending(int(vmid)), store.AnyRevision)
	m.releaseVMID(ctx, vmid)
	m.publish("guest.config", vmid, nil)
}

// prepare renders and writes the lxc config and runs the in-rootfs setup.
// It runs before every start and at the end of create/clone.
func (m *Module) prepare(ctx context.Context, c api.CTConfig, opts setupOptions, log tasks.Logger) error {
	text, in, err := m.renderFor(ctx, c)
	if err != nil {
		return err
	}
	if err := m.writeLXCConfig(c.VMID, text); err != nil {
		return err
	}
	uid, gid := rootOwner(in)
	if in.IDMap != nil {
		if err := m.grantTraverse(ctx, in, log); err != nil {
			return err
		}
	}
	return m.withRootfs(ctx, in.RootFS, func(dir string) error {
		rfs, err := os.OpenRoot(dir)
		if err != nil {
			return err
		}
		defer rfs.Close()
		ops, err := planSetup(rfs.FS(), c, opts)
		if err != nil {
			return err
		}
		if err := applyFileOps(dir, ops, uid, gid); err != nil {
			return err
		}
		if len(ops) > 0 {
			log.Printf("rootfs setup: %d files for %s", len(ops), c.OSType)
		}
		return nil
	})
}
