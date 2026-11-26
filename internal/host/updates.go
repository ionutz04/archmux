// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package host

// Package updates (M7): GET /nodes/{node}/updates lists pending pacman
// updates from `checkupdates` (pacman-contrib), which syncs a private copy
// of the sync databases (CHECKUPDATES_DB under the state dir) and never
// touches the system databases or packages. POST refreshes the list as a
// task. archmox never installs updates: there is deliberately no upgrade
// action; the UI and the notification tell the admin to run pacman -Syu.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/server"
	"archmox.dev/archmox/internal/tasks"
)

var updateLineRe = regexp.MustCompile(`^(\S+) (\S+) -> (\S+)$`)

// updatesCache is <state_dir>/updates.json.
type updatesCache struct {
	Checked time.Time           `json:"checked"`
	Updates []api.PackageUpdate `json:"updates"`
}

var updatesMu sync.Mutex

// affects classifies packages whose update matters for running guests.
func affects(name string) string {
	switch {
	case strings.HasPrefix(name, "qemu"), name == "edk2-ovmf", name == "swtpm", name == "seabios":
		return "qemu"
	case strings.HasPrefix(name, "libvirt"):
		return "libvirt"
	case regexp.MustCompile(`^linux(-lts|-zen|-hardened|-rt|-rt-lts)?$`).MatchString(name):
		return "kernel"
	case name == "lxc" || name == "lxcfs":
		return "lxc"
	case name == "archmox" || strings.HasPrefix(name, "archmox-"):
		return "archmox"
	}
	return ""
}

// ParseCheckupdates parses `checkupdates` output ("name old -> new").
func ParseCheckupdates(out string) []api.PackageUpdate {
	ups := []api.PackageUpdate{}
	for _, l := range strings.Split(out, "\n") {
		mm := updateLineRe.FindStringSubmatch(strings.TrimSpace(l))
		if mm == nil {
			continue
		}
		ups = append(ups, api.PackageUpdate{Name: mm[1], Old: mm[2], New: mm[3], Affects: affects(mm[1])})
	}
	return ups
}

func (m *Module) updatesPath() string {
	dir := os.TempDir()
	if m.deps != nil && m.deps.Config != nil {
		dir = m.deps.Config.Paths.StateDir
	}
	return filepath.Join(dir, "updates.json")
}

// checkUpdates runs checkupdates and stores the result.
func (m *Module) checkUpdates(ctx context.Context) (updatesCache, error) {
	updatesMu.Lock()
	defer updatesMu.Unlock()
	db := filepath.Join(filepath.Dir(m.updatesPath()), "checkupdates-db")
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	out, err := m.RunSlow(ctx, "env", "CHECKUPDATES_DB="+db, "checkupdates")
	if err != nil {
		var ee *exec.ExitError
		// Exit status 2 means "no updates".
		if !(errors.As(err, &ee) && ee.ExitCode() == 2) && !strings.Contains(err.Error(), "exit status 2") {
			msg := strings.TrimSpace(string(out))
			if strings.Contains(msg, "checkupdates: No such file") {
				msg = "checkupdates not found (pacman -S pacman-contrib)"
			}
			return updatesCache{}, fmt.Errorf("checkupdates: %v: %s", err, msg)
		}
		out = nil
	}
	c := updatesCache{Checked: time.Now().UTC(), Updates: ParseCheckupdates(string(out))}
	var prev updatesCache
	if b, err := os.ReadFile(m.updatesPath()); err == nil {
		_ = json.Unmarshal(b, &prev)
	}
	if b, err := json.Marshal(c); err == nil {
		tmp := m.updatesPath() + ".tmp"
		if os.WriteFile(tmp, b, 0o644) == nil {
			_ = os.Rename(tmp, m.updatesPath())
		}
	}
	m.publishUpdates(c.Updates, prev.Updates)
	return c, nil
}

// publishUpdates sends node.updates {count, new, affects}; "new" counts
// updates (name + version) not in the previous check, so notifications
// fire once per new update rather than on every refresh.
func (m *Module) publishUpdates(ups, prev []api.PackageUpdate) {
	if m.deps == nil || m.deps.Events == nil {
		return
	}
	seen := map[string]bool{}
	for _, u := range prev {
		seen[u.Name+" "+u.New] = true
	}
	var aff []string
	fresh := 0
	for _, u := range ups {
		if u.Affects != "" && !contains(aff, u.Affects) {
			aff = append(aff, u.Affects)
		}
		if !seen[u.Name+" "+u.New] {
			fresh++
		}
	}
	data, _ := json.Marshal(map[string]any{"count": len(ups), "new": fresh, "affects": aff})
	m.deps.Events.Publish(api.Event{Type: "node.updates", Node: m.deps.Node, ID: "node/" + m.deps.Node, Time: time.Now(), Data: data})
}

func (m *Module) listUpdates(req *server.Request) (any, error) {
	b, err := os.ReadFile(m.updatesPath())
	if err == nil {
		var c updatesCache
		if json.Unmarshal(b, &c) == nil && c.Updates != nil {
			return c.Updates, nil
		}
	}
	// Never checked on this node: check now (read-only for the system).
	c, err := m.checkUpdates(req.Context())
	if err != nil {
		return nil, api.Unavailable("%v", err)
	}
	return c.Updates, nil
}

func (m *Module) refreshUpdates(req *server.Request) (any, error) {
	upid, err := m.deps.Tasks.Start(req.Context(), tasks.Spec{Type: "updatecheck", ID: m.deps.Node, User: req.Principal.ID()},
		func(ctx context.Context, log tasks.Logger) error {
			log.Printf("checking for package updates (checkupdates; the system is not modified)")
			c, err := m.checkUpdates(ctx)
			if err != nil {
				return err
			}
			for _, u := range c.Updates {
				note := ""
				if u.Affects != "" {
					note = "  [" + u.Affects + "]"
				}
				log.Printf("%s %s -> %s%s", u.Name, u.Old, u.New, note)
			}
			log.Printf("%d update(s) available; install them with pacman -Syu on the node", len(c.Updates))
			return nil
		})
	if err != nil {
		return nil, err
	}
	return api.TaskRef{UPID: upid}, nil
}

// Changelog is the body of GET /nodes/{node}/updates/changelog.
type Changelog struct {
	Name    string            `json:"name"`
	Base    string            `json:"base"`
	Version string            `json:"version,omitempty"` // available version
	URL     string            `json:"url,omitempty"`     // upstream project
	Source  string            `json:"source,omitempty"`  // packaging history (web)
	Local   string            `json:"local,omitempty"`   // pacman -Qc of the installed package
	Commits []ChangelogCommit `json:"commits"`
	Error   string            `json:"error,omitempty"` // why the packaging history is missing
}

type ChangelogCommit struct {
	ID     string    `json:"id"`
	Date   time.Time `json:"date"`
	Author string    `json:"author"`
	Title  string    `json:"title"`
}

var pkgNameRe = regexp.MustCompile(`^[a-z0-9@._+-]+$`)

// ChangelogBaseURL is the Arch packaging GitLab (tests replace it).
var ChangelogBaseURL = "https://gitlab.archlinux.org"

func (m *Module) changelog(req *server.Request) (any, error) {
	name := req.HTTP.URL.Query().Get("name")
	if !pkgNameRe.MatchString(name) {
		return nil, api.Validation(map[string]string{"name": "a package name is required"})
	}
	ctx := req.Context()
	cl := Changelog{Name: name, Base: name, Commits: []ChangelogCommit{}}
	if out, err := m.Run(ctx, "expac", "-S", "%e\t%v\t%u", name); err == nil {
		f := strings.Split(strings.TrimSpace(strings.SplitN(string(out), "\n", 2)[0]), "\t")
		if len(f) == 3 && f[0] != "" {
			cl.Base, cl.Version, cl.URL = f[0], f[1], f[2]
		}
	} else if out, err := m.Run(ctx, "pacman", "-Si", name); err == nil {
		for _, l := range strings.Split(string(out), "\n") {
			k, v, _ := strings.Cut(l, ":")
			switch strings.TrimSpace(k) {
			case "Version":
				cl.Version = strings.TrimSpace(v)
			case "URL":
				cl.URL = strings.TrimSpace(v)
			}
		}
	}
	if out, err := m.Run(ctx, "pacman", "-Qc", name); err == nil {
		cl.Local = strings.TrimSpace(string(out))
	}
	project := "archlinux/packaging/packages/" + strings.ReplaceAll(cl.Base, "+", "plus")
	cl.Source = ChangelogBaseURL + "/" + project + "/-/commits/main"
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	u := ChangelogBaseURL + "/api/v4/projects/" + url.PathEscape(project) + "/repository/commits?per_page=20"
	hreq, _ := http.NewRequestWithContext(cctx, http.MethodGet, u, nil)
	hreq.Header.Set("User-Agent", "archmox")
	resp, err := http.DefaultClient.Do(hreq)
	if err != nil {
		cl.Error = err.Error()
		return cl, nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		cl.Error = fmt.Sprintf("packaging history not available (%s); the package may not come from the Arch repositories", resp.Status)
		return cl, nil
	}
	var commits []struct {
		ShortID    string    `json:"short_id"`
		Title      string    `json:"title"`
		AuthorName string    `json:"author_name"`
		Created    time.Time `json:"created_at"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&commits); err != nil {
		cl.Error = err.Error()
		return cl, nil
	}
	for _, c := range commits {
		cl.Commits = append(cl.Commits, ChangelogCommit{ID: c.ShortID, Date: c.Created, Author: c.AuthorName, Title: c.Title})
	}
	return cl, nil
}
