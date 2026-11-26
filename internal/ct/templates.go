// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package ct

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/auth"
	"archmox.dev/archmox/internal/server"
	"archmox.dev/archmox/internal/tasks"
)

// The template index is images.linuxcontainers.org's "index-system"
// (config lxc.template_index), one line per image:
//
//	distro;release;arch;variant;build;path
//
// e.g. "debian;trixie;amd64;default;20261118_05:24;/images/debian/trixie/amd64/default/20261118_05:24/".
// The image directory holds rootfs.tar.xz and a SHA256SUMS file that the
// download verifies against.

const indexCacheTTL = time.Hour

type templateIndex struct {
	URL    string
	Client *http.Client

	mu      sync.Mutex
	fetched time.Time
	cache   []api.CTTemplate
}

func newTemplateIndex(u string) *templateIndex {
	return &templateIndex{URL: u, Client: &http.Client{Timeout: 30 * time.Minute}}
}

// hostArch is the lxc arch name of this host.
func hostArch() string {
	switch runtime.GOARCH {
	case "386":
		return "i386"
	}
	return runtime.GOARCH // amd64, arm64
}

// parseIndex parses index-system lines into templates for arch.
func parseIndex(data io.Reader, base, arch string) []api.CTTemplate {
	var out []api.CTTemplate
	sc := bufio.NewScanner(data)
	for sc.Scan() {
		f := strings.Split(strings.TrimSpace(sc.Text()), ";")
		if len(f) != 6 || (arch != "" && f[2] != arch) {
			continue
		}
		distro, release, a, variant, build, path := f[0], f[1], f[2], f[3], f[4], f[5]
		if !strings.HasPrefix(path, "/") || strings.Contains(path, "..") {
			continue
		}
		date, _, _ := strings.Cut(build, "_")
		name := fmt.Sprintf("%s-%s-%s_%s_%s.tar.xz", distro, release, variant, date, a)
		if !strings.HasSuffix(path, "/") {
			path += "/"
		}
		out = append(out, api.CTTemplate{
			Name: name, OS: distro, Version: release, Arch: a,
			URL: base + path + "rootfs.tar.xz", Source: "lxc-images",
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func (t *templateIndex) list(ctx context.Context) ([]api.CTTemplate, error) {
	if t.URL == "" {
		return nil, api.Unavailable("lxc.template_index is not configured")
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.cache != nil && time.Since(t.fetched) < indexCacheTTL {
		return t.cache, nil
	}
	u, err := url.Parse(t.URL)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") {
		return nil, api.Unavailable("invalid lxc.template_index %q", t.URL)
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", t.URL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := t.Client.Do(req)
	if err != nil {
		if t.cache != nil {
			return t.cache, nil
		}
		return nil, api.Unavailable("template index: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, api.Unavailable("template index: HTTP %d", resp.StatusCode)
	}
	t.cache = parseIndex(io.LimitReader(resp.Body, 16<<20), u.Scheme+"://"+u.Host, hostArch())
	t.fetched = time.Now()
	return t.cache, nil
}

func (t *templateIndex) find(ctx context.Context, name string) (api.CTTemplate, error) {
	all, err := t.list(ctx)
	if err != nil {
		return api.CTTemplate{}, err
	}
	for _, x := range all {
		if x.Name == name {
			return x, nil
		}
	}
	return api.CTTemplate{}, api.NotFound("template %q is not in the index", name)
}

// fetchSHA256 reads the image's SHA256SUMS and returns the hash of file.
func (t *templateIndex) fetchSHA256(ctx context.Context, imageURL string) (string, error) {
	i := strings.LastIndexByte(imageURL, '/')
	sumsURL, file := imageURL[:i+1]+"SHA256SUMS", imageURL[i+1:]
	req, err := http.NewRequestWithContext(ctx, "GET", sumsURL, nil)
	if err != nil {
		return "", err
	}
	resp, err := t.Client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("%s: HTTP %d", sumsURL, resp.StatusCode)
	}
	sc := bufio.NewScanner(io.LimitReader(resp.Body, 1<<20))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) == 2 && strings.TrimPrefix(f[1], "*") == file && len(f[0]) == 64 {
			return strings.ToLower(f[0]), nil
		}
	}
	return "", fmt.Errorf("%s has no entry for %s", sumsURL, file)
}

// download fetches url into dest, verifying the SHA-256. The file appears
// at dest only when complete and verified.
func (t *templateIndex) download(ctx context.Context, srcURL, dest, want string, log tasks.Logger) error {
	if h, err := fileSHA256(dest); err == nil && h == want {
		log.Printf("%s already present (sha256 matches)", filepath.Base(dest))
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	tmp := dest + ".part"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	ok := false
	defer func() {
		if !ok {
			f.Close()
			os.Remove(tmp)
		}
	}()
	req, err := http.NewRequestWithContext(ctx, "GET", srcURL, nil)
	if err != nil {
		return err
	}
	resp, err := t.Client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: HTTP %d", srcURL, resp.StatusCode)
	}
	h := sha256.New()
	pw := &progressWriter{total: resp.ContentLength, log: log}
	n, err := io.Copy(io.MultiWriter(f, h, pw), resp.Body)
	if err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	got := hex.EncodeToString(h.Sum(nil))
	if got != want {
		return fmt.Errorf("sha256 mismatch: got %s, want %s", got, want)
	}
	if err := os.Rename(tmp, dest); err != nil {
		return err
	}
	ok = true
	log.Printf("downloaded %s (%d bytes, sha256 %s)", filepath.Base(dest), n, got)
	return nil
}

type progressWriter struct {
	total, n int64
	log      tasks.Logger
	lastPct  int
}

func (p *progressWriter) Write(b []byte) (int, error) {
	p.n += int64(len(b))
	if p.total > 0 {
		pct := int(p.n * 100 / p.total)
		p.log.Progress(float64(p.n) / float64(p.total))
		if pct/10 > p.lastPct/10 {
			p.log.Printf("%d%%", pct)
			p.lastPct = pct
		}
	}
	return len(b), nil
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func (m *Module) listTemplates(r *server.Request) (any, error) {
	return m.templates.list(r.Context())
}

type downloadRequest struct {
	Storage  string `json:"storage"`
	Template string `json:"template"`
}

func (m *Module) downloadTemplate(r *server.Request) (any, error) {
	if err := m.needStorage(); err != nil {
		return nil, err
	}
	var req downloadRequest
	if err := r.Decode(&req); err != nil {
		return nil, err
	}
	if req.Storage == "" || req.Template == "" {
		return nil, api.Validation(map[string]string{"storage": "required", "template": "required"})
	}
	if err := r.Check("/storage/"+req.Storage, auth.DatastoreAllocateTemplate); err != nil {
		return nil, err
	}
	if strings.ContainsAny(req.Template, "/:") {
		return nil, api.BadRequest("invalid template name")
	}
	sc, err := m.Storage.Get(r.Context(), req.Storage)
	if err != nil {
		return nil, err
	}
	if !hasContent(sc.Content, api.ContentVZTmpl) {
		return nil, api.BadRequest("storage %s does not allow content vztmpl", req.Storage)
	}
	tmpl, err := m.templates.find(r.Context(), req.Template)
	if err != nil {
		return nil, err
	}
	volid := req.Storage + ":vztmpl/" + tmpl.Name
	dest, _, err := m.Storage.Path(r.Context(), volid)
	if err != nil {
		return nil, err
	}
	upid, err := m.deps.Tasks.Start(r.Context(), tasks.Spec{Type: "vztmpldl", ID: req.Storage, User: r.Principal.ID()},
		func(ctx context.Context, log tasks.Logger) error {
			log.Printf("fetching SHA256SUMS for %s", tmpl.Name)
			want, err := m.templates.fetchSHA256(ctx, tmpl.URL)
			if err != nil {
				return err
			}
			log.Printf("downloading %s", tmpl.URL)
			if err := m.templates.download(ctx, tmpl.URL, dest, want, log); err != nil {
				return err
			}
			log.Printf("volume %s", volid)
			return nil
		})
	if err != nil {
		return nil, err
	}
	return api.TaskRef{UPID: upid}, nil
}
