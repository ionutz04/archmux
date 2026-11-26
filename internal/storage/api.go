// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package storage

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/auth"
	"archmox.dev/archmox/internal/server"
	"archmox.dev/archmox/internal/tasks"
)

// UpdateResult is the body of the "Updated" response.
type UpdateResult struct {
	Changed bool   `json:"changed"`
	Digest  string `json:"digest,omitempty"`
}

// AllocRequest is the body of POST .../content.
type AllocRequest struct {
	VMID     api.VMID `json:"vmid"`
	Filename string   `json:"filename,omitempty"`
	Size     SizeArg  `json:"size"`
	Format   string   `json:"format,omitempty"`
}

// SizeArg accepts a JSON number (bytes) or a string with a unit ("32G").
type SizeArg int64

func (s *SizeArg) UnmarshalJSON(b []byte) error {
	var n int64
	if err := json.Unmarshal(b, &n); err == nil {
		*s = SizeArg(n)
		return nil
	}
	var str string
	if err := json.Unmarshal(b, &str); err != nil {
		return api.BadRequest("size must be a number of bytes or a string like \"32G\"")
	}
	v, err := ParseSize(str)
	if err != nil {
		return err
	}
	*s = SizeArg(v)
	return nil
}

// VolumeUpdate is the body of PUT .../content/{volume}.
type VolumeUpdate struct {
	Notes     *string `json:"notes,omitempty"`
	Protected *bool   `json:"protected,omitempty"`
}

var (
	permAudit    = server.Perm{Path: "/storage/{storage}", Privs: []auth.Priv{auth.DatastoreAudit}}
	permAllocate = server.Perm{Path: "/storage/{storage}", Privs: []auth.Priv{auth.DatastoreAllocate}}
	permSpace    = server.Perm{Path: "/storage/{storage}", Privs: []auth.Priv{auth.DatastoreAllocateSpace}}
	permTemplate = server.Perm{Path: "/storage/{storage}", Privs: []auth.Priv{auth.DatastoreAllocateTemplate}}
	permNodeRead = server.Perm{Path: "/nodes/{node}", Privs: []auth.Priv{auth.SysAudit}}
	permNodeMod  = server.Perm{Path: "/nodes/{node}", Privs: []auth.Priv{auth.SysModify}}
)

func (m *Module) Routes(r server.Router) {
	add := func(method, pattern, summary string, perm server.Perm, h server.Handler) {
		r.Add(server.Route{Method: method, Pattern: pattern, Perm: perm, Handler: h, Summary: summary,
			NodeLocal: strings.Contains(pattern, "{node}")})
	}
	add("GET", "/storage", "list storage definitions", server.Perm{}, m.listStorages)
	add("POST", "/storage", "create a storage definition",
		server.Perm{Path: "/storage", Privs: []auth.Priv{auth.DatastoreAllocate}}, m.createStorage)
	add("GET", "/storage/{storage}", "get a storage definition", permAudit, m.getStorage)
	add("PUT", "/storage/{storage}", "update a storage definition", permAllocate, m.updateStorage)
	add("DELETE", "/storage/{storage}", "remove a storage definition (data is kept)", permAllocate, m.deleteStorage)

	add("GET", "/nodes/{node}/storage", "storage status of the node", server.Perm{}, m.nodeStorage)
	add("GET", "/nodes/{node}/storage/{storage}/status", "storage status", permAudit, m.storageStatus)
	add("GET", "/nodes/{node}/storage/{storage}/content", "list volumes", permAudit, m.listContent)
	add("POST", "/nodes/{node}/storage/{storage}/content", "allocate a volume", permSpace, m.allocVolume)
	add("GET", "/nodes/{node}/storage/{storage}/content/{volume}", "volume details", permAudit, m.getVolume)
	add("PUT", "/nodes/{node}/storage/{storage}/content/{volume}", "update volume notes/protection", permAllocate, m.updateVolume)
	add("DELETE", "/nodes/{node}/storage/{storage}/content/{volume}", "delete a volume", permAllocate, m.deleteVolume)
	add("POST", "/nodes/{node}/storage/{storage}/upload", "upload an ISO, template, snippet or import file", permTemplate, m.upload)
	add("POST", "/nodes/{node}/storage/{storage}/download-url", "download a file from a URL", permTemplate, m.downloadURL)

	add("GET", "/nodes/{node}/disks/list", "list block devices", permNodeRead, m.listDisks)
	add("GET", "/nodes/{node}/disks/smart", "SMART data of a disk", permNodeRead, m.diskSmart)
	add("POST", "/nodes/{node}/disks/{operation}", "destructive disk operation", permNodeMod, m.diskOperation)
	add("GET", "/nodes/{node}/scan/nfs", "list NFS exports of a server",
		server.Perm{Path: "/storage", Privs: []auth.Priv{auth.DatastoreAllocate}}, m.scanNFS)
}

// ---------------------------------------------------------------- definitions

func (m *Module) listStorages(req *server.Request) (any, error) {
	list, err := m.mgr.List(req.Context())
	if err != nil {
		return nil, err
	}
	out := []api.StorageConfig{}
	for _, c := range list {
		if req.Check("/storage/"+c.ID, auth.DatastoreAudit) == nil {
			out = append(out, c)
		}
	}
	return out, nil
}

func (m *Module) getStorage(req *server.Request) (any, error) {
	return m.mgr.Get(req.Context(), req.PathValue("storage"))
}

func (m *Module) createStorage(req *server.Request) (any, error) {
	var cfg api.StorageConfig
	if err := req.Decode(&cfg); err != nil {
		return nil, err
	}
	cfg.Digest = ""
	return m.mgr.Create(req.Context(), cfg)
}

// Create stores a new definition after activating it on this node (so a
// bad path or unreachable NFS server is reported immediately).
func (m *LocalManager) Create(ctx context.Context, cfg api.StorageConfig) (*api.StorageConfig, error) {
	if _, err := ValidateConfig(&cfg); err != nil {
		return nil, err
	}
	if _, err := m.Get(ctx, cfg.ID); err == nil {
		return nil, api.Conflict("storage %s already exists", cfg.ID)
	} else if !api.IsCode(err, api.CodeNotFound) {
		return nil, err
	}
	if !cfg.Disabled && OnNode(&cfg, m.node) {
		if _, err := m.Activate(ctx, &cfg); err != nil {
			m.forget(cfg.ID)
			return nil, api.BadRequest("%v", err)
		}
	}
	if _, err := m.put(ctx, cfg, 0); err != nil {
		return nil, err
	}
	return m.Get(ctx, cfg.ID)
}

// immutable fields of a storage definition.
var immutableFields = map[string]bool{"storage": true, "type": true}

func (m *Module) updateStorage(req *server.Request) (any, error) {
	body, err := io.ReadAll(http.MaxBytesReader(req.W, req.HTTP.Body, 1<<20))
	if err != nil {
		return nil, api.BadRequest("reading body: %v", err)
	}
	return m.mgr.Update(req.Context(), req.PathValue("storage"), body)
}

// Update merges a partial JSON definition (plus "delete": [fields] and an
// optional "digest") into the stored one.
func (m *LocalManager) Update(ctx context.Context, id string, body []byte) (UpdateResult, error) {
	var patch map[string]json.RawMessage
	if err := json.Unmarshal(body, &patch); err != nil {
		return UpdateResult{}, api.BadRequest("invalid JSON body: %v", err)
	}
	cur, rev, err := m.getEntry(ctx, id)
	if err != nil {
		return UpdateResult{}, err
	}
	if d, ok := patch["digest"]; ok {
		var digest string
		_ = json.Unmarshal(d, &digest)
		if digest != "" && digest != cur.Digest {
			return UpdateResult{}, api.Conflict("storage %s was modified (digest mismatch)", id)
		}
		delete(patch, "digest")
	}
	var del []string
	if d, ok := patch["delete"]; ok {
		if err := json.Unmarshal(d, &del); err != nil {
			return UpdateResult{}, api.BadRequest("delete must be a list of field names")
		}
		delete(patch, "delete")
	}
	merged, err := mergeJSON(*cur, patch, del)
	if err != nil {
		return UpdateResult{}, err
	}
	if !sameConfig(*cur, merged) {
		if merged.ID != cur.ID || merged.Type != cur.Type {
			return UpdateResult{}, api.BadRequest("storage id and type cannot be changed")
		}
	}
	if _, err := ValidateConfig(&merged); err != nil {
		return UpdateResult{}, err
	}
	if sameConfig(*cur, merged) {
		return UpdateResult{Changed: false, Digest: cur.Digest}, nil
	}
	nrev, err := m.put(ctx, merged, rev)
	if err != nil {
		return UpdateResult{}, err
	}
	return UpdateResult{Changed: true, Digest: Digest(nrev)}, nil
}

// mergeJSON overlays patch onto cur, removes the del fields and decodes
// the result strictly (unknown fields are an error).
func mergeJSON(cur api.StorageConfig, patch map[string]json.RawMessage, del []string) (api.StorageConfig, error) {
	cur.Digest = ""
	b, _ := json.Marshal(cur)
	var base map[string]json.RawMessage
	_ = json.Unmarshal(b, &base)
	for k, v := range patch {
		base[k] = v
	}
	for _, k := range del {
		if immutableFields[k] || k == "content" {
			return api.StorageConfig{}, api.BadRequest("field %q cannot be deleted", k)
		}
		delete(base, k)
	}
	b, _ = json.Marshal(base)
	var out api.StorageConfig
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&out); err != nil {
		return api.StorageConfig{}, api.BadRequest("invalid storage definition: %v", err)
	}
	out.Digest = ""
	return out, nil
}

func (m *Module) deleteStorage(req *server.Request) (any, error) {
	return nil, m.mgr.Delete(req.Context(), req.PathValue("storage"), req.HTTP.URL.Query().Get("digest"))
}

// ---------------------------------------------------------------- status

func (m *Module) nodeStorage(req *server.Request) (any, error) {
	list, err := m.mgr.List(req.Context())
	if err != nil {
		return nil, err
	}
	q := req.HTTP.URL.Query()
	content := api.ContentType(q.Get("content"))
	var enabled *bool
	if v := q.Get("enabled"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return nil, api.BadRequest("invalid enabled=%q", v)
		}
		enabled = &b
	}
	out := []api.StorageStatus{}
	for i := range list {
		c := &list[i]
		if !OnNode(c, req.Node) || req.Check("/storage/"+c.ID, auth.DatastoreAudit) != nil {
			continue
		}
		if content != "" && !hasContent(c, content) {
			continue
		}
		if enabled != nil && *enabled == c.Disabled {
			continue
		}
		out = append(out, m.mgr.Status(req.Context(), c))
	}
	return out, nil
}

func (m *Module) storageStatus(req *server.Request) (any, error) {
	c, err := m.mgr.Get(req.Context(), req.PathValue("storage"))
	if err != nil {
		return nil, err
	}
	if !OnNode(c, req.Node) {
		return nil, api.NotFound("storage %s is not available on node %s", c.ID, req.Node)
	}
	return m.mgr.Status(req.Context(), c), nil
}

// ---------------------------------------------------------------- content

func (m *Module) listContent(req *server.Request) (any, error) {
	q := req.HTTP.URL.Query()
	content := api.ContentType(q.Get("content"))
	if content != "" && !fileContents[content] {
		return nil, api.BadRequest("invalid content type %q", content)
	}
	var vmid api.VMID
	if v := q.Get("vmid"); v != "" {
		var err error
		if vmid, err = api.ParseVMID(v); err != nil {
			return nil, err
		}
	}
	return m.mgr.ListContent(req.Context(), req.PathValue("storage"), content, vmid)
}

// ListContent lists the volumes of a storage on this node.
func (m *LocalManager) ListContent(ctx context.Context, storage string, content api.ContentType, vmid api.VMID) ([]api.Volume, error) {
	cfg, p, err := m.resolve(ctx, storage)
	if err != nil {
		return nil, err
	}
	l, err := p.List(ctx, cfg, content, vmid)
	if l == nil {
		l = []api.Volume{}
	}
	return l, err
}

func (m *Module) allocVolume(req *server.Request) (any, error) {
	var a AllocRequest
	if err := req.Decode(&a); err != nil {
		return nil, err
	}
	if a.VMID < api.MinVMID || a.VMID > api.MaxVMID {
		return nil, api.Validation(map[string]string{"vmid": "required, 100..999999999"})
	}
	volid, err := m.mgr.Alloc(req.Context(), req.PathValue("storage"), a.VMID, a.Filename, int64(a.Size), a.Format)
	if err != nil {
		return nil, err
	}
	return map[string]string{"volid": volid}, nil
}

// volidParam builds the volid from {storage} and {volume} (a volid or a volname).
func volidParam(req *server.Request) (string, error) {
	st, vol := req.PathValue("storage"), req.PathValue("volume")
	if i := strings.IndexByte(vol, ':'); i >= 0 {
		if vol[:i] != st {
			return "", api.BadRequest("volume %s is not on storage %s", vol, st)
		}
		return vol, nil
	}
	return st + ":" + vol, nil
}

func (m *Module) getVolume(req *server.Request) (any, error) {
	volid, err := volidParam(req)
	if err != nil {
		return nil, err
	}
	return m.mgr.Info(req.Context(), volid)
}

func (m *Module) updateVolume(req *server.Request) (any, error) {
	volid, err := volidParam(req)
	if err != nil {
		return nil, err
	}
	var u VolumeUpdate
	if err := req.Decode(&u); err != nil {
		return nil, err
	}
	changed, err := m.mgr.SetVolumeAttrs(req.Context(), volid, u.Notes, u.Protected)
	return UpdateResult{Changed: changed}, err
}

func (m *Module) deleteVolume(req *server.Request) (any, error) {
	volid, err := volidParam(req)
	if err != nil {
		return nil, err
	}
	if _, err := m.mgr.Info(req.Context(), volid); err != nil {
		return nil, err
	}
	users, err := m.mgr.References(req.Context(), volid, false)
	if err != nil {
		return nil, err
	}
	if len(users) > 0 {
		return nil, api.Conflict("volume %s is referenced by %s", volid, strings.Join(users, ", "))
	}
	return m.startTask(req, "imgdel", req.PathValue("storage"), func(ctx context.Context, log tasks.Logger) error {
		log.Printf("removing volume %s", volid)
		return m.mgr.Free(ctx, volid)
	})
}

func (m *Module) startTask(req *server.Request, typ, id string, fn tasks.WorkerFunc) (any, error) {
	if m.deps == nil || m.deps.Tasks == nil {
		return nil, api.Unavailable("task manager not available")
	}
	upid, err := m.deps.Tasks.Start(req.Context(), tasks.Spec{Type: typ, ID: id, User: req.Principal.ID()}, fn)
	if err != nil {
		return nil, err
	}
	return api.TaskRef{UPID: upid}, nil
}

func (m *Module) scanNFS(req *server.Request) (any, error) {
	return ScanNFS(req.Context(), req.HTTP.URL.Query().Get("server"))
}
