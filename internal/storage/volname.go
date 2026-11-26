// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package storage

import (
	"fmt"
	"path"
	"regexp"
	"strconv"
	"strings"

	"archmox.dev/archmox/internal/api"
)

// contentDirs maps the volname prefix of non-image content to its
// directory under a file storage's base path.
var contentDirs = map[api.ContentType]struct{ prefix, dir string }{
	api.ContentISO:      {"iso", "template/iso"},
	api.ContentVZTmpl:   {"vztmpl", "template/cache"},
	api.ContentBackup:   {"backup", "dump"},
	api.ContentSnippets: {"snippets", "snippets"},
	api.ContentImport:   {"import", "import"},
}

const imagesDir = "images"

var (
	fileNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.+~-]{0,250}$`)
	// vm-100-disk-0.qcow2, base-100-disk-1.raw, vm-100-cloudinit.qcow2
	imageNameRe = regexp.MustCompile(`^(vm|base)-([0-9]+)-([A-Za-z0-9_.+-]+)\.(qcow2|raw|vmdk)$`)
	// subvol-101-disk-0
	subvolNameRe = regexp.MustCompile(`^(subvol|basevol)-([0-9]+)-([A-Za-z0-9_+-]+)$`)
	// lvm / zfs block volume names (no extension).
	blockNameRe = regexp.MustCompile(`^(vm|base)-([0-9]+)-([A-Za-z0-9_+-]+)$`)
	snapNameRe  = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]{0,39}$`)
)

// imageFormats are the formats file storages can allocate.
var imageFormats = map[string]bool{"qcow2": true, "raw": true, "vmdk": true}

// fileVol is a parsed volname of a file-based storage.
type fileVol struct {
	Content api.ContentType
	VMID    api.VMID // images/rootdir only
	Name    string   // last path component
	Rel     string   // path relative to the storage base
	Format  string   // qcow2 raw vmdk subvol iso tgz ...
	Base    bool     // base-* template volume
	TopLvl  bool     // top-level adopted file
}

// parseFileVolname validates a volname of a dir/nfs/btrfs storage and
// returns where it lives. It never allows escaping the storage base.
func parseFileVolname(volname string) (fileVol, error) {
	bad := func(why string) (fileVol, error) {
		return fileVol{}, api.BadRequest("invalid volume name %q: %s", volname, why)
	}
	if volname == "" || strings.ContainsAny(volname, "\\\x00") || strings.HasPrefix(volname, "/") ||
		strings.Contains(volname, "//") || strings.HasSuffix(volname, "/") {
		return bad("malformed")
	}
	parts := strings.Split(volname, "/")
	for _, p := range parts {
		if p == "." || p == ".." {
			return bad("path traversal")
		}
	}
	switch len(parts) {
	case 1:
		name := parts[0]
		if !fileNameRe.MatchString(name) {
			return bad("bad file name")
		}
		v := fileVol{Name: name, Rel: name, TopLvl: true}
		switch ext := fileExt(name); {
		case ext == "iso":
			v.Content, v.Format = api.ContentISO, "iso"
		case formatFromExt(ext) != "":
			v.Content, v.Format = api.ContentImages, formatFromExt(ext)
		default:
			return bad("top-level files must be disk images or ISOs")
		}
		return v, nil
	case 2:
		dir, name := parts[0], parts[1]
		for ct, d := range contentDirs {
			if d.prefix != dir {
				continue
			}
			if !fileNameRe.MatchString(name) {
				return bad("bad file name")
			}
			v := fileVol{Content: ct, Name: name, Rel: d.dir + "/" + name, Format: fileExt(name)}
			if err := checkContentName(ct, name); err != nil {
				return bad(err.Error())
			}
			return v, nil
		}
		vmid, err := strconv.Atoi(dir)
		if err != nil || api.VMID(vmid) < api.MinVMID || api.VMID(vmid) > api.MaxVMID || strconv.Itoa(vmid) != dir {
			return bad("unknown prefix " + dir)
		}
		v := fileVol{VMID: api.VMID(vmid), Name: name, Rel: imagesDir + "/" + dir + "/" + name}
		if m := imageNameRe.FindStringSubmatch(name); m != nil {
			if m[2] != dir {
				return bad("vmid in file name does not match its directory")
			}
			v.Content, v.Format, v.Base = api.ContentImages, m[4], m[1] == "base"
			return v, nil
		}
		if m := subvolNameRe.FindStringSubmatch(name); m != nil {
			if m[2] != dir {
				return bad("vmid in name does not match its directory")
			}
			v.Content, v.Format, v.Base = api.ContentRootdir, "subvol", m[1] == "basevol"
			return v, nil
		}
		return bad("image names must be vm-<vmid>-<name>.<qcow2|raw|vmdk> or subvol-<vmid>-<name>")
	}
	return bad("too many path components")
}

// checkContentName enforces the file extensions per content type.
func checkContentName(ct api.ContentType, name string) error {
	l := strings.ToLower(name)
	switch ct {
	case api.ContentISO:
		if !strings.HasSuffix(l, ".iso") && !strings.HasSuffix(l, ".img") {
			return fmt.Errorf("iso files must end in .iso or .img")
		}
	case api.ContentVZTmpl:
		for _, s := range []string{".tar.gz", ".tar.xz", ".tar.zst", ".tgz", ".tar.bz2"} {
			if strings.HasSuffix(l, s) {
				return nil
			}
		}
		return fmt.Errorf("container templates must be .tar.{gz,xz,zst,bz2}")
	case api.ContentImport:
		for _, s := range []string{".qcow2", ".raw", ".img", ".vmdk", ".ova", ".ovf"} {
			if strings.HasSuffix(l, s) {
				return nil
			}
		}
		return fmt.Errorf("import files must be .qcow2, .raw, .img, .vmdk, .ova or .ovf")
	}
	return nil
}

func fileExt(name string) string {
	e := path.Ext(name)
	if e == "" {
		return ""
	}
	return strings.ToLower(e[1:])
}

// formatFromExt maps an image file extension to a qemu format name.
func formatFromExt(ext string) string {
	switch ext {
	case "qcow2":
		return "qcow2"
	case "raw", "img":
		return "raw"
	case "vmdk":
		return "vmdk"
	}
	return ""
}

// volnameFor builds the volname of a file in a content dir.
func volnameFor(ct api.ContentType, file string) (string, error) {
	d, ok := contentDirs[ct]
	if !ok {
		return "", api.BadRequest("content type %q has no file directory", ct)
	}
	if !fileNameRe.MatchString(file) {
		return "", api.BadRequest("invalid file name %q", file)
	}
	if err := checkContentName(ct, file); err != nil {
		return "", api.BadRequest("%v", err)
	}
	return d.prefix + "/" + file, nil
}

// diskIndex extracts n from "<prefix>-<vmid>-disk-<n>[.ext]" (-1 if no match).
func diskIndex(name string, vmid api.VMID) int {
	name = strings.TrimSuffix(name, path.Ext(name))
	for _, p := range []string{"vm", "base", "subvol", "basevol"} {
		pre := fmt.Sprintf("%s-%d-disk-", p, vmid)
		if strings.HasPrefix(name, pre) {
			if n, err := strconv.Atoi(name[len(pre):]); err == nil && n >= 0 {
				return n
			}
		}
	}
	return -1
}

// nextDiskIndex returns the lowest disk index not used by any name.
func nextDiskIndex(names []string, vmid api.VMID) int {
	used := map[int]bool{}
	for _, n := range names {
		if i := diskIndex(n, vmid); i >= 0 {
			used[i] = true
		}
	}
	for i := 0; ; i++ {
		if !used[i] {
			return i
		}
	}
}

// ParseSize parses "32G", "512M", "1T", "1048576" (bytes). Units are binary
// (K=1024); a trailing "B" or "iB" is accepted.
func ParseSize(s string) (int64, error) {
	s = strings.TrimSpace(s)
	t := strings.TrimSuffix(strings.TrimSuffix(strings.ToUpper(s), "IB"), "B")
	if t == "" {
		return 0, api.BadRequest("invalid size %q", s)
	}
	mult := int64(1)
	switch t[len(t)-1] {
	case 'K':
		mult = 1 << 10
	case 'M':
		mult = 1 << 20
	case 'G':
		mult = 1 << 30
	case 'T':
		mult = 1 << 40
	}
	if mult != 1 {
		t = t[:len(t)-1]
	}
	f, err := strconv.ParseFloat(t, 64)
	if err != nil || f <= 0 || f*float64(mult) > float64(1<<62) {
		return 0, api.BadRequest("invalid size %q", s)
	}
	return int64(f * float64(mult)), nil
}

func validSnapName(s string) error {
	if !snapNameRe.MatchString(s) {
		return api.BadRequest("invalid snapshot name %q", s)
	}
	return nil
}

// hasContent reports whether cfg allows content ct.
func hasContent(cfg *api.StorageConfig, ct api.ContentType) bool {
	for _, c := range cfg.Content {
		if c == ct {
			return true
		}
	}
	return false
}
