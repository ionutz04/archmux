// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

// Package hypervisor is the consumer contract for the VM layer: what the
// adoption (WP-migrate) and backup (WP-backup) modules may call. The
// implementation lives in internal/vm (WP-vm) on top of go-libvirt, with a
// QMP side channel in internal/qmp. WP-vm may add methods; removing or
// changing one needs the consumers' agreement (docs/WORKPLAN.md).
package hypervisor

import (
	"context"
	"time"

	"archmox.dev/archmox/internal/api"
)

// MetadataNS is the XML namespace of the archmox element written into every
// managed domain's <metadata>:
//
//	<archmox:guest xmlns:archmox="https://archmox.dev/xmlns/guest/1">
//	  <archmox:vmid>100</archmox:vmid>
//	  <archmox:node>omarchyhq</archmox:node>
//	  <archmox:cluster>CLUSTER-UUID</archmox:cluster>
//	</archmox:guest>
const MetadataNS = "https://archmox.dev/xmlns/guest/1"

// DomainInfo describes a libvirt domain, managed or not.
type DomainInfo struct {
	Name       string          `json:"name"`
	UUID       string          `json:"uuid"`
	State      api.GuestStatus `json:"state"`
	Persistent bool            `json:"persistent"`
	Autostart  bool            `json:"autostart"`
	VMID       api.VMID        `json:"vmid,omitempty"` // 0 = no archmox metadata
}

type Driver interface {
	// Domains lists all libvirt domains on this node.
	Domains(ctx context.Context) ([]DomainInfo, error)
	// DomainXML returns the live XML (inactive=false) or the persistent
	// definition (inactive=true, VIR_DOMAIN_XML_INACTIVE|SECURE).
	DomainXML(ctx context.Context, name string, inactive bool) (string, error)
	// ParseXML converts domain XML to an archmox config (best effort). The
	// returned notes list elements the model does not cover; those are
	// preserved through the base XML, never dropped.
	ParseXML(xml string) (cfg *api.VMConfig, notes []string, err error)
	// SetMetadata writes the archmox <metadata> element to the persistent
	// and (if running) live definition. No restart, no device change.
	SetMetadata(ctx context.Context, name string, vmid api.VMID) error
	RemoveMetadata(ctx context.Context, name string) error
	SetAutostart(ctx context.Context, name string, on bool) error

	Status(ctx context.Context, vmid api.VMID) (api.VMStatus, error)
	Start(ctx context.Context, vmid api.VMID) error
	Shutdown(ctx context.Context, vmid api.VMID, timeout time.Duration, forceStop bool) error
	Stop(ctx context.Context, vmid api.VMID) error
	Suspend(ctx context.Context, vmid api.VMID) error
	Resume(ctx context.Context, vmid api.VMID) error

	// Guest agent helpers (backup consistency).
	AgentPing(ctx context.Context, vmid api.VMID) error
	FSFreeze(ctx context.Context, vmid api.VMID) error
	FSThaw(ctx context.Context, vmid api.VMID) error

	// QEMUNeedsRestart reports whether the running QEMU binary was replaced
	// on disk (/proc/<pid>/exe ends in " (deleted)").
	QEMUNeedsRestart(ctx context.Context, vmid api.VMID) (bool, error)
}
