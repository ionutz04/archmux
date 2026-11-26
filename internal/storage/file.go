// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"archmox.dev/archmox/internal/api"
)

// filePlugin implements the file-based storage types: dir, nfs (dir on a
// systemd-managed mount) and btrfs (one subvolume per image). Non-image
// content (iso, vztmpl, backup, snippets, import) is handled identically.
type filePlugin struct {
	typ api.StorageType
}

func init() {
	RegisterPlugin(&filePlugin{typ: api.StorageDir})
	RegisterPlugin(&filePlugin{typ: api.StorageBtrfs})
	RegisterPlugin(&filePlugin{typ: api.StorageNFS})
}

func (p *filePlugin) Type() api.StorageType { return p.typ }

func (p *filePlugin) btrfs() bool { return p.typ == api.StorageBtrfs }

// NFSMountRoot is where NFS storages are mounted by default.
const NFSMountRoot = "/mnt/archmox"

// basePath is the directory holding the storage layout.
func basePath(cfg *api.StorageConfig) string {
	if cfg.Type == api.StorageNFS && cfg.Path == "" {
		return filepath.Join(NFSMountRoot, cfg.ID)
	}
	return cfg.Path
}

var fileContents = map[api.ContentType]bool{
	api.ContentImages: true, api.ContentRootdir: true, api.ContentISO: true, api.ContentVZTmpl: true,
	api.ContentBackup: true, api.ContentSnippets: true, api.ContentImport: true,
}

func (p *filePlugin) Validate(cfg *api.StorageConfig) error {
	f := map[string]string{}
	switch {
	case p.typ == api.StorageNFS && cfg.Path == "":
	case cfg.Path == "":
		f["path"] = "required"
	case !filepath.IsAbs(cfg.Path) || filepath.Clean(cfg.Path) != cfg.Path || cfg.Path == "/":
		f["path"] = "must be a clean absolute path other than /"
	}
	if p.typ == api.StorageNFS {
		if cfg.Server == "" || strings.ContainsAny(cfg.Server, " /\t\n:") && !strings.HasPrefix(cfg.Server, "[") {
			f["server"] = "required (host name or address)"
		}
		if !strings.HasPrefix(cfg.Export, "/") || strings.ContainsAny(cfg.Export, " \t\n") {
			f["export"] = "required (absolute export path)"
		}
		if strings.ContainsAny(cfg.Options, " \t\n") {
			f["options"] = "comma-separated mount options without spaces"
		}
	} else if cfg.Server != "" || cfg.Export != "" || cfg.Options != "" {
		f["server"] = "only valid for nfs storage"
	}
	if cfg.VGName != "" || cfg.ThinPool != "" || cfg.Pool != "" {
		f["vgname"] = "not valid for " + string(p.typ) + " storage"
	}
	for _, c := range cfg.Content {
		if !fileContents[c] {
			f["content"] = fmt.Sprintf("unsupported content type %q", c)
		}
	}
	if cfg.Format != "" && !imageFormats[cfg.Format] {
		f["format"] = "must be qcow2, raw or vmdk"
	}
	if p.btrfs() && cfg.Format != "" && cfg.Format != "raw" {
		f["format"] = "btrfs storage stores raw images only"
	}
	if cfg.NoCoW != nil && *cfg.NoCoW && p.typ != api.StorageDir {
		f["nocow"] = "only valid for dir storage"
	}
	if len(f) > 0 {
		return api.Validation(f)
	}
	return nil
}

// isBtrfs reports whether path is on a btrfs filesystem.
func isBtrfs(path string) bool {
	var st syscall.Statfs_t
	return syscall.Statfs(path, &st) == nil && st.Type == 0x9123683e
}

func isDirEmpty(path string) (bool, error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	defer f.Close()
	names, err := f.Readdirnames(1)
	if errors.Is(err, os.ErrNotExist) || len(names) == 0 {
		return true, nil
	}
	return false, nil
}

// nocowWanted: explicit setting, else auto (true on btrfs) for dir storage.
func nocowWanted(cfg *api.StorageConfig) bool {
	if cfg.Type != api.StorageDir {
		return false
	}
	if cfg.NoCoW != nil {
		return *cfg.NoCoW
	}
	return isBtrfs(basePath(cfg))
}

// HasNoCoW reports whether the C (nodatacow) attribute is set on path.
func HasNoCoW(ctx context.Context, path string) (bool, error) {
	out, err := run(ctx, "lsattr", "-d", path)
	if err != nil {
		return false, err
	}
	fields := strings.Fields(string(out))
	return len(fields) > 0 && strings.Contains(fields[0], "C"), nil
}

// applyNoCoW sets +C on an existing images/ dir while it is empty. A
// non-empty dir is never converted (existing files would not change).
func applyNoCoW(ctx context.Context, dir string) error {
	ok, err := HasNoCoW(ctx, dir)
	if err != nil || ok {
		return err
	}
	empty, err := isDirEmpty(dir)
	if err != nil {
		return err
	}
	if !empty {
		slog.Default().Warn("storage: images/ is not empty; not setting nodatacow (existing files would stay CoW)", "dir", dir)
		return nil
	}
	_, err = run(ctx, "chattr", "+C", dir)
	return err
}

func (p *filePlugin) Activate(ctx context.Context, cfg *api.StorageConfig) error {
	if p.typ == api.StorageNFS {
		if err := nfsMount(ctx, cfg); err != nil {
			return err
		}
	}
	base := basePath(cfg)
	fresh, err := isDirEmpty(base)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if p.typ != api.StorageNFS {
		if err := os.MkdirAll(base, 0o755); err != nil {
			return err
		}
	} else if _, err := os.Stat(base); err != nil {
		return fmt.Errorf("nfs mount point %s: %w", base, err)
	}
	if p.btrfs() && !isBtrfs(base) {
		return api.BadRequest("storage %s: %s is not on a btrfs filesystem", cfg.ID, base)
	}
	if fresh {
		// A new storage gets the full layout for its content types.
		for _, c := range cfg.Content {
			rel := imagesDir
			if d, ok := contentDirs[c]; ok {
				rel = d.dir
			}
			if err := ensureDir(ctx, cfg, rel); err != nil {
				return err
			}
		}
		return nil
	}
	if nocowWanted(cfg) {
		if st, err := os.Stat(filepath.Join(base, imagesDir)); err == nil && st.IsDir() {
			return applyNoCoW(ctx, filepath.Join(base, imagesDir))
		}
	}
	return nil
}

// ensureDir creates base/rel (and parents). When it creates images/ on a
// nocow dir storage, +C is set while it is still empty; files and
// directories created below inherit the attribute.
func ensureDir(ctx context.Context, cfg *api.StorageConfig, rel string) error {
	base := basePath(cfg)
	img := filepath.Join(base, imagesDir)
	if rel == imagesDir || strings.HasPrefix(rel, imagesDir+"/") {
		if _, err := os.Stat(img); errors.Is(err, os.ErrNotExist) {
			if err := os.MkdirAll(img, 0o755); err != nil {
				return err
			}
			if nocowWanted(cfg) {
				if _, err := run(ctx, "chattr", "+C", img); err != nil {
					return err
				}
			}
		}
	}
	return os.MkdirAll(filepath.Join(base, rel), 0o755)
}

func (p *filePlugin) Deactivate(ctx context.Context, cfg *api.StorageConfig) error {
	if p.typ == api.StorageNFS {
		return nfsUnmount(ctx, cfg)
	}
	return nil
}

func (p *filePlugin) Status(ctx context.Context, cfg *api.StorageConfig) (api.StorageStatus, error) {
	st := api.StorageStatus{Storage: cfg.ID, Type: cfg.Type, Content: cfg.Content, Shared: cfg.Shared || p.typ == api.StorageNFS, Enabled: !cfg.Disabled}
	base := basePath(cfg)
	if p.typ == api.StorageNFS {
		mounted, err := isMountPoint(base)
		if err != nil || !mounted {
			st.Error = "not mounted"
			return st, nil
		}
	}
	var fsst syscall.Statfs_t
	if err := syscall.Statfs(base, &fsst); err != nil {
		st.Error = err.Error()
		return st, nil
	}
	bs := int64(fsst.Bsize)
	st.Active = true
	st.Total = int64(fsst.Blocks) * bs
	st.Avail = int64(fsst.Bavail) * bs
	st.Used = st.Total - int64(fsst.Bfree)*bs
	return st, nil
}

// ---------------------------------------------------------------- listing

// qemuImgInfo is the subset of `qemu-img info --output=json` we use.
type qemuImgInfo struct {
	VirtualSize     int64  `json:"virtual-size"`
	ActualSize      int64  `json:"actual-size"`
	Format          string `json:"format"`
	BackingFilename string `json:"backing-filename"`
	Snapshots       []struct {
		Name string `json:"name"`
	} `json:"snapshots"`
}

func imgInfo(ctx context.Context, path, format string) (qemuImgInfo, error) {
	args := []string{"info", "-U", "--output=json"}
	if format != "" {
		args = append(args, "-f", format)
	}
	out, err := run(ctx, "qemu-img", append(args, path)...)
	if err != nil {
		return qemuImgInfo{}, err
	}
	var qi qemuImgInfo
	if err := json.Unmarshal(out, &qi); err != nil {
		return qemuImgInfo{}, fmt.Errorf("qemu-img info %s: %w", path, err)
	}
	return qi, nil
}

// btrfsImageDir is the subvolume of a btrfs image volume.
func btrfsImageDir(base string, v fileVol) string {
	return filepath.Join(base, filepath.Dir(v.Rel), strings.TrimSuffix(v.Name, ".raw"))
}

// volPath is where the volume's data lives.
func (p *filePlugin) volPath(cfg *api.StorageConfig, v fileVol) string {
	base := basePath(cfg)
	if p.btrfs() && v.Content == api.ContentImages && !v.TopLvl {
		return filepath.Join(btrfsImageDir(base, v), "disk.raw")
	}
	return filepath.Join(base, v.Rel)
}

// volume builds a listing entry; fi is the stat of the volume's path.
func (p *filePlugin) volume(ctx context.Context, cfg *api.StorageConfig, volname string, v fileVol, path string, fi fs.FileInfo) api.Volume {
	vol := api.Volume{VolID: cfg.ID + ":" + volname, Content: v.Content, Format: v.Format, VMID: v.VMID}
	mt := fi.ModTime().UTC()
	vol.CTime = &mt
	switch v.Format {
	case "qcow2", "vmdk":
		if qi, err := imgInfo(ctx, path, v.Format); err == nil {
			vol.Size, vol.Used = qi.VirtualSize, qi.ActualSize
			if qi.BackingFilename != "" {
				vol.Parent = p.parentVolname(cfg, path, qi.BackingFilename)
			}
		} else {
			vol.Size = fi.Size()
		}
	case "subvol":
	default:
		vol.Size = fi.Size()
		if st, ok := fi.Sys().(*syscall.Stat_t); ok {
			vol.Used = st.Blocks * 512
		}
	}
	meta := p.metaPath(cfg, v)
	if b, err := os.ReadFile(meta + ".notes"); err == nil {
		vol.Notes = string(b)
	}
	vol.Protected = isProtected(meta)
	return vol
}

// parentVolname maps a qcow2 backing file to a volname of the same storage.
func (p *filePlugin) parentVolname(cfg *api.StorageConfig, path, backing string) string {
	if !filepath.IsAbs(backing) {
		backing = filepath.Join(filepath.Dir(path), backing)
	}
	rel, err := filepath.Rel(filepath.Join(basePath(cfg), imagesDir), filepath.Clean(backing))
	if err != nil || strings.HasPrefix(rel, "..") {
		return ""
	}
	return rel
}

func (p *filePlugin) List(ctx context.Context, cfg *api.StorageConfig, content api.ContentType, vmid api.VMID) ([]api.Volume, error) {
	base := basePath(cfg)
	want := func(ct api.ContentType) bool { return (content == "" || content == ct) && hasContent(cfg, ct) }
	var out []api.Volume
	if want(api.ContentImages) || want(api.ContentRootdir) {
		vmdirs, _ := os.ReadDir(filepath.Join(base, imagesDir))
		for _, d := range vmdirs {
			if !d.IsDir() || (vmid != 0 && d.Name() != vmid.String()) {
				continue
			}
			ents, _ := os.ReadDir(filepath.Join(base, imagesDir, d.Name()))
			for _, e := range ents {
				name := e.Name()
				if p.btrfs() && e.IsDir() && (strings.HasPrefix(name, "vm-") || strings.HasPrefix(name, "base-")) {
					if strings.Contains(name, "@") || strings.Contains(name, ".") {
						continue // snapshot or temp subvolume
					}
					name += ".raw"
				}
				volname := d.Name() + "/" + name
				v, err := parseFileVolname(volname)
				if err != nil || !want(v.Content) {
					continue
				}
				path := p.volPath(cfg, v)
				fi, err := os.Stat(path)
				if err != nil || (v.Format == "subvol") != fi.IsDir() {
					continue
				}
				out = append(out, p.volume(ctx, cfg, volname, v, path, fi))
			}
		}
	}
	if p.typ == api.StorageDir && vmid == 0 {
		// Top-level images/ISOs adopted in place (libvirt-images).
		ents, _ := os.ReadDir(base)
		for _, e := range ents {
			if !e.Type().IsRegular() {
				continue
			}
			v, err := parseFileVolname(e.Name())
			if err != nil || !want(v.Content) {
				continue
			}
			if fi, err := e.Info(); err == nil {
				out = append(out, p.volume(ctx, cfg, e.Name(), v, filepath.Join(base, e.Name()), fi))
			}
		}
	}
	for ct, d := range contentDirs {
		if !want(ct) || vmid != 0 && ct != api.ContentBackup {
			continue
		}
		ents, _ := os.ReadDir(filepath.Join(base, d.dir))
		for _, e := range ents {
			if !e.Type().IsRegular() || strings.HasPrefix(e.Name(), ".") ||
				strings.HasSuffix(e.Name(), ".notes") || strings.HasSuffix(e.Name(), ".protected") {
				continue
			}
			volname := d.prefix + "/" + e.Name()
			v, err := parseFileVolname(volname)
			if err != nil {
				continue
			}
			if ct == api.ContentBackup {
				v.VMID = backupVMID(e.Name())
				if vmid != 0 && v.VMID != vmid {
					continue
				}
			}
			if fi, err := e.Info(); err == nil {
				out = append(out, p.volume(ctx, cfg, volname, v, filepath.Join(base, d.dir, e.Name()), fi))
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].VolID < out[j].VolID })
	return out, nil
}

// backupVMID extracts the VMID of vzdump-{qemu,lxc}-<vmid>-... names.
func backupVMID(name string) api.VMID {
	for _, pre := range []string{"vzdump-qemu-", "vzdump-lxc-"} {
		if rest, ok := strings.CutPrefix(name, pre); ok {
			if i := strings.IndexByte(rest, '-'); i > 0 {
				if n, err := strconv.Atoi(rest[:i]); err == nil {
					return api.VMID(n)
				}
			}
		}
	}
	return 0
}

func (p *filePlugin) parse(cfg *api.StorageConfig, volname string) (fileVol, error) {
	v, err := parseFileVolname(volname)
	if err != nil {
		return v, err
	}
	if v.TopLvl && p.typ != api.StorageDir {
		return v, api.BadRequest("top-level volumes exist only on dir storage")
	}
	if p.btrfs() && v.Content == api.ContentImages && v.Format != "raw" {
		return v, api.BadRequest("btrfs storage %s holds raw images only", cfg.ID)
	}
	return v, nil
}

func (p *filePlugin) Info(ctx context.Context, cfg *api.StorageConfig, volname string) (api.Volume, error) {
	v, err := p.parse(cfg, volname)
	if err != nil {
		return api.Volume{}, err
	}
	path := p.volPath(cfg, v)
	fi, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return api.Volume{}, api.NotFound("volume %s:%s not found", cfg.ID, volname)
		}
		return api.Volume{}, err
	}
	if v.Content == api.ContentBackup {
		v.VMID = backupVMID(v.Name)
	}
	return p.volume(ctx, cfg, volname, v, path, fi), nil
}

func (p *filePlugin) Path(_ context.Context, cfg *api.StorageConfig, volname string) (string, string, error) {
	v, err := p.parse(cfg, volname)
	if err != nil {
		return "", "", err
	}
	return p.volPath(cfg, v), v.Format, nil
}

// ---------------------------------------------------------------- alloc/free

// existingNames lists entry names of images/<vmid>/ (btrfs subvolume names
// count as their .raw volname).
func existingNames(dir string) []string {
	ents, _ := os.ReadDir(dir)
	names := make([]string, 0, len(ents))
	for _, e := range ents {
		names = append(names, e.Name())
	}
	return names
}

// createExcl creates path exclusively (placeholder that reserves the name).
func createExcl(path string, dir bool) error {
	if dir {
		return os.Mkdir(path, 0o755)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	return f.Close()
}

func (p *filePlugin) Alloc(ctx context.Context, cfg *api.StorageConfig, vmid api.VMID, name string, size int64, format string) (string, error) {
	if vmid < api.MinVMID || vmid > api.MaxVMID {
		return "", api.BadRequest("invalid vmid %d", vmid)
	}
	subvol := format == "subvol" || strings.HasPrefix(name, "subvol-")
	if subvol {
		format = "subvol"
	} else {
		if format == "" {
			format = cfg.Format
		}
		if name != "" && formatFromExt(fileExt(name)) != "" {
			if format != "" && format != formatFromExt(fileExt(name)) {
				return "", api.BadRequest("format %s does not match name %s", format, name)
			}
			format = formatFromExt(fileExt(name))
		}
		if format == "" {
			format = "qcow2"
			if p.btrfs() {
				format = "raw"
			}
		}
		if !imageFormats[format] {
			return "", api.BadRequest("unsupported format %q", format)
		}
		if p.btrfs() && format != "raw" {
			return "", api.BadRequest("btrfs storage %s holds raw images only", cfg.ID)
		}
		if size <= 0 {
			return "", api.BadRequest("size must be positive")
		}
	}
	vdir := filepath.Join(imagesDir, vmid.String())
	if err := ensureDir(ctx, cfg, vdir); err != nil {
		return "", err
	}
	absDir := filepath.Join(basePath(cfg), vdir)
	for attempt := 0; attempt < 100; attempt++ {
		n := name
		if n == "" {
			idx := nextDiskIndex(existingNames(absDir), vmid)
			if subvol {
				n = fmt.Sprintf("subvol-%d-disk-%d", vmid, idx)
			} else {
				n = fmt.Sprintf("vm-%d-disk-%d.%s", vmid, idx, format)
			}
		}
		volname := vmid.String() + "/" + n
		v, err := p.parse(cfg, volname)
		if err != nil {
			return "", err
		}
		if (v.Content == api.ContentRootdir) != subvol {
			return "", api.BadRequest("name %s does not match format %s", n, format)
		}
		err = p.create(ctx, cfg, v, size)
		if errors.Is(err, os.ErrExist) {
			if name != "" {
				return "", api.Conflict("volume %s:%s already exists", cfg.ID, volname)
			}
			continue // raced with another alloc; pick the next index
		}
		return volname, err
	}
	return "", fmt.Errorf("could not find a free volume name for vmid %d", vmid)
}

// create makes the volume; os.ErrExist if the name is taken.
func (p *filePlugin) create(ctx context.Context, cfg *api.StorageConfig, v fileVol, size int64) error {
	base := basePath(cfg)
	if p.btrfs() {
		dir := filepath.Join(base, v.Rel)
		if v.Content == api.ContentImages {
			dir = btrfsImageDir(base, v)
		}
		if _, err := os.Lstat(dir); err == nil {
			return os.ErrExist
		}
		if _, err := run(ctx, "btrfs", "subvolume", "create", dir); err != nil {
			if _, serr := os.Lstat(dir); serr == nil {
				return os.ErrExist
			}
			return err
		}
		if v.Content == api.ContentRootdir {
			return nil
		}
		img := filepath.Join(dir, "disk.raw")
		if err := createExcl(img, false); err != nil {
			return err
		}
		if err := os.Truncate(img, size); err != nil {
			_ = p.btrfsDelete(ctx, dir)
			return err
		}
		return nil
	}
	path := filepath.Join(base, v.Rel)
	if err := createExcl(path, v.Format == "subvol"); err != nil {
		return err
	}
	var err error
	switch v.Format {
	case "subvol":
		return nil
	case "raw":
		err = os.Truncate(path, size)
	default:
		_, err = run(ctx, "qemu-img", "create", "-q", "-f", v.Format, path, strconv.FormatInt(size, 10))
	}
	if err != nil {
		_ = os.Remove(path)
	}
	return err
}

func (p *filePlugin) btrfsDelete(ctx context.Context, dir string) error {
	_, err := run(ctx, "btrfs", "subvolume", "delete", dir)
	return err
}

// btrfsSnapshots lists the snapshot subvolumes "<dir>@<snap>".
func btrfsSnapshots(dir string) []string {
	m, _ := filepath.Glob(glob(dir) + "@*")
	return m
}

func glob(s string) string {
	r := strings.NewReplacer("*", `\*`, "?", `\?`, "[", `\[`, `\`, `\\`)
	return r.Replace(s)
}

func isProtected(path string) bool {
	_, err := os.Stat(path + ".protected")
	return err == nil
}

func (p *filePlugin) Free(ctx context.Context, cfg *api.StorageConfig, volname string) error {
	v, err := p.parse(cfg, volname)
	if err != nil {
		return err
	}
	base := basePath(cfg)
	path := p.volPath(cfg, v)
	meta := p.metaPath(cfg, v)
	if isProtected(meta) {
		return api.Conflict("volume %s:%s is protected", cfg.ID, volname)
	}
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		return api.NotFound("volume %s:%s not found", cfg.ID, volname)
	}
	if v.Content == api.ContentImages && !p.btrfs() {
		if users := p.linkedClones(ctx, cfg, path); len(users) > 0 {
			return api.Conflict("volume %s:%s is the base of linked clones: %s", cfg.ID, volname, strings.Join(users, ", "))
		}
	}
	switch {
	case p.btrfs() && (v.Content == api.ContentImages || v.Content == api.ContentRootdir) && !v.TopLvl:
		for _, s := range btrfsSnapshots(meta) {
			if err := p.btrfsDelete(ctx, s); err != nil {
				return err
			}
		}
		if err := p.btrfsDelete(ctx, meta); err != nil {
			return err
		}
	case v.Format == "subvol":
		if err := os.RemoveAll(path); err != nil {
			return err
		}
	default:
		if err := os.Remove(path); err != nil {
			return err
		}
	}
	_ = os.Remove(meta + ".notes")
	if v.VMID != 0 && v.Content != api.ContentBackup {
		_ = os.Remove(filepath.Join(base, imagesDir, v.VMID.String())) // only if empty
	}
	return nil
}

// linkedClones returns volnames of qcow2 images whose backing file is path.
func (p *filePlugin) linkedClones(ctx context.Context, cfg *api.StorageConfig, path string) []string {
	var users []string
	img := filepath.Join(basePath(cfg), imagesDir)
	files, _ := filepath.Glob(filepath.Join(glob(img), "*", "*.qcow2"))
	for _, f := range files {
		if f == path {
			continue
		}
		qi, err := imgInfo(ctx, f, "qcow2")
		if err != nil || qi.BackingFilename == "" {
			continue
		}
		b := qi.BackingFilename
		if !filepath.IsAbs(b) {
			b = filepath.Join(filepath.Dir(f), b)
		}
		if filepath.Clean(b) == path {
			rel, _ := filepath.Rel(img, f)
			users = append(users, rel)
		}
	}
	return users
}

// ---------------------------------------------------------------- resize/snapshots/clone

func (p *filePlugin) Resize(ctx context.Context, cfg *api.StorageConfig, volname string, size int64) error {
	v, err := p.parse(cfg, volname)
	if err != nil {
		return err
	}
	path := p.volPath(cfg, v)
	switch v.Format {
	case "qcow2", "vmdk":
		qi, err := imgInfo(ctx, path, v.Format)
		if err != nil {
			return err
		}
		if size < qi.VirtualSize {
			return api.BadRequest("shrinking %s:%s is not supported", cfg.ID, volname)
		}
		if size == qi.VirtualSize {
			return nil
		}
		_, err = run(ctx, "qemu-img", "resize", "-q", "-f", v.Format, path, strconv.FormatInt(size, 10))
		return err
	case "raw":
		fi, err := os.Stat(path)
		if err != nil {
			return err
		}
		if size < fi.Size() {
			return api.BadRequest("shrinking %s:%s is not supported", cfg.ID, volname)
		}
		return os.Truncate(path, size)
	}
	return api.NotSupported("resize of %s volumes on %s storage", v.Format, p.typ)
}

// btrfsVolDir returns the subvolume of an image or rootdir volume.
func (p *filePlugin) btrfsVolDir(cfg *api.StorageConfig, v fileVol) (string, error) {
	if !p.btrfs() || v.TopLvl || (v.Content != api.ContentImages && v.Content != api.ContentRootdir) {
		return "", api.NotSupported("snapshots need an image or rootdir volume")
	}
	if v.Content == api.ContentRootdir {
		return filepath.Join(basePath(cfg), v.Rel), nil
	}
	return btrfsImageDir(basePath(cfg), v), nil
}

func (p *filePlugin) Snapshot(ctx context.Context, cfg *api.StorageConfig, volname, snap string) error {
	if err := validSnapName(snap); err != nil {
		return err
	}
	v, err := p.parse(cfg, volname)
	if err != nil {
		return err
	}
	if p.btrfs() {
		dir, err := p.btrfsVolDir(cfg, v)
		if err != nil {
			return err
		}
		if _, err := os.Lstat(dir + "@" + snap); err == nil {
			return api.Conflict("snapshot %s of %s:%s exists", snap, cfg.ID, volname)
		}
		_, err = run(ctx, "btrfs", "subvolume", "snapshot", "-r", dir, dir+"@"+snap)
		return err
	}
	if v.Format != "qcow2" {
		return api.NotSupported("snapshots of %s volumes on %s storage", v.Format, p.typ)
	}
	_, err = run(ctx, "qemu-img", "snapshot", "-q", "-c", snap, p.volPath(cfg, v))
	return err
}

func (p *filePlugin) SnapshotRollback(ctx context.Context, cfg *api.StorageConfig, volname, snap string) error {
	if err := validSnapName(snap); err != nil {
		return err
	}
	v, err := p.parse(cfg, volname)
	if err != nil {
		return err
	}
	if p.btrfs() {
		dir, err := p.btrfsVolDir(cfg, v)
		if err != nil {
			return err
		}
		if _, err := os.Lstat(dir + "@" + snap); err != nil {
			return api.NotFound("snapshot %s of %s:%s not found", snap, cfg.ID, volname)
		}
		// New writable copy first, then swap: the volume is never missing
		// if a step fails.
		tmp := dir + ".rollback"
		if _, err := os.Lstat(tmp); err == nil {
			if err := p.btrfsDelete(ctx, tmp); err != nil {
				return err
			}
		}
		if _, err := run(ctx, "btrfs", "subvolume", "snapshot", dir+"@"+snap, tmp); err != nil {
			return err
		}
		old := dir + ".old"
		if err := os.Rename(dir, old); err != nil {
			_ = p.btrfsDelete(ctx, tmp)
			return err
		}
		if err := os.Rename(tmp, dir); err != nil {
			_ = os.Rename(old, dir)
			return err
		}
		return p.btrfsDelete(ctx, old)
	}
	if v.Format != "qcow2" {
		return api.NotSupported("snapshots of %s volumes on %s storage", v.Format, p.typ)
	}
	_, err = run(ctx, "qemu-img", "snapshot", "-q", "-a", snap, p.volPath(cfg, v))
	return err
}

func (p *filePlugin) SnapshotDelete(ctx context.Context, cfg *api.StorageConfig, volname, snap string) error {
	if err := validSnapName(snap); err != nil {
		return err
	}
	v, err := p.parse(cfg, volname)
	if err != nil {
		return err
	}
	if p.btrfs() {
		dir, err := p.btrfsVolDir(cfg, v)
		if err != nil {
			return err
		}
		if _, err := os.Lstat(dir + "@" + snap); err != nil {
			return api.NotFound("snapshot %s of %s:%s not found", snap, cfg.ID, volname)
		}
		return p.btrfsDelete(ctx, dir+"@"+snap)
	}
	if v.Format != "qcow2" {
		return api.NotSupported("snapshots of %s volumes on %s storage", v.Format, p.typ)
	}
	_, err = run(ctx, "qemu-img", "snapshot", "-q", "-d", snap, p.volPath(cfg, v))
	return err
}

// SnapshotList returns snapshot names of a volume (used by tests and the API).
func (p *filePlugin) SnapshotList(ctx context.Context, cfg *api.StorageConfig, volname string) ([]string, error) {
	v, err := p.parse(cfg, volname)
	if err != nil {
		return nil, err
	}
	var out []string
	if p.btrfs() {
		dir, err := p.btrfsVolDir(cfg, v)
		if err != nil {
			return nil, err
		}
		for _, s := range btrfsSnapshots(dir) {
			out = append(out, s[len(dir)+1:])
		}
		return out, nil
	}
	if v.Format != "qcow2" {
		return nil, nil
	}
	qi, err := imgInfo(ctx, p.volPath(cfg, v), "qcow2")
	if err != nil {
		return nil, err
	}
	for _, s := range qi.Snapshots {
		out = append(out, s.Name)
	}
	return out, nil
}

func (p *filePlugin) Clone(ctx context.Context, cfg *api.StorageConfig, volname string, newVMID api.VMID, linked bool) (string, error) {
	v, err := p.parse(cfg, volname)
	if err != nil {
		return "", err
	}
	if v.Content != api.ContentImages && v.Content != api.ContentRootdir {
		return "", api.BadRequest("only image and rootdir volumes can be cloned")
	}
	src := p.volPath(cfg, v)
	if _, err := os.Stat(src); err != nil {
		return "", api.NotFound("volume %s:%s not found", cfg.ID, volname)
	}
	if v.Format == "subvol" && linked && !p.btrfs() {
		return "", api.NotSupported("linked clones of directory volumes")
	}
	vdir := filepath.Join(imagesDir, newVMID.String())
	if err := ensureDir(ctx, cfg, vdir); err != nil {
		return "", err
	}
	absDir := filepath.Join(basePath(cfg), vdir)
	format := v.Format
	if linked && !p.btrfs() && format != "subvol" {
		format = "qcow2"
	}
	for attempt := 0; attempt < 100; attempt++ {
		idx := nextDiskIndex(existingNames(absDir), newVMID)
		n := fmt.Sprintf("vm-%d-disk-%d.%s", newVMID, idx, format)
		if format == "subvol" {
			n = fmt.Sprintf("subvol-%d-disk-%d", newVMID, idx)
		}
		nvolname := newVMID.String() + "/" + n
		nv, err := p.parse(cfg, nvolname)
		if err != nil {
			return "", err
		}
		if p.btrfs() {
			dst := filepath.Join(basePath(cfg), nv.Rel)
			if nv.Content == api.ContentImages {
				dst = btrfsImageDir(basePath(cfg), nv)
			}
			if _, err := os.Lstat(dst); err == nil {
				continue
			}
			srcDir, err := p.btrfsVolDir(cfg, v)
			if err != nil {
				return "", err
			}
			// A btrfs snapshot is an independent CoW copy: it serves both
			// full and linked clones.
			if _, err := run(ctx, "btrfs", "subvolume", "snapshot", srcDir, dst); err != nil {
				return "", err
			}
			return nvolname, nil
		}
		dst := filepath.Join(basePath(cfg), nv.Rel)
		if err := createExcl(dst, format == "subvol"); err != nil {
			if errors.Is(err, os.ErrExist) {
				continue
			}
			return "", err
		}
		switch {
		case format == "subvol":
			_, err = run(ctx, "cp", "-a", "--reflink=auto", "-T", src, dst)
		case linked:
			rel, rerr := filepath.Rel(filepath.Dir(dst), src)
			if rerr != nil {
				rel = src
			}
			var qi qemuImgInfo
			if qi, err = imgInfo(ctx, src, v.Format); err == nil {
				_, err = run(ctx, "qemu-img", "create", "-q", "-f", "qcow2", "-b", rel, "-F", v.Format, dst, strconv.FormatInt(qi.VirtualSize, 10))
			}
		default:
			_, err = run(ctx, "qemu-img", "convert", "-q", "-f", v.Format, "-O", format, src, dst)
		}
		if err != nil {
			_ = os.RemoveAll(dst)
			return "", err
		}
		return nvolname, nil
	}
	return "", fmt.Errorf("could not find a free volume name for vmid %d", newVMID)
}

func (p *filePlugin) Features(cfg *api.StorageConfig, volname string) Features {
	f := Features{Formats: []string{"qcow2", "raw", "vmdk", "subvol"}}
	if p.btrfs() {
		f.Formats = []string{"raw", "subvol"}
	}
	v, err := p.parse(cfg, volname)
	if err != nil {
		return f
	}
	if v.Content != api.ContentImages && v.Content != api.ContentRootdir {
		return f
	}
	switch {
	case p.btrfs() && !v.TopLvl:
		f.Snapshot, f.Clone, f.LinkedClone = true, true, true
		f.Resize = v.Format == "raw"
	case v.Format == "qcow2":
		f.Snapshot, f.SnapshotVMState, f.Clone, f.LinkedClone, f.Resize = true, true, true, true, true
	case v.Format == "raw", v.Format == "vmdk":
		f.Clone, f.LinkedClone, f.Resize = true, true, true
	case v.Format == "subvol":
		f.Clone = true
	}
	return f
}

// isMountPoint reports whether path is a mount point (in our namespace).
func isMountPoint(path string) (bool, error) {
	b, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return false, err
	}
	path = filepath.Clean(path)
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) > 4 && unescapeMount(f[4]) == path {
			return true, nil
		}
	}
	return false, nil
}

// unescapeMount decodes the octal escapes of /proc/self/mountinfo.
func unescapeMount(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) {
			if n, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(n))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// waitFor polls cond until it is true or the timeout expires.
func waitFor(ctx context.Context, timeout time.Duration, cond func() bool) bool {
	deadline := time.Now().Add(timeout)
	for {
		if cond() {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(100 * time.Millisecond):
		}
	}
}
