// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package backup

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/apply"
	"archmox.dev/archmox/internal/server"
	"archmox.dev/archmox/internal/store"
	"archmox.dev/archmox/internal/tasks"
)

var jobIDRe = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_.-]{0,63}$`)

// stored drops the read-only scheduler fields.
func stored(j api.BackupJob) api.BackupJob {
	j.NextRun, j.LastRun, j.LastStatus, j.LastUPID = nil, nil, "", ""
	return j
}

// validateJob normalises and checks a job (storage existence is checked
// only when this node can see it).
func (m *Module) validateJob(ctx context.Context, j *api.BackupJob) error {
	f := map[string]string{}
	if !jobIDRe.MatchString(j.ID) {
		f["id"] = "must start with a letter; letters, digits, _ . - (max 64)"
	}
	if _, err := ParseCalendar(j.Schedule); err != nil {
		f["schedule"] = err.Error()
	}
	if j.Storage == "" {
		f["storage"] = "required"
	} else if m.Storage != nil {
		if sc, err := m.Storage.Get(ctx, j.Storage); err != nil {
			f["storage"] = err.Error()
		} else if !contains(sc.Content, api.ContentBackup) {
			f["storage"] = "storage " + j.Storage + " does not allow content backup"
		}
	}
	if j.Mode == "" {
		j.Mode = "snapshot"
	}
	if !validMode(j.Mode) {
		f["mode"] = "must be snapshot, suspend or stop"
	}
	if j.Compress == "" {
		j.Compress = "zstd"
	}
	if _, err := compressor(j.Compress); err != nil {
		f["compress"] = "must be zstd, gzip, lzo (needs lzop) or none"
	}
	if j.All && len(j.VMIDs) > 0 {
		f["vmids"] = "set either all or vmids"
	}
	if !j.All && len(j.VMIDs) == 0 {
		f["vmids"] = "select guests (vmids) or all"
	}
	if !j.All && len(j.Exclude) > 0 {
		f["exclude"] = "exclude needs all"
	}
	r := j.Retention
	if r.KeepLast < 0 || r.KeepHourly < 0 || r.KeepDaily < 0 || r.KeepWeekly < 0 || r.KeepMonthly < 0 || r.KeepYearly < 0 {
		f["retention"] = "keep values must be >= 0"
	}
	if len(f) > 0 {
		return api.Validation(f)
	}
	return nil
}

func (m *Module) loadJob(ctx context.Context, id string) (api.BackupJob, uint64, error) {
	e, err := m.deps.Store.Get(ctx, store.KeyBackupJob(id))
	if err != nil {
		if api.IsCode(err, api.CodeNotFound) {
			return api.BackupJob{}, 0, api.NotFound("backup job %s not found", id)
		}
		return api.BackupJob{}, 0, err
	}
	var j api.BackupJob
	if err := json.Unmarshal(e.Value, &j); err != nil {
		return j, 0, err
	}
	return j, e.Revision, nil
}

func (m *Module) listJobs(ctx context.Context) ([]api.BackupJob, error) {
	es, err := m.deps.Store.List(ctx, "/backup/jobs/")
	if err != nil {
		return nil, err
	}
	out := make([]api.BackupJob, 0, len(es))
	for _, e := range es {
		var j api.BackupJob
		if json.Unmarshal(e.Value, &j) == nil && j.ID != "" {
			out = append(out, j)
		}
	}
	sort.Slice(out, func(i, k int) bool { return out[i].ID < out[k].ID })
	return out, nil
}

func (m *Module) putJob(ctx context.Context, j api.BackupJob, rev uint64) error {
	b, err := json.Marshal(stored(j))
	if err != nil {
		return err
	}
	_, err = m.deps.Store.Put(ctx, store.KeyBackupJob(j.ID), b, rev)
	return err
}

// withState adds this node's scheduler state to a job.
func (m *Module) withState(ctx context.Context, j api.BackupJob) api.BackupJob {
	if st, ok := m.jobState(ctx, j.ID); ok {
		t := st.LastRun
		j.LastRun, j.LastStatus, j.LastUPID = &t, st.LastStatus, st.LastUPID
	}
	if j.Enabled && m.sched != nil {
		if n := m.sched.next(ctx, j, m.Now()); !n.IsZero() {
			j.NextRun = &n
		}
	}
	return j
}

func (m *Module) jobState(ctx context.Context, id string) (api.BackupJobState, bool) {
	var st api.BackupJobState
	e, err := m.deps.Store.Get(ctx, store.KeyBackupJobState(m.node, id))
	if err != nil || json.Unmarshal(e.Value, &st) != nil {
		return st, false
	}
	return st, true
}

func (m *Module) saveJobState(ctx context.Context, id string, st api.BackupJobState) {
	b, _ := json.Marshal(st)
	if _, err := m.deps.Store.Put(ctx, store.KeyBackupJobState(m.node, id), b, store.AnyRevision); err != nil {
		m.log.Warn("saving backup job state", "job", id, "err", err)
	}
}

func (m *Module) hListJobs(r *server.Request) (any, error) {
	js, err := m.listJobs(r.Context())
	if err != nil {
		return nil, err
	}
	for i := range js {
		js[i] = m.withState(r.Context(), js[i])
	}
	return js, nil
}

func (m *Module) hGetJob(r *server.Request) (any, error) {
	j, _, err := m.loadJob(r.Context(), r.PathValue("id"))
	if err != nil {
		return nil, err
	}
	return m.withState(r.Context(), j), nil
}

func (m *Module) hCreateJob(r *server.Request) (any, error) {
	var j api.BackupJob
	if err := r.Decode(&j); err != nil {
		return nil, err
	}
	if err := m.validateJob(r.Context(), &j); err != nil {
		return nil, err
	}
	j.ManagedBy = ""
	if err := m.putJob(r.Context(), j, store.MustNotExist); err != nil {
		if api.IsCode(err, api.CodeConflict) {
			return nil, api.Conflict("backup job %s exists", j.ID)
		}
		return nil, err
	}
	m.sched.poke()
	return m.withState(r.Context(), j), nil
}

func (m *Module) hUpdateJob(r *server.Request) (any, error) {
	id := r.PathValue("id")
	cur, rev, err := m.loadJob(r.Context(), id)
	if err != nil {
		return nil, err
	}
	var body json.RawMessage
	if err := r.Decode(&body); err != nil {
		return nil, err
	}
	var j api.BackupJob
	if err := apply.Overlay(stored(cur), body, &j); err != nil {
		return nil, api.BadRequest("invalid body: %v", err)
	}
	if j.ID != id {
		return nil, api.BadRequest("the job id can't be changed")
	}
	j.ManagedBy = cur.ManagedBy
	// Selection fields replace each other.
	if apply.HasField(body, "all") && j.All && !apply.HasField(body, "vmids") {
		j.VMIDs = nil
	}
	if apply.HasField(body, "vmids") && len(j.VMIDs) > 0 && !apply.HasField(body, "all") {
		j.All, j.Exclude = false, nil
	}
	if err := m.validateJob(r.Context(), &j); err != nil {
		return nil, err
	}
	changed := !jsonEqual(stored(cur), stored(j))
	if changed {
		if err := m.putJob(r.Context(), j, rev); err != nil {
			return nil, err
		}
		m.sched.poke()
	}
	return api.Updated{Changed: changed}, nil
}

func jsonEqual(a, b any) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return string(x) == string(y)
}

func (m *Module) hDeleteJob(r *server.Request) (any, error) {
	id := r.PathValue("id")
	if _, rev, err := m.loadJob(r.Context(), id); err != nil {
		return nil, err
	} else if err := m.deps.Store.Delete(r.Context(), store.KeyBackupJob(id), rev); err != nil {
		return nil, err
	}
	_ = m.deps.Store.Delete(r.Context(), store.KeyBackupJobState(m.node, id), store.AnyRevision)
	return nil, nil
}

func (m *Module) hRunJob(r *server.Request) (any, error) {
	if err := m.ready(); err != nil {
		return nil, err
	}
	j, _, err := m.loadJob(r.Context(), r.PathValue("id"))
	if err != nil {
		return nil, err
	}
	ref, err := m.runJob(r.Context(), j, r.Principal.ID())
	if err != nil {
		return nil, err
	}
	return ref, nil
}

// jobGuests is the selection of a job on this node.
func (m *Module) jobGuests(ctx context.Context, j api.BackupJob) ([]api.VMID, error) {
	local, err := m.localGuests(ctx)
	if err != nil {
		return nil, err
	}
	var out []api.VMID
	for _, g := range local {
		if j.All && !contains(j.Exclude, g.VMID) || !j.All && contains(j.VMIDs, g.VMID) {
			out = append(out, g.VMID)
		}
	}
	return out, nil
}

// runJob starts the vzdump task of a job for its guests on this node and
// records the result in the job state when the task ends.
func (m *Module) runJob(ctx context.Context, j api.BackupJob, user string) (api.TaskRef, error) {
	if j.Node != "" && j.Node != m.node {
		return api.TaskRef{}, api.BadRequest("job %s runs on node %s", j.ID, j.Node)
	}
	vmids, err := m.jobGuests(ctx, j)
	if err != nil {
		return api.TaskRef{}, err
	}
	if len(vmids) == 0 {
		return api.TaskRef{}, api.BadRequest("job %s selects no guest on node %s", j.ID, m.node)
	}
	if err := m.checkBackupStorage(ctx, j.Storage); err != nil {
		return api.TaskRef{}, err
	}
	ret := j.Retention
	run := vzdumpRun{
		BackupRequest: api.BackupRequest{VMIDs: vmids, Storage: j.Storage, Mode: j.Mode, Compress: j.Compress, Notes: j.Notes, Protect: j.Protected},
		Job:           j.ID, Retention: &ret,
	}
	ref, err := m.startVzdump(ctx, user, run)
	if err != nil {
		return ref, err
	}
	m.saveJobState(ctx, j.ID, api.BackupJobState{LastRun: m.Now(), LastStatus: "running", LastUPID: ref.UPID})
	go m.recordJobResult(j.ID, ref.UPID)
	return ref, nil
}

func (m *Module) recordJobResult(id string, upid api.UPID) {
	ctx, cancel := context.WithTimeout(context.Background(), 7*24*time.Hour)
	defer cancel()
	t, err := m.deps.Tasks.Wait(ctx, upid)
	st, _ := m.jobState(ctx, id)
	if st.LastUPID != upid {
		return
	}
	switch {
	case err != nil:
		st.LastStatus = err.Error()
	case t.ExitStatus == "":
		st.LastStatus = "OK"
	default:
		st.LastStatus = t.ExitStatus
	}
	m.saveJobState(ctx, id, st)
}

// ---------------------------------------------------------------- prune

type pruneRequest struct {
	api.PruneSettings
	DryRun bool     `json:"dry_run,omitempty"`
	VMID   api.VMID `json:"vmid,omitempty"`
}

// pruneItems lists the archmox backups on a storage (optionally of one guest).
func (m *Module) pruneItems(ctx context.Context, storage string, vmid api.VMID, typ api.GuestType) ([]PruneItem, error) {
	if m.cl == nil {
		return nil, api.Unavailable("storage content listing not available")
	}
	vols, err := m.cl.ListContent(ctx, storage, api.ContentBackup, vmid)
	if err != nil {
		return nil, err
	}
	var out []PruneItem
	for _, v := range vols {
		info, ok := ParseArchiveName(v.VolID)
		if !ok || vmid != 0 && info.VMID != vmid || typ != "" && info.Type != typ {
			continue
		}
		out = append(out, PruneItem{VolID: v.VolID, Type: info.Type, VMID: info.VMID, Time: info.Time, Protected: v.Protected})
	}
	return out, nil
}

func (m *Module) hPrune(r *server.Request) (any, error) {
	if err := m.ready(); err != nil {
		return nil, err
	}
	var req pruneRequest
	if err := r.Decode(&req); err != nil {
		return nil, err
	}
	storage := r.PathValue("storage")
	items, err := m.pruneItems(r.Context(), storage, req.VMID, "")
	if err != nil {
		return nil, err
	}
	marked := Prune(items, req.PruneSettings)
	if req.DryRun {
		return marked, nil
	}
	upid, err := m.deps.Tasks.Start(r.Context(), tasks.Spec{Type: "prunebackups", ID: storage, User: r.Principal.ID()},
		func(ctx context.Context, log tasks.Logger) error {
			return m.removeMarked(ctx, marked, log)
		})
	if err != nil {
		return nil, err
	}
	return api.TaskRef{UPID: upid}, nil
}

func (m *Module) removeMarked(ctx context.Context, marked []PruneItem, log tasks.Logger) error {
	var errs []string
	n := 0
	for _, it := range marked {
		switch it.Mark {
		case MarkRemove:
			log.Printf("removing %s", it.VolID)
			if err := m.Storage.Free(ctx, it.VolID); err != nil {
				errs = append(errs, fmt.Sprintf("%s: %v", it.VolID, err))
				log.Printf("ERROR: %s: %v", it.VolID, err)
				continue
			}
			n++
		default:
			log.Printf("%s: %s", it.Mark, it.VolID)
		}
	}
	log.Printf("%d backup(s) removed", n)
	if len(errs) > 0 {
		return fmt.Errorf("%s", strings.Join(errs, "; "))
	}
	return nil
}

// pruneGuest applies a job's retention to one guest's backups.
func (m *Module) pruneGuest(ctx context.Context, storage string, g guestRef, s api.PruneSettings, log tasks.Logger) error {
	items, err := m.pruneItems(ctx, storage, g.VMID, g.Type)
	if err != nil {
		return err
	}
	log.Printf("pruning backups of %d on %s", g.VMID, storage)
	return m.removeMarked(ctx, Prune(items, s), log)
}

// ---------------------------------------------------------------- apply

// jobReconciler implements apply.Reconciler for kind "backup_job".
type jobReconciler struct{ m *Module }

var _ apply.Reconciler = (*jobReconciler)(nil)

func (r *jobReconciler) Kind() string { return "backup_job" }
func (r *jobReconciler) Order() int   { return apply.OrderJobs }

var jobSkip = []string{"managed_by", "next_run", "last_run", "last_status", "last_upid"}

func (r *jobReconciler) parse(desired []json.RawMessage) ([]api.BackupJob, error) {
	out := make([]api.BackupJob, 0, len(desired))
	seen := map[string]bool{}
	for i, raw := range desired {
		var j api.BackupJob
		if err := json.Unmarshal(raw, &j); err != nil {
			return nil, api.BadRequest("backup_jobs[%d]: %v", i, err)
		}
		if seen[j.ID] {
			return nil, api.Validation(map[string]string{fmt.Sprintf("backup_jobs[%d].id", i): "duplicate id " + j.ID})
		}
		seen[j.ID] = true
		out = append(out, j)
	}
	return out, nil
}

func (r *jobReconciler) Plan(ctx context.Context, desired []json.RawMessage, owner string, prune bool) ([]api.ApplyChange, error) {
	ds, err := r.parse(desired)
	if err != nil {
		return nil, err
	}
	cur, err := r.m.listJobs(ctx)
	if err != nil {
		return nil, err
	}
	byID := map[string]api.BackupJob{}
	for _, j := range cur {
		byID[j.ID] = j
	}
	var out []api.ApplyChange
	for i, d := range ds {
		c, ok := byID[d.ID]
		if !ok {
			j := d
			if err := r.m.validateJob(ctx, &j); err != nil {
				return nil, err
			}
			f, _ := apply.Fields(desired[i], nil, jobSkip...)
			out = append(out, api.ApplyChange{Kind: "backup_job", ID: d.ID, Action: apply.ActionCreate, Fields: f})
			continue
		}
		var merged api.BackupJob
		if err := apply.Overlay(stored(c), desired[i], &merged); err != nil {
			return nil, err
		}
		if err := r.m.validateJob(ctx, &merged); err != nil {
			return nil, err
		}
		f, err := apply.Fields(desired[i], stored(c), jobSkip...)
		if err != nil {
			return nil, err
		}
		if len(f) == 0 {
			out = append(out, api.ApplyChange{Kind: "backup_job", ID: d.ID, Action: apply.ActionNoop})
			continue
		}
		out = append(out, api.ApplyChange{Kind: "backup_job", ID: d.ID, Action: apply.ActionUpdate, Fields: f})
	}
	if prune && owner != "" {
		listed := map[string]bool{}
		for _, d := range ds {
			listed[d.ID] = true
		}
		for _, c := range cur {
			if !listed[c.ID] && c.ManagedBy == owner {
				out = append(out, api.ApplyChange{Kind: "backup_job", ID: c.ID, Action: apply.ActionDelete})
			}
		}
	}
	return out, nil
}

func (r *jobReconciler) Apply(ctx context.Context, changes []api.ApplyChange, desired []json.RawMessage, owner string, logf func(string, ...any)) error {
	ds, err := r.parse(desired)
	if err != nil {
		return err
	}
	byID := map[string]int{}
	for i, d := range ds {
		byID[d.ID] = i
	}
	for _, c := range changes {
		switch c.Action {
		case apply.ActionCreate:
			j := ds[byID[c.ID]]
			if err := r.m.validateJob(ctx, &j); err != nil {
				return err
			}
			j.ManagedBy = owner
			if err := r.m.putJob(ctx, j, store.MustNotExist); err != nil {
				return err
			}
			logf("backup job %s created", c.ID)
		case apply.ActionUpdate:
			cur, rev, err := r.m.loadJob(ctx, c.ID)
			if err != nil {
				return err
			}
			var j api.BackupJob
			if err := apply.Overlay(stored(cur), desired[byID[c.ID]], &j); err != nil {
				return err
			}
			if err := r.m.validateJob(ctx, &j); err != nil {
				return err
			}
			j.ManagedBy = owner
			if err := r.m.putJob(ctx, j, rev); err != nil {
				return err
			}
			logf("backup job %s updated", c.ID)
		case apply.ActionDelete:
			if err := r.m.deps.Store.Delete(ctx, store.KeyBackupJob(c.ID), store.AnyRevision); err != nil && !api.IsCode(err, api.CodeNotFound) {
				return err
			}
			logf("backup job %s deleted", c.ID)
		}
	}
	if r.m.sched != nil {
		r.m.sched.poke()
	}
	return nil
}
