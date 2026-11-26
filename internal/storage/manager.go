// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package storage

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/events"
	"archmox.dev/archmox/internal/store"
)

// LocalManager implements Manager on top of the replicated store. It is
// constructed before the daemon's Init (consumers receive it in their
// constructors) and becomes usable once Bind has been called.
type LocalManager struct {
	mu     sync.Mutex
	store  store.Store
	node   string
	events events.Bus
	log    *slog.Logger
	// active maps storage id -> fingerprint of the config last activated.
	active map[string]string
}

var _ Manager = (*LocalManager)(nil)

// NewManager returns an unbound manager.
func NewManager() *LocalManager { return &LocalManager{active: map[string]string{}} }

// Bind wires the store, node name, event bus (may be nil) and logger.
func (m *LocalManager) Bind(st store.Store, node string, bus events.Bus, log *slog.Logger) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.store, m.node, m.events, m.log = st, node, bus, log
	if m.log == nil {
		m.log = slog.Default()
	}
}

func (m *LocalManager) st() (store.Store, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.store == nil {
		return nil, api.Unavailable("storage manager not initialised")
	}
	return m.store, nil
}

// Digest formats a store revision as the API digest.
func Digest(rev uint64) string { return strconv.FormatUint(rev, 16) }

func decodeStorage(e store.Entry) (*api.StorageConfig, error) {
	var c api.StorageConfig
	if err := json.Unmarshal(e.Value, &c); err != nil {
		return nil, fmt.Errorf("storage document %s: %w", e.Key, err)
	}
	c.Digest = Digest(e.Revision)
	return &c, nil
}

func (m *LocalManager) getEntry(ctx context.Context, id string) (*api.StorageConfig, uint64, error) {
	if !api.StorageIDRe.MatchString(id) {
		return nil, 0, api.BadRequest("invalid storage id %q", id)
	}
	st, err := m.st()
	if err != nil {
		return nil, 0, err
	}
	e, err := st.Get(ctx, store.KeyStorage(id))
	if err != nil {
		if api.IsCode(err, api.CodeNotFound) {
			return nil, 0, api.NotFound("storage %s not found", id)
		}
		return nil, 0, err
	}
	c, err := decodeStorage(e)
	return c, e.Revision, err
}

func (m *LocalManager) Get(ctx context.Context, id string) (*api.StorageConfig, error) {
	c, _, err := m.getEntry(ctx, id)
	return c, err
}

func (m *LocalManager) List(ctx context.Context) ([]api.StorageConfig, error) {
	st, err := m.st()
	if err != nil {
		return nil, err
	}
	ents, err := st.List(ctx, store.PrefixStorage)
	if err != nil {
		return nil, err
	}
	out := make([]api.StorageConfig, 0, len(ents))
	for _, e := range ents {
		if strings.Contains(strings.TrimPrefix(e.Key, store.PrefixStorage), "/") {
			continue
		}
		c, err := decodeStorage(e)
		if err != nil {
			m.log.Warn("skipping bad storage document", "key", e.Key, "err", err)
			continue
		}
		out = append(out, *c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// OnNode reports whether cfg is available on node.
func OnNode(cfg *api.StorageConfig, node string) bool {
	if len(cfg.Nodes) == 0 {
		return true
	}
	for _, n := range cfg.Nodes {
		if n == node {
			return true
		}
	}
	return false
}

// ValidateConfig checks id, type and the plugin's rules.
func ValidateConfig(cfg *api.StorageConfig) (Plugin, error) {
	if !api.StorageIDRe.MatchString(cfg.ID) {
		return nil, api.Validation(map[string]string{"storage": "invalid storage id"})
	}
	p, ok := PluginFor(cfg.Type)
	if !ok {
		return nil, api.Validation(map[string]string{"type": fmt.Sprintf("unsupported storage type %q on this node", cfg.Type)})
	}
	if len(cfg.Content) == 0 {
		return nil, api.Validation(map[string]string{"content": "at least one content type is required"})
	}
	seen := map[api.ContentType]bool{}
	for _, c := range cfg.Content {
		if seen[c] {
			return nil, api.Validation(map[string]string{"content": "duplicate content type " + string(c)})
		}
		seen[c] = true
	}
	for _, n := range cfg.Nodes {
		if !api.NodeNameRe.MatchString(n) {
			return nil, api.Validation(map[string]string{"nodes": "invalid node name " + n})
		}
	}
	return p, p.Validate(cfg)
}

// sameConfig compares two configs ignoring the digest.
func sameConfig(a, b api.StorageConfig) bool {
	a.Digest, b.Digest = "", ""
	return reflect.DeepEqual(a, b)
}

func (m *LocalManager) put(ctx context.Context, cfg api.StorageConfig, rev uint64) (uint64, error) {
	st, err := m.st()
	if err != nil {
		return 0, err
	}
	cfg.Digest = ""
	b, err := json.Marshal(cfg)
	if err != nil {
		return 0, err
	}
	nrev, err := st.Put(ctx, store.KeyStorage(cfg.ID), b, rev)
	if err == nil {
		m.forget(cfg.ID)
		m.publish(cfg.ID, nil)
	}
	return nrev, err
}

// Ensure creates cfg or replaces the stored definition if it differs.
func (m *LocalManager) Ensure(ctx context.Context, cfg api.StorageConfig) error {
	if _, err := ValidateConfig(&cfg); err != nil {
		return err
	}
	cur, rev, err := m.getEntry(ctx, cfg.ID)
	switch {
	case api.IsCode(err, api.CodeNotFound):
		_, err = m.put(ctx, cfg, store.MustNotExist)
		return err
	case err != nil:
		return err
	case sameConfig(*cur, cfg):
		return nil
	case cur.Type != cfg.Type:
		return api.Conflict("storage %s exists with type %s", cfg.ID, cur.Type)
	}
	_, err = m.put(ctx, cfg, rev)
	return err
}

// Delete removes a definition (never data). Refused while guests use it.
func (m *LocalManager) Delete(ctx context.Context, id, digest string) error {
	cfg, rev, err := m.getEntry(ctx, id)
	if err != nil {
		return err
	}
	if digest != "" && digest != cfg.Digest {
		return api.Conflict("storage %s was modified (digest mismatch)", id)
	}
	users, err := m.References(ctx, id+":", true)
	if err != nil {
		return err
	}
	if len(users) > 0 {
		return api.Conflict("storage %s is used by guests %s", id, strings.Join(users, ", "))
	}
	st, err := m.st()
	if err != nil {
		return err
	}
	if err := st.Delete(ctx, store.KeyStorage(id), rev); err != nil {
		return err
	}
	if p, ok := PluginFor(cfg.Type); ok && OnNode(cfg, m.node) {
		if err := p.Deactivate(ctx, cfg); err != nil {
			m.log.Warn("deactivating removed storage", "storage", id, "err", err)
		}
	}
	m.forget(id)
	m.publish(id, nil)
	return nil
}

func (m *LocalManager) forget(id string) {
	m.mu.Lock()
	delete(m.active, id)
	m.mu.Unlock()
}

func (m *LocalManager) publish(id string, data any) {
	m.mu.Lock()
	bus, node := m.events, m.node
	m.mu.Unlock()
	if bus == nil {
		return
	}
	var raw json.RawMessage
	if data != nil {
		raw, _ = json.Marshal(data)
	}
	bus.Publish(api.Event{Type: "storage.status", Node: node, ID: "storage/" + node + "/" + id, Data: raw})
}

// Activate prepares a storage on this node once per config version.
func (m *LocalManager) Activate(ctx context.Context, cfg *api.StorageConfig) (Plugin, error) {
	p, ok := PluginFor(cfg.Type)
	if !ok {
		return nil, api.Unavailable("storage type %s is not available on this node", cfg.Type)
	}
	c := *cfg
	c.Digest = ""
	b, _ := json.Marshal(c)
	fp := string(b)
	m.mu.Lock()
	done := m.active[cfg.ID] == fp
	m.mu.Unlock()
	if done {
		return p, nil
	}
	if err := p.Activate(ctx, cfg); err != nil {
		return nil, fmt.Errorf("activate storage %s: %w", cfg.ID, err)
	}
	m.mu.Lock()
	m.active[cfg.ID] = fp
	m.mu.Unlock()
	return p, nil
}

// resolve loads an enabled storage available on this node and activates it.
func (m *LocalManager) resolve(ctx context.Context, id string) (*api.StorageConfig, Plugin, error) {
	cfg, err := m.Get(ctx, id)
	if err != nil {
		return nil, nil, err
	}
	if cfg.Disabled {
		return nil, nil, api.BadRequest("storage %s is disabled", id)
	}
	if !OnNode(cfg, m.node) {
		return nil, nil, api.BadRequest("storage %s is not available on node %s", id, m.node)
	}
	p, err := m.Activate(ctx, cfg)
	return cfg, p, err
}

func (m *LocalManager) resolveVol(ctx context.Context, volid string) (*api.StorageConfig, Plugin, string, error) {
	v, err := api.ParseVolID(volid)
	if err != nil {
		return nil, nil, "", err
	}
	if v.Storage == api.PathStorage {
		return nil, nil, "", api.NotSupported("operation not supported on path volumes (%s)", volid)
	}
	cfg, p, err := m.resolve(ctx, v.Storage)
	return cfg, p, v.Name, err
}

func (m *LocalManager) Path(ctx context.Context, volid string) (string, string, error) {
	v, err := api.ParseVolID(volid)
	if err != nil {
		return "", "", err
	}
	if v.Storage == api.PathStorage {
		p := filepath.Clean(v.Name)
		f := formatFromExt(fileExt(p))
		if f == "" {
			f = "raw"
		}
		return p, f, nil
	}
	cfg, p, err := m.resolve(ctx, v.Storage)
	if err != nil {
		return "", "", err
	}
	return p.Path(ctx, cfg, v.Name)
}

func (m *LocalManager) Alloc(ctx context.Context, storage string, vmid api.VMID, name string, size int64, format string) (string, error) {
	cfg, p, err := m.resolve(ctx, storage)
	if err != nil {
		return "", err
	}
	ct := api.ContentImages
	if format == "subvol" || strings.HasPrefix(name, "subvol-") {
		ct = api.ContentRootdir
	}
	if !hasContent(cfg, ct) {
		return "", api.BadRequest("storage %s does not allow content %s", storage, ct)
	}
	vn, err := p.Alloc(ctx, cfg, vmid, name, size, format)
	if err != nil {
		return "", err
	}
	m.publish(storage, nil)
	return storage + ":" + vn, nil
}

func (m *LocalManager) Free(ctx context.Context, volid string) error {
	cfg, p, vn, err := m.resolveVol(ctx, volid)
	if err != nil {
		return err
	}
	if err := p.Free(ctx, cfg, vn); err != nil {
		return err
	}
	m.publish(cfg.ID, nil)
	return nil
}

func (m *LocalManager) Resize(ctx context.Context, volid string, size int64) error {
	cfg, p, vn, err := m.resolveVol(ctx, volid)
	if err != nil {
		return err
	}
	return p.Resize(ctx, cfg, vn, size)
}

// Info returns the listing entry of a volume.
func (m *LocalManager) Info(ctx context.Context, volid string) (api.Volume, error) {
	v, err := api.ParseVolID(volid)
	if err != nil {
		return api.Volume{}, err
	}
	if v.Storage == api.PathStorage {
		fi, err := os.Stat(v.Name)
		if err != nil {
			return api.Volume{}, api.NotFound("%s: %v", volid, err)
		}
		f := formatFromExt(fileExt(v.Name))
		vol := api.Volume{VolID: volid, Content: api.ContentImages, Format: f, Size: fi.Size()}
		if f == "qcow2" || f == "vmdk" {
			if qi, err := imgInfo(ctx, v.Name, f); err == nil {
				vol.Size, vol.Used = qi.VirtualSize, qi.ActualSize
			}
		}
		return vol, nil
	}
	cfg, p, err := m.resolve(ctx, v.Storage)
	if err != nil {
		return api.Volume{}, err
	}
	return p.Info(ctx, cfg, v.Name)
}

func (m *LocalManager) Size(ctx context.Context, volid string) (int64, error) {
	v, err := m.Info(ctx, volid)
	return v.Size, err
}

func (m *LocalManager) Snapshot(ctx context.Context, volid, snap string) error {
	cfg, p, vn, err := m.resolveVol(ctx, volid)
	if err != nil {
		return err
	}
	return p.Snapshot(ctx, cfg, vn, snap)
}

func (m *LocalManager) SnapshotRollback(ctx context.Context, volid, snap string) error {
	cfg, p, vn, err := m.resolveVol(ctx, volid)
	if err != nil {
		return err
	}
	return p.SnapshotRollback(ctx, cfg, vn, snap)
}

func (m *LocalManager) SnapshotDelete(ctx context.Context, volid, snap string) error {
	cfg, p, vn, err := m.resolveVol(ctx, volid)
	if err != nil {
		return err
	}
	return p.SnapshotDelete(ctx, cfg, vn, snap)
}

func (m *LocalManager) Features(ctx context.Context, volid string) (Features, error) {
	v, err := api.ParseVolID(volid)
	if err != nil {
		return Features{}, err
	}
	if v.Storage == api.PathStorage {
		return Features{Formats: []string{formatFromExt(fileExt(v.Name))}}, nil
	}
	cfg, err := m.Get(ctx, v.Storage)
	if err != nil {
		return Features{}, err
	}
	p, ok := PluginFor(cfg.Type)
	if !ok {
		return Features{}, api.Unavailable("storage type %s is not available on this node", cfg.Type)
	}
	return p.Features(cfg, v.Name), nil
}

// Clone clones within a storage (plugin-native) or copies to another
// storage (full clones only).
func (m *LocalManager) Clone(ctx context.Context, volid string, newVMID api.VMID, linked bool, target string) (string, error) {
	cfg, p, vn, err := m.resolveVol(ctx, volid)
	if err != nil {
		return "", err
	}
	if target == "" || target == cfg.ID {
		nv, err := p.Clone(ctx, cfg, vn, newVMID, linked)
		if err != nil {
			return "", err
		}
		m.publish(cfg.ID, nil)
		return cfg.ID + ":" + nv, nil
	}
	if linked {
		return "", api.NotSupported("linked clones must stay on the source storage")
	}
	info, err := p.Info(ctx, cfg, vn)
	if err != nil {
		return "", err
	}
	src, sfmt, err := p.Path(ctx, cfg, vn)
	if err != nil {
		return "", err
	}
	tcfg, tp, err := m.resolve(ctx, target)
	if err != nil {
		return "", err
	}
	if sfmt == "subvol" || info.Content == api.ContentRootdir {
		if tcfg.Type == api.StorageLVMThin || cfg.Type == api.StorageLVMThin {
			return "", api.NotSupported("copying container volumes between %s and %s storage", cfg.Type, tcfg.Type)
		}
		nvid, err := m.Alloc(ctx, target, newVMID, "", 0, "subvol")
		if err != nil {
			return "", err
		}
		dst, _, err := m.Path(ctx, nvid)
		if err == nil {
			_, err = run(ctx, "cp", "-a", "--reflink=auto", "-T", src, dst)
		}
		if err != nil {
			_ = m.Free(ctx, nvid)
			return "", err
		}
		return nvid, nil
	}
	dfmt := sfmt
	if !tp.Features(tcfg, "").formatOK(dfmt) {
		dfmt = ""
	}
	nvid, err := m.Alloc(ctx, target, newVMID, "", info.Size, dfmt)
	if err != nil {
		return "", err
	}
	dst, dfmt, err := m.Path(ctx, nvid)
	if err == nil {
		_, err = run(ctx, "qemu-img", "convert", "-q", "-n", "-f", sfmt, "-O", dfmt, src, dst)
	}
	if err != nil {
		_ = m.Free(ctx, nvid)
		return "", err
	}
	return nvid, nil
}

func (f Features) formatOK(format string) bool {
	for _, x := range f.Formats {
		if x == format {
			return true
		}
	}
	return false
}

// FindByPath maps a host path to a volid of a storage on this node. The
// storage with the longest matching base path wins.
func (m *LocalManager) FindByPath(ctx context.Context, path string) (string, bool, error) {
	if !filepath.IsAbs(path) {
		return "", false, api.BadRequest("path must be absolute: %q", path)
	}
	path = filepath.Clean(path)
	list, err := m.List(ctx)
	if err != nil {
		return "", false, err
	}
	best, bestLen := "", -1
	for i := range list {
		cfg := &list[i]
		if cfg.Disabled || !OnNode(cfg, m.node) {
			continue
		}
		vn, n := volnameForPath(cfg, path)
		if vn != "" && n > bestLen {
			best, bestLen = cfg.ID+":"+vn, n
		}
	}
	return best, best != "", nil
}

// volnameForPath returns the volname of path on cfg and the length of the
// matched base ("" if path is not a volume of cfg).
func volnameForPath(cfg *api.StorageConfig, path string) (string, int) {
	switch cfg.Type {
	case api.StorageLVMThin:
		for _, pre := range []string{"/dev/" + cfg.VGName + "/", "/dev/mapper/" + strings.ReplaceAll(cfg.VGName, "-", "--") + "-"} {
			if rest, ok := strings.CutPrefix(path, pre); ok {
				if strings.HasPrefix(pre, "/dev/mapper/") {
					rest = strings.ReplaceAll(rest, "--", "-")
				}
				if blockNameRe.MatchString(rest) {
					return rest, len(pre)
				}
			}
		}
		return "", 0
	case api.StorageDir, api.StorageNFS, api.StorageBtrfs:
	default:
		return "", 0
	}
	base := basePath(cfg)
	rel, err := filepath.Rel(base, path)
	if err != nil || rel == "." || strings.HasPrefix(rel, "..") {
		return "", 0
	}
	var vn string
	parts := strings.Split(rel, "/")
	switch {
	case len(parts) == 1:
		vn = rel
	case parts[0] == imagesDir && len(parts) == 3:
		vn = parts[1] + "/" + parts[2]
	case parts[0] == imagesDir && len(parts) == 4 && cfg.Type == api.StorageBtrfs && parts[3] == "disk.raw":
		vn = parts[1] + "/" + parts[2] + ".raw"
	default:
		for _, d := range contentDirs {
			if dir, ok := strings.CutPrefix(rel, d.dir+"/"); ok && !strings.Contains(dir, "/") {
				vn = d.prefix + "/" + dir
			}
		}
	}
	if vn == "" {
		return "", 0
	}
	v, err := parseFileVolname(vn)
	if err != nil || (v.TopLvl && cfg.Type != api.StorageDir) {
		return "", 0
	}
	return vn, len(base)
}

// References returns the guests ("qemu/100", "lxc/101") whose stored
// documents (config, pending, snapshots) mention a volid equal to volid
// (or starting with it when prefix is set).
func (m *LocalManager) References(ctx context.Context, volid string, prefix bool) ([]string, error) {
	st, err := m.st()
	if err != nil {
		return nil, err
	}
	ents, err := st.List(ctx, store.PrefixGuests)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var out []string
	for _, e := range ents {
		var doc any
		if json.Unmarshal(e.Value, &doc) != nil {
			continue
		}
		if !mentions(doc, volid, prefix) {
			continue
		}
		parts := strings.Split(strings.TrimPrefix(e.Key, store.PrefixGuests), "/")
		if len(parts) >= 2 {
			g := parts[0] + "/" + parts[1]
			if !seen[g] {
				seen[g] = true
				out = append(out, g)
			}
		}
	}
	sort.Strings(out)
	return out, nil
}

func mentions(v any, volid string, prefix bool) bool {
	switch x := v.(type) {
	case string:
		if prefix {
			return strings.HasPrefix(x, volid)
		}
		return x == volid
	case []any:
		for _, e := range x {
			if mentions(e, volid, prefix) {
				return true
			}
		}
	case map[string]any:
		for _, e := range x {
			if mentions(e, volid, prefix) {
				return true
			}
		}
	}
	return false
}

// Status returns the status of one storage (never fails on plugin errors;
// they are reported in Error).
func (m *LocalManager) Status(ctx context.Context, cfg *api.StorageConfig) api.StorageStatus {
	base := api.StorageStatus{Storage: cfg.ID, Type: cfg.Type, Content: cfg.Content, Shared: cfg.Shared, Enabled: !cfg.Disabled}
	if cfg.Disabled {
		return base
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	p, err := m.Activate(ctx, cfg)
	if err != nil {
		base.Error = err.Error()
		return base
	}
	type res struct {
		st  api.StorageStatus
		err error
	}
	ch := make(chan res, 1)
	go func() { // statfs on a dead NFS server can hang; don't block the caller
		st, err := p.Status(ctx, cfg)
		ch <- res{st, err}
	}()
	select {
	case r := <-ch:
		if r.err != nil {
			base.Error = r.err.Error()
			return base
		}
		return r.st
	case <-ctx.Done():
		base.Error = "status timed out"
		return base
	}
}

// NodeStatus returns the status of every storage available on this node.
func (m *LocalManager) NodeStatus(ctx context.Context) ([]api.StorageStatus, error) {
	list, err := m.List(ctx)
	if err != nil {
		return nil, err
	}
	out := []api.StorageStatus{}
	for i := range list {
		if OnNode(&list[i], m.node) {
			out = append(out, m.Status(ctx, &list[i]))
		}
	}
	return out, nil
}

// ActivateAll activates every enabled storage of this node (daemon start:
// recreates NFS mount units). Errors are logged.
func (m *LocalManager) ActivateAll(ctx context.Context) {
	list, err := m.List(ctx)
	if err != nil {
		m.log.Warn("storage activation: list", "err", err)
		return
	}
	for i := range list {
		c := &list[i]
		if c.Disabled || !OnNode(c, m.node) {
			continue
		}
		actx, cancel := context.WithTimeout(ctx, 60*time.Second)
		if _, err := m.Activate(actx, c); err != nil {
			m.log.Warn("storage activation failed", "storage", c.ID, "err", err)
		}
		cancel()
	}
}

// DefaultContent is the content list of the seeded "local" storage and of
// dir storages created on a new disk: everything a dir storage can hold.
func DefaultContent() []api.ContentType {
	return []api.ContentType{api.ContentImages, api.ContentRootdir, api.ContentISO, api.ContentVZTmpl, api.ContentBackup, api.ContentSnippets, api.ContentImport}
}

// legacyDefaultContent is DefaultContent before "import" was added.
var legacyDefaultContent = []api.ContentType{api.ContentImages, api.ContentRootdir, api.ContentISO, api.ContentVZTmpl, api.ContentBackup, api.ContentSnippets}

// SeedDefaults creates the default "local" dir storage when no storage is
// defined yet (first start). On later starts it migrates a "local" storage
// that still has exactly the old default content list (see
// migrateLocalContent).
func (m *LocalManager) SeedDefaults(ctx context.Context, localPath string) error {
	list, err := m.List(ctx)
	if err != nil {
		return err
	}
	if len(list) > 0 {
		return m.migrateLocalContent(ctx)
	}
	cfg := api.StorageConfig{
		ID: "local", Type: api.StorageDir, Path: localPath,
		Content: DefaultContent(),
	}
	_, err = m.put(ctx, cfg, store.MustNotExist)
	if api.IsCode(err, api.CodeConflict) {
		return nil
	}
	if err == nil {
		m.log.Info("created default storage", "storage", "local", "path", localPath)
	}
	return err
}

// migrateLocalContent appends "import" to the "local" storage when its
// content list is exactly the old default (seeded before "import" existed).
// A list the admin changed, or a storage owned by an apply owner (config,
// ansible: their declaration wins), is left alone; running it again is a
// no-op.
func (m *LocalManager) migrateLocalContent(ctx context.Context) error {
	cur, rev, err := m.getEntry(ctx, "local")
	if api.IsCode(err, api.CodeNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if cur.ManagedBy != "" || !slices.Equal(cur.Content, legacyDefaultContent) {
		return nil
	}
	next := *cur
	next.Content = DefaultContent()
	if _, err := m.put(ctx, next, rev); err != nil {
		if api.IsCode(err, api.CodeConflict) {
			return nil // changed concurrently: leave it to the admin
		}
		return err
	}
	m.log.Info("added content type to default storage", "storage", "local", "content", api.ContentImport)
	return nil
}
