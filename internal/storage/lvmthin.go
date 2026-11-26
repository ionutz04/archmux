// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package storage

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"archmox.dev/archmox/internal/api"
)

// lvmThinPlugin stores raw volumes as thin LVs of VG/thinpool. Rootdir
// volumes are thin LVs with ext4, tagged rootdirTag.
type lvmThinPlugin struct{}

func init() { RegisterPlugin(lvmThinPlugin{}) }

const rootdirTag = "archmox-rootdir"

var lvmNameRe = regexp.MustCompile(`^[A-Za-z0-9+_.][A-Za-z0-9+_.-]{0,126}$`)

func (lvmThinPlugin) Type() api.StorageType { return api.StorageLVMThin }

func (lvmThinPlugin) Validate(cfg *api.StorageConfig) error {
	f := map[string]string{}
	if !lvmNameRe.MatchString(cfg.VGName) {
		f["vgname"] = "required (volume group name)"
	}
	if !lvmNameRe.MatchString(cfg.ThinPool) {
		f["thinpool"] = "required (thin pool LV name)"
	}
	if cfg.Path != "" || cfg.Server != "" || cfg.Export != "" || cfg.Pool != "" || cfg.NoCoW != nil {
		f["path"] = "not valid for lvmthin storage"
	}
	if cfg.Format != "" && cfg.Format != "raw" {
		f["format"] = "lvmthin volumes are raw"
	}
	for _, c := range cfg.Content {
		if c != api.ContentImages && c != api.ContentRootdir {
			f["content"] = "lvmthin supports images and rootdir only"
		}
	}
	if len(f) > 0 {
		return api.Validation(f)
	}
	return nil
}

func needLVM() error {
	if !have("lvs") {
		return api.Unavailable("lvm2 is not installed")
	}
	return nil
}

func (lvmThinPlugin) Activate(ctx context.Context, cfg *api.StorageConfig) error {
	if err := needLVM(); err != nil {
		return err
	}
	_, err := run(ctx, "lvchange", "-ay", cfg.VGName+"/"+cfg.ThinPool)
	return err
}

func (lvmThinPlugin) Deactivate(context.Context, *api.StorageConfig) error { return nil }

// lvInfo is one row of `lvs --reportformat json`.
type lvInfo struct {
	Name   string `json:"lv_name"`
	Size   string `json:"lv_size"`
	Pool   string `json:"pool_lv"`
	Origin string `json:"origin"`
	Tags   string `json:"lv_tags"`
	Time   string `json:"lv_time"`
	Data   string `json:"data_percent"`
	Attr   string `json:"lv_attr"`
}

func (l lvInfo) size() int64 { n, _ := strconv.ParseInt(l.Size, 10, 64); return n }

func (l lvInfo) hasTag(t string) bool {
	for _, x := range strings.Split(l.Tags, ",") {
		if x == t {
			return true
		}
	}
	return false
}

func lvs(ctx context.Context, target string) ([]lvInfo, error) {
	if err := needLVM(); err != nil {
		return nil, err
	}
	out, err := run(ctx, "lvs", "--reportformat", "json", "--units", "b", "--nosuffix",
		"-o", "lv_name,lv_size,pool_lv,origin,lv_tags,lv_time,data_percent,lv_attr", target)
	if err != nil {
		return nil, err
	}
	var rep struct {
		Report []struct {
			LV []lvInfo `json:"lv"`
		} `json:"report"`
	}
	if err := json.Unmarshal(out, &rep); err != nil {
		return nil, fmt.Errorf("lvs: %w", err)
	}
	var res []lvInfo
	for _, r := range rep.Report {
		res = append(res, r.LV...)
	}
	return res, nil
}

func (p lvmThinPlugin) Status(ctx context.Context, cfg *api.StorageConfig) (api.StorageStatus, error) {
	st := api.StorageStatus{Storage: cfg.ID, Type: cfg.Type, Content: cfg.Content, Shared: cfg.Shared, Enabled: !cfg.Disabled}
	l, err := lvs(ctx, cfg.VGName+"/"+cfg.ThinPool)
	if err != nil || len(l) != 1 {
		if err == nil {
			err = fmt.Errorf("thin pool %s/%s not found", cfg.VGName, cfg.ThinPool)
		}
		st.Error = err.Error()
		return st, nil
	}
	pct, _ := strconv.ParseFloat(l[0].Data, 64)
	st.Active = len(l[0].Attr) > 4 && l[0].Attr[4] == 'a'
	st.Total = l[0].size()
	st.Used = int64(float64(st.Total) * pct / 100)
	st.Avail = st.Total - st.Used
	return st, nil
}

// poolVolumes returns the thin LVs of the pool that are archmox volumes
// (snapshots excluded).
func (p lvmThinPlugin) poolVolumes(ctx context.Context, cfg *api.StorageConfig) ([]lvInfo, error) {
	all, err := lvs(ctx, cfg.VGName)
	if err != nil {
		return nil, err
	}
	var out []lvInfo
	for _, l := range all {
		if l.Pool == cfg.ThinPool && blockNameRe.MatchString(l.Name) {
			out = append(out, l)
		}
	}
	return out, nil
}

func lvVolume(cfg *api.StorageConfig, l lvInfo) api.Volume {
	m := blockNameRe.FindStringSubmatch(l.Name)
	vmid, _ := strconv.Atoi(m[2])
	v := api.Volume{VolID: cfg.ID + ":" + l.Name, Content: api.ContentImages, Format: "raw", Size: l.size(), VMID: api.VMID(vmid)}
	if l.hasTag(rootdirTag) {
		v.Content = api.ContentRootdir
	}
	if pct, err := strconv.ParseFloat(l.Data, 64); err == nil {
		v.Used = int64(float64(v.Size) * pct / 100)
	}
	if t, err := time.Parse("2006-01-02 15:04:05 -0700", l.Time); err == nil {
		t = t.UTC()
		v.CTime = &t
	}
	if l.Origin != "" && blockNameRe.MatchString(l.Origin) {
		v.Parent = l.Origin
	}
	return v
}

func (p lvmThinPlugin) List(ctx context.Context, cfg *api.StorageConfig, content api.ContentType, vmid api.VMID) ([]api.Volume, error) {
	l, err := p.poolVolumes(ctx, cfg)
	if err != nil {
		return nil, err
	}
	out := []api.Volume{}
	for _, lv := range l {
		v := lvVolume(cfg, lv)
		if (content != "" && v.Content != content) || !hasContent(cfg, v.Content) || (vmid != 0 && v.VMID != vmid) {
			continue
		}
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].VolID < out[j].VolID })
	return out, nil
}

func checkBlockName(volname string) (api.VMID, error) {
	m := blockNameRe.FindStringSubmatch(volname)
	if m == nil {
		return 0, api.BadRequest("invalid volume name %q (want vm-<vmid>-<name>)", volname)
	}
	n, _ := strconv.Atoi(m[2])
	return api.VMID(n), nil
}

func (p lvmThinPlugin) find(ctx context.Context, cfg *api.StorageConfig, volname string) (lvInfo, error) {
	if _, err := checkBlockName(volname); err != nil {
		return lvInfo{}, err
	}
	l, err := p.poolVolumes(ctx, cfg)
	if err != nil {
		return lvInfo{}, err
	}
	for _, lv := range l {
		if lv.Name == volname {
			return lv, nil
		}
	}
	return lvInfo{}, api.NotFound("volume %s:%s not found", cfg.ID, volname)
}

func (p lvmThinPlugin) Info(ctx context.Context, cfg *api.StorageConfig, volname string) (api.Volume, error) {
	lv, err := p.find(ctx, cfg, volname)
	if err != nil {
		return api.Volume{}, err
	}
	return lvVolume(cfg, lv), nil
}

func (p lvmThinPlugin) Alloc(ctx context.Context, cfg *api.StorageConfig, vmid api.VMID, name string, size int64, format string) (string, error) {
	rootdir := format == "subvol" || strings.HasPrefix(name, "subvol-")
	if !rootdir && format != "" && format != "raw" {
		return "", api.BadRequest("lvmthin volumes are raw (got %q)", format)
	}
	if size <= 0 {
		return "", api.BadRequest("size must be positive")
	}
	if rootdir && strings.HasPrefix(name, "subvol-") {
		name = "vm-" + strings.TrimPrefix(name, "subvol-")
	}
	all, err := lvs(ctx, cfg.VGName)
	if err != nil {
		return "", err
	}
	names := make([]string, 0, len(all))
	for _, l := range all {
		names = append(names, l.Name)
	}
	if name == "" {
		name = fmt.Sprintf("vm-%d-disk-%d", vmid, nextDiskIndex(names, vmid))
	} else {
		v, err := checkBlockName(name)
		if err != nil {
			return "", err
		}
		if v != vmid {
			return "", api.BadRequest("volume name %s does not belong to vmid %d", name, vmid)
		}
		for _, n := range names {
			if n == name {
				return "", api.Conflict("volume %s:%s already exists", cfg.ID, name)
			}
		}
	}
	args := []string{"-y", "-q", "-V", strconv.FormatInt(size, 10) + "b", "-T", cfg.VGName + "/" + cfg.ThinPool, "-n", name}
	if rootdir {
		args = append(args, "--addtag", rootdirTag)
	}
	if _, err := run(ctx, "lvcreate", args...); err != nil {
		return "", err
	}
	if rootdir {
		if _, err := run(ctx, "mkfs.ext4", "-q", "/dev/"+cfg.VGName+"/"+name); err != nil {
			_, _ = run(ctx, "lvremove", "-f", "-y", cfg.VGName+"/"+name)
			return "", err
		}
	}
	return name, nil
}

func snapLV(volname, snap string) string { return "snap_" + volname + "_" + snap }

func (p lvmThinPlugin) Free(ctx context.Context, cfg *api.StorageConfig, volname string) error {
	if _, err := p.find(ctx, cfg, volname); err != nil {
		return err
	}
	all, err := lvs(ctx, cfg.VGName)
	if err != nil {
		return err
	}
	// Thin snapshots are independent of their origin; remove ours.
	for _, l := range all {
		if strings.HasPrefix(l.Name, "snap_"+volname+"_") {
			if _, err := run(ctx, "lvremove", "-f", "-y", cfg.VGName+"/"+l.Name); err != nil {
				return err
			}
		}
	}
	_, err = run(ctx, "lvremove", "-f", "-y", cfg.VGName+"/"+volname)
	return err
}

func (p lvmThinPlugin) Path(ctx context.Context, cfg *api.StorageConfig, volname string) (string, string, error) {
	if _, err := checkBlockName(volname); err != nil {
		return "", "", err
	}
	dev := "/dev/" + cfg.VGName + "/" + volname
	if _, err := os.Stat(dev); err != nil {
		if _, err := run(ctx, "lvchange", "-ay", "-K", cfg.VGName+"/"+volname); err != nil {
			return "", "", err
		}
	}
	return dev, "raw", nil
}

func (p lvmThinPlugin) Resize(ctx context.Context, cfg *api.StorageConfig, volname string, size int64) error {
	lv, err := p.find(ctx, cfg, volname)
	if err != nil {
		return err
	}
	if size < lv.size() {
		return api.BadRequest("shrinking %s:%s is not supported", cfg.ID, volname)
	}
	if size == lv.size() {
		return nil
	}
	if _, err := run(ctx, "lvextend", "-q", "-L", strconv.FormatInt(size, 10)+"b", cfg.VGName+"/"+volname); err != nil {
		return err
	}
	if lv.hasTag(rootdirTag) {
		dev, _, err := p.Path(ctx, cfg, volname)
		if err != nil {
			return err
		}
		_, err = run(ctx, "resize2fs", dev)
		return err
	}
	return nil
}

func (p lvmThinPlugin) Snapshot(ctx context.Context, cfg *api.StorageConfig, volname, snap string) error {
	if err := validSnapName(snap); err != nil {
		return err
	}
	if _, err := p.find(ctx, cfg, volname); err != nil {
		return err
	}
	_, err := run(ctx, "lvcreate", "-q", "-s", "-n", snapLV(volname, snap), cfg.VGName+"/"+volname)
	return err
}

func (p lvmThinPlugin) SnapshotRollback(ctx context.Context, cfg *api.StorageConfig, volname, snap string) error {
	if err := validSnapName(snap); err != nil {
		return err
	}
	lv, err := p.find(ctx, cfg, volname)
	if err != nil {
		return err
	}
	vg := cfg.VGName
	tmp := volname + "_rollback"
	_, _ = run(ctx, "lvremove", "-f", "-y", vg+"/"+tmp) // leftover of a failed rollback
	args := []string{"-q", "-s", "-kn", "-n", tmp, vg + "/" + snapLV(volname, snap)}
	if lv.hasTag(rootdirTag) {
		args = append(args, "--addtag", rootdirTag)
	}
	if _, err := run(ctx, "lvcreate", args...); err != nil {
		return err
	}
	if _, err := run(ctx, "lvremove", "-f", "-y", vg+"/"+volname); err != nil {
		_, _ = run(ctx, "lvremove", "-f", "-y", vg+"/"+tmp)
		return err
	}
	_, err = run(ctx, "lvrename", vg, tmp, volname)
	return err
}

func (p lvmThinPlugin) SnapshotDelete(ctx context.Context, cfg *api.StorageConfig, volname, snap string) error {
	if err := validSnapName(snap); err != nil {
		return err
	}
	if _, err := checkBlockName(volname); err != nil {
		return err
	}
	_, err := run(ctx, "lvremove", "-f", "-y", cfg.VGName+"/"+snapLV(volname, snap))
	return err
}

func (p lvmThinPlugin) Clone(ctx context.Context, cfg *api.StorageConfig, volname string, newVMID api.VMID, linked bool) (string, error) {
	src, err := p.find(ctx, cfg, volname)
	if err != nil {
		return "", err
	}
	all, err := lvs(ctx, cfg.VGName)
	if err != nil {
		return "", err
	}
	names := make([]string, 0, len(all))
	for _, l := range all {
		names = append(names, l.Name)
	}
	name := fmt.Sprintf("vm-%d-disk-%d", newVMID, nextDiskIndex(names, newVMID))
	vg := cfg.VGName
	if linked {
		args := []string{"-q", "-s", "-kn", "-n", name, vg + "/" + volname}
		if src.hasTag(rootdirTag) {
			args = append(args, "--addtag", rootdirTag)
		}
		if _, err := run(ctx, "lvcreate", args...); err != nil {
			return "", err
		}
		return name, nil
	}
	format := "raw"
	if src.hasTag(rootdirTag) {
		format = "subvol"
	}
	if _, err := p.Alloc(ctx, cfg, newVMID, name, src.size(), format); err != nil {
		return "", err
	}
	sp, _, err := p.Path(ctx, cfg, volname)
	if err == nil {
		var dp string
		if dp, _, err = p.Path(ctx, cfg, name); err == nil {
			_, err = run(ctx, "qemu-img", "convert", "-q", "-n", "-f", "raw", "-O", "raw", sp, dp)
		}
	}
	if err != nil {
		_, _ = run(ctx, "lvremove", "-f", "-y", vg+"/"+name)
		return "", err
	}
	return name, nil
}

func (lvmThinPlugin) Features(cfg *api.StorageConfig, volname string) Features {
	f := Features{Formats: []string{"raw", "subvol"}}
	if _, err := checkBlockName(volname); err == nil {
		f.Snapshot, f.Clone, f.LinkedClone, f.Resize = true, true, true, true
	}
	return f
}
