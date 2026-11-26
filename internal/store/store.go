// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

// Package store defines the replicated configuration store: a versioned
// document KV (think pmxcfs /etc/pve, but typed JSON documents).
//
// CONTRACT. Implementations:
//   - Memory (this package): tests and the skeleton.
//   - raft-backed (internal/cluster, WP-cluster): production, also for one node.
//
// Every write goes through Raft; on a single node Raft has one voter and
// commits locally. Reads are served from the local FSM copy (may lag the
// leader by milliseconds; use ReadBarrier when you need linearizable reads).
package store

import (
	"context"
	"fmt"
	"strings"
)

// Entry is a stored document.
type Entry struct {
	Key   string
	Value []byte // JSON
	// Revision is the store-wide revision of the last write to this key.
	// It is also the basis of the API "digest".
	Revision uint64
}

type EventType int

const (
	EventPut EventType = iota
	EventDelete
)

type Event struct {
	Type  EventType
	Entry Entry
}

// AnyRevision disables the compare-and-swap check in Put/Delete.
const AnyRevision = ^uint64(0)

// MustNotExist as expectRev makes Put fail if the key exists (create).
const MustNotExist uint64 = 0

type Store interface {
	Get(ctx context.Context, key string) (Entry, error) // api.NotFound if missing
	List(ctx context.Context, prefix string) ([]Entry, error)
	// Put writes value if the key's current revision equals expectRev
	// (MustNotExist for create, AnyRevision to skip the check). Returns the
	// new revision; *api.Error CodeConflict on mismatch, CodeNoQuorum when
	// the cluster can't commit.
	Put(ctx context.Context, key string, value []byte, expectRev uint64) (uint64, error)
	Delete(ctx context.Context, key string, expectRev uint64) error
	// Txn applies all ops atomically (all CAS checks must pass).
	Txn(ctx context.Context, ops []Op) (uint64, error)
	// Watch streams changes under prefix until ctx is done.
	Watch(ctx context.Context, prefix string) (<-chan Event, error)
	// ReadBarrier waits until the local copy has applied everything the
	// leader committed before the call.
	ReadBarrier(ctx context.Context) error
}

type Op struct {
	Key       string
	Value     []byte // nil = delete
	ExpectRev uint64
}

// ---------------------------------------------------------------- key layout
//
// Ownership (who may write under a prefix) is listed in docs/WORKPLAN.md.

const (
	PrefixCluster  = "/cluster/"
	PrefixGuests   = "/guests/"
	PrefixStorage  = "/storage/"
	PrefixNetwork  = "/network/"
	PrefixFirewall = "/firewall/"
	PrefixAccess   = "/access/"
	PrefixBackup   = "/backup/"
	PrefixCA       = "/ca/"
	PrefixAdopt    = "/adopt/"
)

const (
	KeyClusterInfo    = "/cluster/info"    // {cluster_id, name, created_at}
	KeyClusterOptions = "/cluster/options" // datacenter options
	KeyACL            = "/access/acl"      // []api.ACLEntry, single document
	KeyAuthKeys       = "/access/authkeys" // ticket HMAC keys (current + previous)
	KeyCACert         = "/ca/cert"         // cluster CA certificate (PEM)
	KeyCAKey          = "/ca/key"          // cluster CA private key (PEM); see security model
)

func KeyClusterNode(node string) string   { return "/cluster/nodes/" + node }
func KeyClusterRejected(id string) string { return "/cluster/rejected/" + id }
func KeyVMIDIndex(vmid int) string        { return fmt.Sprintf("/cluster/vmids/%d", vmid) }
func KeyVM(vmid int) string               { return fmt.Sprintf("/guests/qemu/%d/config", vmid) }
func KeyVMPending(vmid int) string        { return fmt.Sprintf("/guests/qemu/%d/pending", vmid) }
func KeyVMBaseXML(vmid int) string        { return fmt.Sprintf("/guests/qemu/%d/basexml", vmid) }
func KeyVMSnapshot(vmid int, n string) string {
	return fmt.Sprintf("/guests/qemu/%d/snapshots/%s", vmid, n)
}
func KeyCT(vmid int) string        { return fmt.Sprintf("/guests/lxc/%d/config", vmid) }
func KeyCTPending(vmid int) string { return fmt.Sprintf("/guests/lxc/%d/pending", vmid) }
func KeyCTSnapshot(vmid int, n string) string {
	return fmt.Sprintf("/guests/lxc/%d/snapshots/%s", vmid, n)
}
func KeyStorage(id string) string              { return "/storage/" + id }
func KeyNetwork(node, id string) string        { return "/network/" + node + "/" + id }
func KeyNetworkBaseXML(node, id string) string { return "/network/" + node + "/" + id + "/basexml" }
func KeyFirewallCluster() string               { return "/firewall/cluster" }
func KeyFirewallNode(node string) string       { return "/firewall/nodes/" + node }
func KeyFirewallGuest(vmid int) string         { return fmt.Sprintf("/firewall/guests/%d", vmid) }
func KeyUser(userid string) string             { return "/access/users/" + userid }
func KeyGroup(id string) string                { return "/access/groups/" + id }
func KeyRole(id string) string                 { return "/access/roles/" + id }
func KeyToken(userid, tokenid string) string   { return "/access/tokens/" + userid + "/" + tokenid }
func KeyPool(id string) string                 { return "/access/pools/" + id }
func KeyBackupJob(id string) string            { return "/backup/jobs/" + id }

// KeyBackupJobState is the scheduler state (api.BackupJobState) of a job
// on one node; KeyNotifications the api.NotificationTarget (cluster-wide).
func KeyBackupJobState(node, id string) string { return "/backup/state/" + node + "/" + id }

const KeyNotifications = "/backup/notifications"

// KeyAdoptRecord is WP-migrate's record of what one adoption created (kind
// "vm" with the VMID as name, or "network"); release reads it to undo
// exactly that.
func KeyAdoptRecord(node, kind, name string) string {
	return "/adopt/" + node + "/" + kind + "/" + name
}

// ValidKey rejects keys that would break prefix semantics.
func ValidKey(k string) bool {
	return strings.HasPrefix(k, "/") && !strings.Contains(k, "//") && !strings.HasSuffix(k, "/") && !strings.Contains(k, "..")
}
