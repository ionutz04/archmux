// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package storage

import (
	"context"
	"os"

	"archmox.dev/archmox/internal/api"
)

// zfsPoolPlugin is a placeholder for the optional zfspool type. It is
// registered only when /usr/bin/zfs exists (zfs-utils from the AUR) so
// definitions can be stored and shown; volume operations are not
// implemented yet and return not_supported.
type zfsPoolPlugin struct{}

func init() {
	if _, err := os.Stat("/usr/bin/zfs"); err == nil {
		RegisterPlugin(zfsPoolPlugin{})
	}
}

var errZFS = api.NotSupported("zfspool storage is not implemented yet")

func (zfsPoolPlugin) Type() api.StorageType { return api.StorageZFSPool }

func (zfsPoolPlugin) Validate(cfg *api.StorageConfig) error {
	if cfg.Pool == "" {
		return api.Validation(map[string]string{"pool": "required"})
	}
	return nil
}

func (zfsPoolPlugin) Activate(context.Context, *api.StorageConfig) error   { return nil }
func (zfsPoolPlugin) Deactivate(context.Context, *api.StorageConfig) error { return nil }

func (zfsPoolPlugin) Status(_ context.Context, cfg *api.StorageConfig) (api.StorageStatus, error) {
	return api.StorageStatus{Storage: cfg.ID, Type: cfg.Type, Content: cfg.Content, Enabled: !cfg.Disabled, Error: errZFS.Detail}, nil
}

func (zfsPoolPlugin) List(context.Context, *api.StorageConfig, api.ContentType, api.VMID) ([]api.Volume, error) {
	return []api.Volume{}, nil
}

func (zfsPoolPlugin) Info(context.Context, *api.StorageConfig, string) (api.Volume, error) {
	return api.Volume{}, errZFS
}

func (zfsPoolPlugin) Alloc(context.Context, *api.StorageConfig, api.VMID, string, int64, string) (string, error) {
	return "", errZFS
}
func (zfsPoolPlugin) Free(context.Context, *api.StorageConfig, string) error { return errZFS }
func (zfsPoolPlugin) Path(context.Context, *api.StorageConfig, string) (string, string, error) {
	return "", "", errZFS
}
func (zfsPoolPlugin) Resize(context.Context, *api.StorageConfig, string, int64) error { return errZFS }
func (zfsPoolPlugin) Snapshot(context.Context, *api.StorageConfig, string, string) error {
	return errZFS
}
func (zfsPoolPlugin) SnapshotRollback(context.Context, *api.StorageConfig, string, string) error {
	return errZFS
}
func (zfsPoolPlugin) SnapshotDelete(context.Context, *api.StorageConfig, string, string) error {
	return errZFS
}
func (zfsPoolPlugin) Clone(context.Context, *api.StorageConfig, string, api.VMID, bool) (string, error) {
	return "", errZFS
}
func (zfsPoolPlugin) Features(*api.StorageConfig, string) Features { return Features{} }
