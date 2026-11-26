// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

// Package tasks runs long operations asynchronously with a UPID, a
// persistent log and abort support. Owned by WP-core.
//
// CONTRACT for all modules: any operation that can take more than ~1s, or
// that changes guest/host state (start, stop, create, clone, apply), runs as
// a task. The HTTP handler returns api.TaskRef with 202 Accepted.
//
// Implementation: LocalManager (Open/Close) in manager.go. Tests of other
// packages can use the real one: tasks.Open(tasks.Options{Dir: t.TempDir(),
// Node: "n1", Store: store.NewMemory()}).
//
// Persistence: task index in /var/lib/archmox/tasks/index.db, logs in
// /var/lib/archmox/tasks/<last hex digit of seq>/<UPID>.log. Tasks are node-local
// and are read on other nodes through API forwarding.
package tasks

import (
	"context"

	"archmox.dev/archmox/internal/api"
)

// Spec describes a task to start.
type Spec struct {
	Type string // qmstart, qmstop, qmshutdown, qmcreate, qmdestroy, qmclone, qmsnapshot, qmmove, qmresize,
	// vzstart, vzcreate, ..., adopt, netapply, storage-download, apply, backup, restore, clusterjoin
	ID   string // object id (vmid, storage id, network id)
	User string // principal ID (auth.Principal.ID()); default "root@pam"
	// Type, ID and User become UPID fields and must not contain ':' or '/'.
	// Lock, if set, acquires the guest lock (api.Lock*) on VMID for the
	// task duration; Start fails fast with api.CodeLocked if held.
	// The lock is the "lock" field of the guest's config document
	// (store.KeyVM, else store.KeyCT), set and cleared by CAS writes.
	// Workers that rewrite the config must keep the field. It is cleared
	// at task end only if it still holds this value. With api.LockCreate
	// and no config document yet, no lock is taken (the creating module
	// writes the config itself). A daemon crash leaves the lock set
	// (Proxmox semantics; `unlock` clears it).
	Lock string
	// VMID is the guest for Lock. If ID is empty it defaults to VMID.
	VMID api.VMID
}

// Logger is passed to the worker. Each Printf call becomes one log line.
type Logger interface {
	Printf(format string, args ...any)
	// Progress reports 0..1 completion (optional).
	Progress(fraction float64)
}

// WorkerFunc does the work. ctx is cancelled when the task is aborted
// (DELETE /nodes/{node}/tasks/{upid}) or the daemon shuts down. Returning
// nil marks the task "ok"; an error marks it "error" with err.Error() as
// exit status.
type WorkerFunc func(ctx context.Context, log Logger) error

// ListFilter selects tasks for List. Zero values match everything.
type ListFilter struct {
	Type    string
	VMID    string // matches Task.ID
	User    string
	Running *bool
	Since   int64 // unix seconds
	Limit   int   // <= 0: no limit
	Start   int   // offset into the newest-first list
}

type Manager interface {
	Start(ctx context.Context, spec Spec, fn WorkerFunc) (api.UPID, error)
	Get(ctx context.Context, upid api.UPID) (api.Task, error)
	List(ctx context.Context, f ListFilter) ([]api.Task, int, error)
	// Log returns lines [start, start+limit) and the total line count
	// (limit <= 0: all lines from start). The last line of a finished task
	// is "TASK OK", "TASK ABORTED" or "TASK ERROR: <exitstatus>".
	Log(ctx context.Context, upid api.UPID, start, limit int) ([]api.TaskLogLine, int, error)
	// Stop aborts a running task (ctx cancel; final status "stopped").
	// Stopping a finished task is a no-op; an unknown UPID is not_found.
	Stop(ctx context.Context, upid api.UPID) error
	// Wait blocks until the task ends (used by CLI-style synchronous calls and tests).
	Wait(ctx context.Context, upid api.UPID) (api.Task, error)
}
