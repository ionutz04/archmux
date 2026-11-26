// Package tasks runs long operations asynchronously with a UPID, a
// persistent log and abort support. Owned by WP-core.
//
// CONTRACT for all modules: any operation that can take more than ~1s, or
// that changes guest/host state (start, stop, create, clone, apply), runs as
// a task. The HTTP handler returns api.TaskRef with 202 Accepted.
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
	User string // principal ID (auth.Principal.ID())
	// Lock, if set, acquires the guest lock (api.Lock*) on VMID for the
	// task duration; the task fails fast with api.CodeLocked if held.
	Lock string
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

type ListFilter struct {
	Type    string
	VMID    string
	User    string
	Running *bool
	Since   int64 // unix seconds
	Limit   int
	Start   int
}

type Manager interface {
	Start(ctx context.Context, spec Spec, fn WorkerFunc) (api.UPID, error)
	Get(ctx context.Context, upid api.UPID) (api.Task, error)
	List(ctx context.Context, f ListFilter) ([]api.Task, int, error)
	// Log returns lines [start, start+limit) and the total line count.
	Log(ctx context.Context, upid api.UPID, start, limit int) ([]api.TaskLogLine, int, error)
	Stop(ctx context.Context, upid api.UPID) error
	// Wait blocks until the task ends (used by CLI-style synchronous calls and tests).
	Wait(ctx context.Context, upid api.UPID) (api.Task, error)
}
