// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package tasks

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	bolt "go.etcd.io/bbolt"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/events"
	"archmox.dev/archmox/internal/store"
)

// Exit statuses and log markers written by the manager.
const (
	ExitOK             = "OK"
	ExitAborted        = "aborted"
	ExitDaemonRestart  = "daemon restarted"
	ExitDaemonShutdown = "daemon shutdown"
)

// Event types published on the bus (Data = api.Task JSON, ID = UPID).
const (
	EventTaskStart = "task.start"
	EventTaskEnd   = "task.end"
)

var (
	bucketTasks = []byte("tasks")
	bucketMeta  = []byte("meta")
	keySeq      = []byte("seq")
)

// Options configures a LocalManager.
type Options struct {
	// Dir holds index.db and the log files (<state_dir>/tasks).
	Dir  string
	Node string
	// MaxWorkers bounds concurrently running workers; further tasks are
	// "running" but wait for a slot (their log says so). Default 8.
	MaxWorkers int
	// KeepFor removes finished tasks (index entry and log) older than this.
	// 0 keeps them forever.
	KeepFor time.Duration
	// Store is used for guest locks (Spec.Lock). May be nil if no task uses locks.
	Store store.Store
	// Events receives task.start / task.end. May be nil.
	Events events.Bus
	Log    *slog.Logger
	// Now is the clock (tests). Default time.Now.
	Now func() time.Time
}

// LocalManager is the node-local Manager: a bbolt index plus one plain log
// file per task. Create it with Open and release it with Close.
type LocalManager struct {
	opts Options
	db   *bolt.DB
	sem  chan struct{}

	base    context.Context // parent of every worker context
	stopAll context.CancelFunc
	wg      sync.WaitGroup

	mu      sync.Mutex
	seq     uint32
	closed  bool
	running map[api.UPID]*runningTask
}

type runningTask struct {
	mu      sync.Mutex
	task    api.Task
	cancel  context.CancelFunc
	done    chan struct{}
	aborted bool
	logf    *os.File
	lines   int
	lockKey string
}

var _ Manager = (*LocalManager)(nil)

// Open opens (creating if needed) the task index under opts.Dir. Tasks the
// index still lists as running are from a previous daemon process: they are
// marked error "daemon restarted".
func Open(opts Options) (*LocalManager, error) {
	if opts.Dir == "" || opts.Node == "" {
		return nil, errors.New("tasks: Dir and Node are required")
	}
	if opts.MaxWorkers <= 0 {
		opts.MaxWorkers = 8
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Log == nil {
		opts.Log = slog.Default()
	}
	if err := os.MkdirAll(opts.Dir, 0o750); err != nil {
		return nil, err
	}
	db, err := bolt.Open(filepath.Join(opts.Dir, "index.db"), 0o640, &bolt.Options{Timeout: 2 * time.Second})
	if err != nil {
		return nil, fmt.Errorf("tasks: open index: %w", err)
	}
	m := &LocalManager{
		opts:    opts,
		db:      db,
		sem:     make(chan struct{}, opts.MaxWorkers),
		running: map[api.UPID]*runningTask{},
	}
	m.base, m.stopAll = context.WithCancel(context.Background())
	if err := m.recover(); err != nil {
		db.Close()
		return nil, err
	}
	if _, err := m.Prune(); err != nil {
		opts.Log.Warn("task prune failed", "err", err)
	}
	if opts.KeepFor > 0 {
		m.wg.Add(1)
		go m.pruneLoop()
	}
	return m, nil
}

// recover loads the sequence counter and fails tasks left running.
func (m *LocalManager) recover() error {
	now := m.opts.Now().UTC()
	var stale []api.Task
	err := m.db.Update(func(tx *bolt.Tx) error {
		b, err := tx.CreateBucketIfNotExists(bucketTasks)
		if err != nil {
			return err
		}
		meta, err := tx.CreateBucketIfNotExists(bucketMeta)
		if err != nil {
			return err
		}
		if v := meta.Get(keySeq); len(v) > 0 {
			var s uint32
			if _, err := fmt.Sscanf(string(v), "%d", &s); err == nil {
				m.seq = s
			}
		}
		return b.ForEach(func(k, v []byte) error {
			var t api.Task
			if json.Unmarshal(v, &t) != nil || t.Status != api.TaskRunning {
				return nil
			}
			t.Status = api.TaskError
			t.ExitStatus = ExitDaemonRestart
			t.EndTime = &now
			stale = append(stale, t)
			js, _ := json.Marshal(t)
			return b.Put(k, js)
		})
	})
	if err != nil {
		return fmt.Errorf("tasks: recover index: %w", err)
	}
	for _, t := range stale {
		m.appendFinal(t)
		m.opts.Log.Warn("task was running when the daemon stopped", "upid", t.UPID)
	}
	return nil
}

func (m *LocalManager) appendFinal(t api.Task) {
	p := m.logPath(t.UPID)
	_ = os.MkdirAll(filepath.Dir(p), 0o750)
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o640)
	if err != nil {
		return
	}
	defer f.Close()
	fmt.Fprintln(f, finalLine(t))
}

func finalLine(t api.Task) string {
	switch t.Status {
	case api.TaskOK:
		return "TASK OK"
	case api.TaskStopped:
		return "TASK ABORTED"
	default:
		return "TASK ERROR: " + t.ExitStatus
	}
}

// logPath is <Dir>/<last hex digit of seq>/<UPID>.log.
func (m *LocalManager) logPath(u api.UPID) string {
	sub := "0"
	if p, err := api.ParseUPID(u); err == nil {
		sub = fmt.Sprintf("%X", p.Seq&0xF)
	}
	return filepath.Join(m.opts.Dir, sub, string(u)+".log")
}

func validField(name, v string) error {
	if strings.ContainsAny(v, ":/\n\r\x00") {
		return api.BadRequest("task %s %q must not contain ':', '/' or control characters", name, v)
	}
	return nil
}

// Start creates the task, acquires the guest lock if requested and runs fn
// in the background. ctx is used only for the lock acquisition; the worker
// gets a context that ends on Stop or Close.
func (m *LocalManager) Start(ctx context.Context, spec Spec, fn WorkerFunc) (api.UPID, error) {
	if spec.Type == "" {
		return "", api.BadRequest("task type required")
	}
	if spec.User == "" {
		spec.User = "root@pam"
	}
	if spec.ID == "" && spec.VMID != 0 {
		spec.ID = spec.VMID.String()
	}
	for _, f := range [][2]string{{"type", spec.Type}, {"id", spec.ID}, {"user", spec.User}} {
		if err := validField(f[0], f[1]); err != nil {
			return "", err
		}
	}
	if fn == nil {
		return "", api.BadRequest("task worker required")
	}
	m.mu.Lock()
	closed := m.closed
	m.mu.Unlock()
	if closed {
		return "", api.Unavailable("task manager is shutting down")
	}

	var lockKey string
	if spec.Lock != "" {
		k, err := m.acquireLock(ctx, spec.VMID, spec.Lock)
		if err != nil {
			return "", err
		}
		lockKey = k
	}

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		m.releaseLock(lockKey, spec.Lock)
		return "", api.Unavailable("task manager is shutting down")
	}
	m.seq++
	seq := m.seq
	now := m.opts.Now().UTC()
	t := api.Task{
		UPID:      api.FormatUPID(m.opts.Node, now, seq, spec.Type, spec.ID, spec.User),
		Node:      m.opts.Node,
		Type:      spec.Type,
		ID:        spec.ID,
		User:      spec.User,
		StartTime: now.Truncate(time.Second),
		Status:    api.TaskRunning,
	}
	rt := &runningTask{task: t, done: make(chan struct{}), lockKey: lockKey}
	err := m.startLocked(rt, seq)
	if err != nil {
		m.seq--
		m.mu.Unlock()
		m.releaseLock(lockKey, spec.Lock)
		return "", err
	}
	wctx, cancel := context.WithCancel(m.base)
	rt.cancel = cancel
	m.running[t.UPID] = rt
	m.wg.Add(1)
	m.mu.Unlock()

	m.publish(EventTaskStart, t)
	go m.run(wctx, rt, spec.Lock, fn)
	return t.UPID, nil
}

// startLocked creates the log file and persists the index entry. m.mu held.
func (m *LocalManager) startLocked(rt *runningTask, seq uint32) error {
	p := m.logPath(rt.task.UPID)
	if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
		return err
	}
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_APPEND|os.O_CREATE|os.O_TRUNC, 0o640)
	if err != nil {
		return err
	}
	js, _ := json.Marshal(rt.task)
	err = m.db.Update(func(tx *bolt.Tx) error {
		if err := tx.Bucket(bucketMeta).Put(keySeq, []byte(fmt.Sprintf("%d", seq))); err != nil {
			return err
		}
		return tx.Bucket(bucketTasks).Put([]byte(rt.task.UPID), js)
	})
	if err != nil {
		f.Close()
		os.Remove(p)
		return err
	}
	rt.logf = f
	return nil
}

func (m *LocalManager) run(ctx context.Context, rt *runningTask, lock string, fn WorkerFunc) {
	defer m.wg.Done()
	lg := &taskLogger{rt: rt}
	var err error
	select {
	case m.sem <- struct{}{}:
	default:
		lg.Printf("waiting for a free worker slot (tasks.max_workers=%d)", cap(m.sem))
		select {
		case m.sem <- struct{}{}:
		case <-ctx.Done():
			err = ctx.Err()
		}
	}
	if err == nil {
		err = callWorker(ctx, fn, lg)
		<-m.sem
	}

	rt.mu.Lock()
	now := m.opts.Now().UTC()
	t := rt.task
	t.EndTime = &now
	switch {
	case rt.aborted:
		t.Status, t.ExitStatus = api.TaskStopped, ExitAborted
	case err == nil:
		t.Status, t.ExitStatus = api.TaskOK, ExitOK
	case m.base.Err() != nil:
		t.Status, t.ExitStatus = api.TaskError, ExitDaemonShutdown
	default:
		t.Status, t.ExitStatus = api.TaskError, oneLine(err.Error())
	}
	if t.Status == api.TaskOK {
		t.Progress = 1
	}
	rt.mu.Unlock()

	if err != nil && t.Status != api.TaskError {
		lg.Printf("%s", err.Error())
	}
	m.releaseLock(rt.lockKey, lock)
	lg.line(finalLine(t))

	js, _ := json.Marshal(t)
	if dberr := m.db.Update(func(tx *bolt.Tx) error {
		return tx.Bucket(bucketTasks).Put([]byte(t.UPID), js)
	}); dberr != nil {
		m.opts.Log.Error("task index update failed", "upid", t.UPID, "err", dberr)
	}

	rt.mu.Lock()
	rt.task = t
	rt.logf.Close()
	rt.mu.Unlock()
	m.mu.Lock()
	delete(m.running, t.UPID)
	m.mu.Unlock()
	rt.cancel()
	close(rt.done)
	m.publish(EventTaskEnd, t)
}

func callWorker(ctx context.Context, fn WorkerFunc, lg Logger) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic: %v", r)
		}
	}()
	return fn(ctx, lg)
}

func oneLine(s string) string {
	s = strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(s, "\r", ""), "\n", "; "))
	if s == "" {
		return "error"
	}
	return s
}

func (m *LocalManager) publish(typ string, t api.Task) {
	if m.opts.Events == nil {
		return
	}
	js, _ := json.Marshal(t)
	m.opts.Events.Publish(api.Event{Type: typ, Node: t.Node, ID: string(t.UPID), Data: js})
}

// taskLogger writes worker output to the task log, one line per Printf line.
type taskLogger struct{ rt *runningTask }

func (l *taskLogger) Printf(format string, args ...any) {
	s := strings.ReplaceAll(fmt.Sprintf(format, args...), "\r", "")
	s = strings.TrimSuffix(s, "\n")
	for _, ln := range strings.Split(s, "\n") {
		l.line(ln)
	}
}

func (l *taskLogger) line(s string) {
	l.rt.mu.Lock()
	defer l.rt.mu.Unlock()
	if _, err := l.rt.logf.WriteString(s + "\n"); err == nil {
		l.rt.lines++
	}
}

func (l *taskLogger) Progress(f float64) {
	if f < 0 {
		f = 0
	} else if f > 1 {
		f = 1
	}
	l.rt.mu.Lock()
	l.rt.task.Progress = f
	l.rt.mu.Unlock()
}

// Get returns a task by UPID.
func (m *LocalManager) Get(_ context.Context, upid api.UPID) (api.Task, error) {
	if _, err := api.ParseUPID(upid); err != nil {
		return api.Task{}, err
	}
	m.mu.Lock()
	rt := m.running[upid]
	m.mu.Unlock()
	if rt != nil {
		rt.mu.Lock()
		defer rt.mu.Unlock()
		return rt.task, nil
	}
	var t api.Task
	err := m.db.View(func(tx *bolt.Tx) error {
		v := tx.Bucket(bucketTasks).Get([]byte(upid))
		if v == nil {
			return api.NotFound("task %s not found", upid)
		}
		return json.Unmarshal(v, &t)
	})
	return t, err
}

// List returns matching tasks, newest first, plus the total match count
// before Start/Limit are applied. Limit <= 0 means no limit.
func (m *LocalManager) List(_ context.Context, f ListFilter) ([]api.Task, int, error) {
	m.mu.Lock()
	live := make(map[api.UPID]api.Task, len(m.running))
	for u, rt := range m.running {
		rt.mu.Lock()
		live[u] = rt.task
		rt.mu.Unlock()
	}
	m.mu.Unlock()

	var all []api.Task
	err := m.db.View(func(tx *bolt.Tx) error {
		c := tx.Bucket(bucketTasks).Cursor()
		for k, v := c.Last(); k != nil; k, v = c.Prev() {
			var t api.Task
			if err := json.Unmarshal(v, &t); err != nil {
				continue
			}
			if lt, ok := live[t.UPID]; ok {
				t = lt
			}
			if matches(t, f) {
				all = append(all, t)
			}
		}
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	// UPIDs sort by start time within a node, but the hex start can roll
	// over in width; sort explicitly by (start, upid) descending to be safe.
	sortNewestFirst(all)
	total := len(all)
	start := max(f.Start, 0)
	if start > total {
		start = total
	}
	end := total
	if f.Limit > 0 && start+f.Limit < end {
		end = start + f.Limit
	}
	return all[start:end], total, nil
}

func matches(t api.Task, f ListFilter) bool {
	if f.Type != "" && t.Type != f.Type {
		return false
	}
	if f.VMID != "" && t.ID != f.VMID {
		return false
	}
	if f.User != "" && t.User != f.User {
		return false
	}
	if f.Running != nil && (t.Status == api.TaskRunning) != *f.Running {
		return false
	}
	if f.Since > 0 && t.StartTime.Unix() < f.Since {
		return false
	}
	return true
}

// Log returns lines [start, start+limit) and the total line count.
// limit <= 0 returns everything from start.
func (m *LocalManager) Log(ctx context.Context, upid api.UPID, start, limit int) ([]api.TaskLogLine, int, error) {
	if _, err := m.Get(ctx, upid); err != nil {
		return nil, 0, err
	}
	f, err := os.Open(m.logPath(upid))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []api.TaskLogLine{}, 0, nil
		}
		return nil, 0, err
	}
	defer f.Close()
	start = max(start, 0)
	out := []api.TaskLogLine{}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 4<<20)
	n := 0
	for sc.Scan() {
		if n >= start && (limit <= 0 || len(out) < limit) {
			out = append(out, api.TaskLogLine{N: n, T: sc.Text()})
		}
		n++
	}
	return out, n, sc.Err()
}

// Stop requests an abort: the worker context is cancelled and the task ends
// as "stopped" once the worker returns. Stopping a finished task is a no-op.
func (m *LocalManager) Stop(ctx context.Context, upid api.UPID) error {
	m.mu.Lock()
	rt := m.running[upid]
	m.mu.Unlock()
	if rt == nil {
		_, err := m.Get(ctx, upid)
		return err
	}
	rt.mu.Lock()
	rt.aborted = true
	rt.mu.Unlock()
	(&taskLogger{rt: rt}).line("received abort request")
	rt.cancel()
	return nil
}

// Wait blocks until the task ends or ctx is done.
func (m *LocalManager) Wait(ctx context.Context, upid api.UPID) (api.Task, error) {
	m.mu.Lock()
	rt := m.running[upid]
	m.mu.Unlock()
	if rt != nil {
		select {
		case <-rt.done:
			rt.mu.Lock()
			defer rt.mu.Unlock()
			return rt.task, nil
		case <-ctx.Done():
			return api.Task{}, ctx.Err()
		}
	}
	return m.Get(ctx, upid)
}

// Prune removes finished tasks older than KeepFor. It returns the number removed.
func (m *LocalManager) Prune() (int, error) {
	if m.opts.KeepFor <= 0 {
		return 0, nil
	}
	cutoff := m.opts.Now().Add(-m.opts.KeepFor)
	var gone []api.UPID
	err := m.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketTasks)
		c := b.Cursor()
		for k, v := c.First(); k != nil; k, v = c.Next() {
			var t api.Task
			if json.Unmarshal(v, &t) != nil || t.EndTime == nil || !t.EndTime.Before(cutoff) {
				continue
			}
			if err := c.Delete(); err != nil {
				return err
			}
			gone = append(gone, t.UPID)
		}
		return nil
	})
	for _, u := range gone {
		os.Remove(m.logPath(u))
	}
	return len(gone), err
}

func (m *LocalManager) pruneLoop() {
	defer m.wg.Done()
	tk := time.NewTicker(time.Hour)
	defer tk.Stop()
	for {
		select {
		case <-m.base.Done():
			return
		case <-tk.C:
			if _, err := m.Prune(); err != nil {
				m.opts.Log.Warn("task prune failed", "err", err)
			}
		}
	}
}

// Close cancels all running workers, waits for them until ctx is done and
// closes the index. Tasks whose worker has not returned by then stay
// "running" in the index and become "daemon restarted" on the next Open.
func (m *LocalManager) Close(ctx context.Context) error {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil
	}
	m.closed = true
	m.mu.Unlock()
	m.stopAll()
	done := make(chan struct{})
	go func() { m.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
		m.opts.Log.Warn("tasks still running at shutdown")
	}
	return m.db.Close()
}

// ---------------------------------------------------------------- guest locks

const lockRetries = 5

// guestKey finds the config document of a guest (VM first, then CT).
func (m *LocalManager) guestKey(ctx context.Context, vmid api.VMID) (string, store.Entry, error) {
	for _, k := range []string{store.KeyVM(int(vmid)), store.KeyCT(int(vmid))} {
		e, err := m.opts.Store.Get(ctx, k)
		if err == nil {
			return k, e, nil
		}
		if !api.IsCode(err, api.CodeNotFound) {
			return "", store.Entry{}, err
		}
	}
	return "", store.Entry{}, api.NotFound("guest %d not found", vmid)
}

// acquireLock sets "lock" in the guest's config document by CAS. It
// returns the locked key, or "" when lock is api.LockCreate and the guest
// config does not exist yet (the creating module writes it).
func (m *LocalManager) acquireLock(ctx context.Context, vmid api.VMID, lock string) (string, error) {
	if vmid == 0 {
		return "", api.BadRequest("task lock %q needs a VMID", lock)
	}
	if m.opts.Store == nil {
		return "", api.Unavailable("task manager has no store for guest locks")
	}
	for range lockRetries {
		key, e, err := m.guestKey(ctx, vmid)
		if err != nil {
			if lock == api.LockCreate && api.IsCode(err, api.CodeNotFound) {
				return "", nil
			}
			return "", err
		}
		doc := map[string]json.RawMessage{}
		if err := json.Unmarshal(e.Value, &doc); err != nil {
			return "", fmt.Errorf("guest %d config: %w", vmid, err)
		}
		var cur string
		if raw, ok := doc["lock"]; ok {
			_ = json.Unmarshal(raw, &cur)
		}
		if cur != "" {
			return "", api.Locked("guest %d is locked (%s)", vmid, cur)
		}
		doc["lock"], _ = json.Marshal(lock)
		v, _ := json.Marshal(doc)
		_, err = m.opts.Store.Put(ctx, key, v, e.Revision)
		if err == nil {
			return key, nil
		}
		if !api.IsCode(err, api.CodeConflict) {
			return "", err
		}
	}
	return "", api.Locked("guest %d: could not acquire lock (concurrent updates)", vmid)
}

// releaseLock clears "lock" if it still holds our value.
func (m *LocalManager) releaseLock(key, lock string) {
	if key == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for range lockRetries {
		e, err := m.opts.Store.Get(ctx, key)
		if err != nil {
			return // deleted (destroy task) or unavailable
		}
		doc := map[string]json.RawMessage{}
		if json.Unmarshal(e.Value, &doc) != nil {
			return
		}
		var cur string
		if raw, ok := doc["lock"]; ok {
			_ = json.Unmarshal(raw, &cur)
		}
		if cur != lock {
			return
		}
		delete(doc, "lock")
		v, _ := json.Marshal(doc)
		_, err = m.opts.Store.Put(ctx, key, v, e.Revision)
		if err == nil || !api.IsCode(err, api.CodeConflict) {
			if err != nil {
				m.opts.Log.Warn("release guest lock", "key", key, "err", err)
			}
			return
		}
	}
	m.opts.Log.Warn("release guest lock: too many concurrent updates", "key", key)
}

func sortNewestFirst(ts []api.Task) {
	sort.SliceStable(ts, func(i, j int) bool {
		if !ts[i].StartTime.Equal(ts[j].StartTime) {
			return ts[i].StartTime.After(ts[j].StartTime)
		}
		return ts[i].UPID > ts[j].UPID
	})
}
