// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package storage

import (
	"context"
	"os"
	"path/filepath"

	"archmox.dev/archmox/internal/api"
)

// metaPath is the base of a volume's sidecar files (.notes, .protected).
func (p *filePlugin) metaPath(cfg *api.StorageConfig, v fileVol) string {
	if p.btrfs() && !v.TopLvl {
		switch v.Content {
		case api.ContentImages:
			return btrfsImageDir(basePath(cfg), v)
		case api.ContentRootdir:
			return filepath.Join(basePath(cfg), v.Rel)
		}
	}
	return p.volPath(cfg, v)
}

// SetAttrs updates the notes and protection sidecars of a volume.
func (p *filePlugin) SetAttrs(cfg *api.StorageConfig, volname string, notes *string, protected *bool) (bool, error) {
	v, err := p.parse(cfg, volname)
	if err != nil {
		return false, err
	}
	if _, err := os.Lstat(p.volPath(cfg, v)); err != nil {
		return false, api.NotFound("volume %s:%s not found", cfg.ID, volname)
	}
	meta := p.metaPath(cfg, v)
	changed := false
	if notes != nil {
		old, _ := os.ReadFile(meta + ".notes")
		if string(old) != *notes {
			changed = true
			if *notes == "" {
				err = os.Remove(meta + ".notes")
			} else {
				err = os.WriteFile(meta+".notes", []byte(*notes), 0o644)
			}
			if err != nil {
				return false, err
			}
		}
	}
	if protected != nil && *protected != isProtected(meta) {
		changed = true
		if *protected {
			err = createExcl(meta+".protected", false)
		} else {
			err = os.Remove(meta + ".protected")
		}
		if err != nil {
			return false, err
		}
	}
	return changed, nil
}

// SetVolumeAttrs sets the notes and protection flag of a volume (file
// storages only).
func (m *LocalManager) SetVolumeAttrs(ctx context.Context, volid string, notes *string, protected *bool) (bool, error) {
	cfg, p, vn, err := m.resolveVol(ctx, volid)
	if err != nil {
		return false, err
	}
	fp, ok := p.(*filePlugin)
	if !ok {
		return false, api.NotSupported("notes and protection are not supported on %s storage", cfg.Type)
	}
	return fp.SetAttrs(cfg, vn, notes, protected)
}
