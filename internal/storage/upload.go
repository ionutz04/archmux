// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package storage

import (
	"context"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/server"
	"archmox.dev/archmox/internal/tasks"
	"archmox.dev/archmox/internal/version"
)

// uploadContents are the content types accepted by upload / download-url.
var uploadContents = map[api.ContentType]bool{
	api.ContentISO: true, api.ContentVZTmpl: true, api.ContentSnippets: true, api.ContentImport: true,
}

// fileTarget is a validated destination of an upload or download.
type fileTarget struct {
	cfg  *api.StorageConfig
	ct   api.ContentType
	rel  string // relative to base (e.g. template/iso)
	name string
	vol  string // volid
}

func (t fileTarget) path() string { return filepath.Join(basePath(t.cfg), t.rel, t.name) }

// target validates content/name on storage and checks the file is new.
func (m *LocalManager) target(ctx context.Context, storage string, ct api.ContentType, name string) (fileTarget, error) {
	cfg, p, err := m.resolve(ctx, storage)
	if err != nil {
		return fileTarget{}, err
	}
	if _, ok := p.(*filePlugin); !ok {
		return fileTarget{}, api.BadRequest("storage %s (%s) cannot hold files", storage, cfg.Type)
	}
	if !uploadContents[ct] {
		return fileTarget{}, api.Validation(map[string]string{"content": "must be iso, vztmpl, snippets or import"})
	}
	if !hasContent(cfg, ct) {
		return fileTarget{}, api.BadRequest("storage %s does not allow content %s", storage, ct)
	}
	vn, err := volnameFor(ct, name)
	if err != nil {
		return fileTarget{}, err
	}
	t := fileTarget{cfg: cfg, ct: ct, rel: contentDirs[ct].dir, name: name, vol: storage + ":" + vn}
	if _, err := os.Lstat(t.path()); err == nil {
		return t, api.Conflict("volume %s already exists", t.vol)
	}
	return t, nil
}

// tempFile creates a hidden temp file on the target storage (same
// filesystem as the destination, so the final step is a rename).
func (t fileTarget) tempFile() (*os.File, error) {
	return os.CreateTemp(basePath(t.cfg), ".archmox-upload-*.part")
}

// install verifies the checksum and moves tmp into place without ever
// overwriting an existing file. tmp is removed in every case.
func (t fileTarget) install(ctx context.Context, tmp string, sums map[string]string, algo, want string, log tasks.Logger) error {
	defer os.Remove(tmp)
	if want != "" {
		if algo == "" {
			algo = "sha256"
		}
		got, ok := sums[algo]
		if !ok {
			return api.BadRequest("unsupported checksum algorithm %q", algo)
		}
		if !strings.EqualFold(got, strings.TrimSpace(want)) {
			return fmt.Errorf("checksum mismatch: %s %s, expected %s", algo, got, want)
		}
		log.Printf("%s checksum verified: %s", algo, got)
	} else {
		log.Printf("sha256: %s (no checksum given, not verified)", sums["sha256"])
	}
	if err := ensureDir(ctx, t.cfg, t.rel); err != nil {
		return err
	}
	// link(2) fails if the destination exists (no overwrite race).
	if err := os.Link(tmp, t.path()); err != nil {
		if errors.Is(err, os.ErrExist) {
			return api.Conflict("volume %s already exists", t.vol)
		}
		return err
	}
	_ = os.Chmod(t.path(), 0o644)
	log.Printf("stored %s", t.vol)
	return nil
}

// hashingWriter computes sha256 and sha512 of everything written.
type hashingWriter struct {
	hs map[string]hash.Hash
	n  int64
}

func newHashingWriter() *hashingWriter {
	return &hashingWriter{hs: map[string]hash.Hash{"sha256": sha256.New(), "sha512": sha512.New()}}
}

func (h *hashingWriter) Write(p []byte) (int, error) {
	for _, x := range h.hs {
		x.Write(p)
	}
	h.n += int64(len(p))
	return len(p), nil
}

func (h *hashingWriter) sums() map[string]string {
	out := map[string]string{}
	for k, x := range h.hs {
		out[k] = hex.EncodeToString(x.Sum(nil))
	}
	return out
}

func validAlgo(a string) error {
	if a != "" && a != "sha256" && a != "sha512" {
		return api.Validation(map[string]string{"checksum_algorithm": "must be sha256 or sha512"})
	}
	return nil
}

// upload streams a multipart file part to a temp file on the storage, then
// verifies and installs it in an "imgupload" task.
func (m *Module) upload(req *server.Request) (any, error) {
	storage := req.PathValue("storage")
	ctx := req.Context()
	mr, err := req.HTTP.MultipartReader()
	if err != nil {
		return nil, api.BadRequest("expected multipart/form-data: %v", err)
	}
	fields := map[string]string{}
	var tmpPath, fileName string
	var hw *hashingWriter
	cleanup := func() {
		if tmpPath != "" {
			os.Remove(tmpPath)
		}
	}
	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			cleanup()
			return nil, api.BadRequest("reading upload: %v", err)
		}
		name := part.FormName()
		if part.FileName() == "" {
			b, err := io.ReadAll(io.LimitReader(part, 4096))
			if err != nil {
				cleanup()
				return nil, api.BadRequest("reading field %s: %v", name, err)
			}
			fields[name] = string(b)
			continue
		}
		if tmpPath != "" {
			cleanup()
			return nil, api.BadRequest("only one file per upload")
		}
		fileName = filepath.Base(part.FileName())
		// The temp file lives on the storage's base path; content may not
		// be known yet (field order), so it is validated after the body.
		cfg, p, err := m.mgr.resolve(ctx, storage)
		if err != nil {
			return nil, err
		}
		if _, ok := p.(*filePlugin); !ok {
			return nil, api.BadRequest("storage %s (%s) cannot hold files", storage, cfg.Type)
		}
		f, err := fileTarget{cfg: cfg}.tempFile()
		if err != nil {
			return nil, err
		}
		tmpPath = f.Name()
		hw = newHashingWriter()
		_, err = io.Copy(io.MultiWriter(f, hw), part)
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			cleanup()
			return nil, api.BadRequest("receiving %s: %v", fileName, err)
		}
	}
	if tmpPath == "" {
		return nil, api.Validation(map[string]string{"filename": "a file part is required"})
	}
	algo := fields["checksum_algorithm"]
	if err := validAlgo(algo); err != nil {
		cleanup()
		return nil, err
	}
	t, err := m.mgr.target(ctx, storage, api.ContentType(fields["content"]), fileName)
	if err != nil {
		cleanup()
		return nil, err
	}
	size, sums, want, tmp := hw.n, hw.sums(), fields["checksum"], tmpPath
	ref, err := m.startTask(req, "imgupload", storage, func(ctx context.Context, log tasks.Logger) error {
		log.Printf("received %s (%d bytes) for %s", fileName, size, t.vol)
		return t.install(ctx, tmp, sums, algo, want, log)
	})
	if err != nil {
		cleanup()
	}
	return ref, err
}

// DownloadRequest is the body of POST .../download-url.
type DownloadRequest struct {
	URL               string          `json:"url"`
	Filename          string          `json:"filename"`
	Content           api.ContentType `json:"content"`
	Checksum          string          `json:"checksum,omitempty"`
	ChecksumAlgorithm string          `json:"checksum_algorithm,omitempty"`
}

var downloadClient = &http.Client{Transport: &http.Transport{
	Proxy:                 http.ProxyFromEnvironment,
	TLSHandshakeTimeout:   30 * time.Second,
	ResponseHeaderTimeout: 60 * time.Second,
}}

func (m *Module) downloadURL(req *server.Request) (any, error) {
	var d DownloadRequest
	if err := req.Decode(&d); err != nil {
		return nil, err
	}
	u, err := url.Parse(d.URL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, api.Validation(map[string]string{"url": "must be an http(s) URL"})
	}
	if err := validAlgo(d.ChecksumAlgorithm); err != nil {
		return nil, err
	}
	if d.Content == api.ContentSnippets {
		return nil, api.Validation(map[string]string{"content": "must be iso, vztmpl or import"})
	}
	t, err := m.mgr.target(req.Context(), req.PathValue("storage"), d.Content, d.Filename)
	if err != nil {
		return nil, err
	}
	return m.startTask(req, "download", t.cfg.ID, func(ctx context.Context, log tasks.Logger) error {
		return m.mgr.download(ctx, t, d, log)
	})
}

func (m *LocalManager) download(ctx context.Context, t fileTarget, d DownloadRequest, log tasks.Logger) error {
	log.Printf("downloading %s to %s", d.URL, t.vol)
	hreq, err := http.NewRequestWithContext(ctx, "GET", d.URL, nil)
	if err != nil {
		return err
	}
	hreq.Header.Set("User-Agent", "archmox/"+version.Version)
	resp, err := downloadClient.Do(hreq)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GET %s: %s", d.URL, resp.Status)
	}
	if ct, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type")); strings.HasPrefix(ct, "text/html") {
		log.Printf("warning: server returned %s", ct)
	}
	f, err := t.tempFile()
	if err != nil {
		return err
	}
	tmp := f.Name()
	hw := newHashingWriter()
	pw := &progressWriter{total: resp.ContentLength, log: log, last: time.Now()}
	_, err = io.Copy(io.MultiWriter(f, hw, pw), resp.Body)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(tmp)
		return err
	}
	log.Printf("downloaded %d bytes", hw.n)
	return t.install(ctx, tmp, hw.sums(), d.ChecksumAlgorithm, d.Checksum, log)
}

// progressWriter reports download progress about every 5 seconds.
type progressWriter struct {
	total, n int64
	log      tasks.Logger
	last     time.Time
}

func (p *progressWriter) Write(b []byte) (int, error) {
	p.n += int64(len(b))
	if p.total > 0 {
		p.log.Progress(float64(p.n) / float64(p.total))
	}
	if time.Since(p.last) > 5*time.Second {
		p.last = time.Now()
		if p.total > 0 {
			p.log.Printf("%d of %d bytes (%.0f%%)", p.n, p.total, 100*float64(p.n)/float64(p.total))
		} else {
			p.log.Printf("%d bytes", p.n)
		}
	}
	return len(b), nil
}
