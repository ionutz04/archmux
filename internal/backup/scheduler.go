// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package backup

// Scheduler: archmoxd evaluates the jobs' systemd calendar specs itself
// instead of writing systemd timer units. Reasons:
//   - jobs are cluster-replicated store documents; every node's daemon
//     runs the job for its own guests and sees changes at once through the
//     store, with nothing to (re)generate under /etc/systemd per node;
//   - a timer would only call back into the daemon (the backup needs
//     libvirt, LXC, storage and the task manager of archmoxd), so systemd
//     would add a second moving part but no capability;
//   - dev daemons with their own state dir and config never touch the
//     host's unit files (ARCHITECTURE §1.4 host safety);
//   - it is unit-testable with a fake clock.
// The calendar syntax is systemd's (ParseCalendar); repeat_missed gives
// timer Persistent=true semantics from the per-node state stored at
// store.KeyBackupJobState (last run, status, UPID).

import (
	"context"
	"sync"
	"time"

	"archmox.dev/archmox/internal/api"
)

type scheduler struct {
	m       *Module
	started time.Time

	mu   sync.Mutex
	seen map[string]time.Time // first time this daemon saw a job
	wake chan struct{}
}

func newScheduler(m *Module) *scheduler {
	return &scheduler{m: m, started: m.Now(), seen: map[string]time.Time{}, wake: make(chan struct{}, 1)}
}

// poke makes the loop re-read the jobs (after a change).
func (s *scheduler) poke() {
	if s == nil {
		return
	}
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *scheduler) applies(j api.BackupJob) bool {
	return j.Enabled && (j.Node == "" || j.Node == s.m.node)
}

// reference is the time after which the next run is due: the last run,
// else when this daemon first saw the job. Without repeat_missed, times
// before the daemon started don't count (missed runs are skipped).
func (s *scheduler) reference(ctx context.Context, j api.BackupJob, now time.Time) time.Time {
	s.mu.Lock()
	seen, ok := s.seen[j.ID]
	if !ok {
		seen = now
		s.seen[j.ID] = now
	}
	s.mu.Unlock()
	ref := seen
	if st, ok := s.m.jobState(ctx, j.ID); ok && !st.LastRun.IsZero() {
		ref = st.LastRun
	}
	if !j.RepeatMissed && ref.Before(s.started) {
		ref = s.started
	}
	return ref
}

// next is the next due time of a job ("" schedule errors give zero).
func (s *scheduler) next(ctx context.Context, j api.BackupJob, now time.Time) time.Time {
	cal, err := ParseCalendar(j.Schedule)
	if err != nil {
		return time.Time{}
	}
	return cal.Next(s.reference(ctx, j, now))
}

// tick starts every job that is due at now and returns the next wake-up.
func (s *scheduler) tick(ctx context.Context, now time.Time) time.Time {
	m := s.m
	jobs, err := m.listJobs(ctx)
	if err != nil {
		m.log.Warn("scheduler: listing jobs", "err", err)
		return now.Add(time.Minute)
	}
	wake := now.Add(time.Hour)
	for _, j := range jobs {
		if !s.applies(j) {
			continue
		}
		next := s.next(ctx, j, now)
		if next.IsZero() {
			continue
		}
		if next.After(now) {
			if next.Before(wake) {
				wake = next
			}
			continue
		}
		m.log.Info("backup job due", "job", j.ID, "scheduled", next)
		if _, err := m.runJob(ctx, j, "root@pam"); err != nil {
			m.log.Warn("backup job not started", "job", j.ID, "err", err)
			m.saveJobState(ctx, j.ID, api.BackupJobState{LastRun: now, LastStatus: err.Error()})
			if j.Node == "" && api.IsCode(err, api.CodeBadRequest) {
				continue // e.g. no selected guest on this node of a cluster-wide job
			}
			m.ntf.notify(ctx, api.Notification{Event: "backup-failed", Severity: "error",
				Title: "Backup job " + j.ID + " did not start", Message: err.Error()})
		}
	}
	return wake
}

func (s *scheduler) run(ctx context.Context) {
	for {
		now := s.m.Now()
		wake := s.tick(ctx, now)
		d := time.Until(wake)
		if d > 30*time.Second {
			d = 30 * time.Second // also notices clock jumps and job edits on other nodes
		}
		if d < time.Second {
			d = time.Second
		}
		select {
		case <-ctx.Done():
			return
		case <-s.wake:
		case <-time.After(d):
		}
	}
}
