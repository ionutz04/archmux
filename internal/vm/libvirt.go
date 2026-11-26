// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package vm

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/digitalocean/go-libvirt"
	"github.com/digitalocean/go-libvirt/socket/dialers"

	"archmox.dev/archmox/internal/api"
)

// Candidate libvirt sockets when config leaves libvirt.socket empty
// (monolithic libvirtd first, then the modular QEMU daemon).
var defaultSockets = []string{"/run/libvirt/libvirt-sock", "/run/libvirt/virtqemud-sock"}

// conn is a lazily (re)connected go-libvirt client. go-libvirt clients are
// not reusable after a disconnect, so every operation goes through get().
type conn struct {
	socket string
	uri    libvirt.ConnectURI
	log    *slog.Logger

	mu   sync.Mutex
	l    *libvirt.Libvirt
	caps *capabilities
}

func newConn(socket, uri string, log *slog.Logger) *conn {
	if uri == "" {
		uri = string(libvirt.QEMUSystem)
	}
	return &conn{socket: socket, uri: libvirt.ConnectURI(uri), log: log}
}

func (c *conn) socketPath() (string, error) {
	if c.socket != "" {
		return c.socket, nil
	}
	for _, s := range defaultSockets {
		if _, err := os.Stat(s); err == nil {
			return s, nil
		}
	}
	return "", api.Unavailable("no libvirt socket found (%s)", strings.Join(defaultSockets, ", "))
}

// get returns a connected client, dialing if needed.
func (c *conn) get(ctx context.Context) (*libvirt.Libvirt, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.l != nil && c.l.IsConnected() {
		return c.l, nil
	}
	c.l = nil
	sock, err := c.socketPath()
	if err != nil {
		return nil, err
	}
	l := libvirt.NewWithDialer(dialers.NewLocal(dialers.WithSocket(sock), dialers.WithLocalTimeout(5*time.Second)))
	if err := l.ConnectToURI(c.uri); err != nil {
		return nil, api.Unavailable("libvirt: connect %s: %v", sock, err)
	}
	c.l = l
	if c.log != nil {
		c.log.Info("libvirt connected", "socket", sock, "uri", string(c.uri))
	}
	return l, nil
}

func (c *conn) close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.l != nil {
		_ = c.l.Disconnect()
		c.l = nil
	}
}

// lvErr maps libvirt errors to API errors.
func lvErr(err error) error {
	if err == nil {
		return nil
	}
	var ae *api.Error
	if errors.As(err, &ae) {
		return ae
	}
	var le libvirt.Error
	if errors.As(err, &le) {
		switch libvirt.ErrorNumber(le.Code) {
		case libvirt.ErrNoDomain, libvirt.ErrNoDomainSnapshot, libvirt.ErrNoNetwork, libvirt.ErrNoDomainMetadata:
			return api.NotFound("libvirt: %s", le.Message)
		case libvirt.ErrOperationInvalid:
			return api.Conflict("libvirt: %s", le.Message)
		case libvirt.ErrAgentUnresponsive, libvirt.ErrOperationTimeout:
			return api.Unavailable("libvirt: %s", le.Message)
		case libvirt.ErrNoSupport, libvirt.ErrOperationUnsupported, libvirt.ErrConfigUnsupported:
			return api.NotSupported("libvirt: %s", le.Message)
		case libvirt.ErrXMLError, libvirt.ErrInvalidArg, libvirt.ErrXMLDetail:
			return api.BadRequest("libvirt: %s", le.Message)
		}
		return api.Errorf(500, api.CodeInternal, "libvirt: %s", le.Message)
	}
	if errors.Is(err, os.ErrDeadlineExceeded) || strings.Contains(err.Error(), "connection") {
		return api.Unavailable("libvirt: %v", err)
	}
	return err
}

// domain looks a domain up by name.
func (c *conn) domain(ctx context.Context, name string) (*libvirt.Libvirt, libvirt.Domain, error) {
	l, err := c.get(ctx)
	if err != nil {
		return nil, libvirt.Domain{}, err
	}
	d, err := l.DomainLookupByName(name)
	if err != nil {
		return nil, libvirt.Domain{}, lvErr(err)
	}
	return l, d, nil
}

// state returns the libvirt state of a domain (Nostate for unknown domains).
func (c *conn) state(ctx context.Context, name string) (libvirt.DomainState, error) {
	l, d, err := c.domain(ctx, name)
	if err != nil {
		return libvirt.DomainNostate, err
	}
	st, _, err := l.DomainGetState(d, 0)
	if err != nil {
		return libvirt.DomainNostate, lvErr(err)
	}
	return libvirt.DomainState(st), nil
}

func guestStatus(st libvirt.DomainState) api.GuestStatus {
	switch st {
	case libvirt.DomainRunning, libvirt.DomainBlocked, libvirt.DomainShutdown:
		return api.StatusRunning
	case libvirt.DomainPaused, libvirt.DomainPmsuspended:
		return api.StatusPaused
	case libvirt.DomainShutoff, libvirt.DomainCrashed:
		return api.StatusStopped
	}
	return api.StatusUnknown
}

func isActive(st libvirt.DomainState) bool {
	return guestStatus(st) == api.StatusRunning || guestStatus(st) == api.StatusPaused
}

// xmlInactive returns the persistent definition (inactive + secure).
func (c *conn) xmlInactive(ctx context.Context, name string) (string, error) {
	l, d, err := c.domain(ctx, name)
	if err != nil {
		return "", err
	}
	x, err := l.DomainGetXMLDesc(d, libvirt.DomainXMLInactive|libvirt.DomainXMLSecure)
	return x, lvErr(err)
}

func (c *conn) xmlLive(ctx context.Context, name string) (string, error) {
	l, d, err := c.domain(ctx, name)
	if err != nil {
		return "", err
	}
	x, err := l.DomainGetXMLDesc(d, libvirt.DomainXMLSecure)
	return x, lvErr(err)
}

func uuidString(u libvirt.UUID) string {
	return fmt.Sprintf("%x-%x-%x-%x-%x", u[0:4], u[4:6], u[6:8], u[8:10], u[10:16])
}

// ---------------------------------------------------------------- capabilities

// capabilities caches what QEMU offers: canonical machine types and versions.
type capabilities struct {
	machines  map[string]string // alias (q35, pc) -> canonical
	all       []string
	loaded    time.Time
	hvVersion string
	libVer    string
}

var machineRe = regexp.MustCompile(`<machine([^>]*)>([^<]+)</machine>`)

func (c *conn) capabilities(ctx context.Context) (*capabilities, error) {
	c.mu.Lock()
	cached := c.caps
	c.mu.Unlock()
	if cached != nil && time.Since(cached.loaded) < time.Hour {
		return cached, nil
	}
	l, err := c.get(ctx)
	if err != nil {
		return nil, err
	}
	x, err := l.ConnectGetCapabilities()
	if err != nil {
		return nil, lvErr(err)
	}
	caps := &capabilities{machines: map[string]string{}, loaded: time.Now()}
	// Only the x86_64 guest section matters here; capabilities list each
	// arch's machines and the kvm domain repeats them.
	start := strings.Index(x, "<arch name='x86_64'>")
	if start < 0 {
		start = 0
	}
	seg := x[start:]
	if end := strings.Index(seg, "</guest>"); end > 0 {
		seg = seg[:end]
	}
	seen := map[string]bool{}
	for _, m := range machineRe.FindAllStringSubmatch(seg, -1) {
		attrs, name := m[1], strings.TrimSpace(m[2])
		if strings.Contains(attrs, "canonical=") {
			if i := strings.Index(attrs, "canonical='"); i >= 0 {
				rest := attrs[i+len("canonical='"):]
				caps.machines[name] = rest[:strings.IndexByte(rest, '\'')]
			}
			continue
		}
		if !seen[name] {
			seen[name] = true
			caps.all = append(caps.all, name)
		}
	}
	sort.Strings(caps.all)
	if hv, err := l.ConnectGetVersion(); err == nil {
		caps.hvVersion = fmtVersion(hv)
	}
	if lv, err := l.ConnectGetLibVersion(); err == nil {
		caps.libVer = fmtVersion(lv)
	}
	c.mu.Lock()
	c.caps = caps
	c.mu.Unlock()
	return caps, nil
}

func fmtVersion(v uint64) string {
	return fmt.Sprintf("%d.%d.%d", v/1000000, (v/1000)%1000, v%1000)
}

// pinMachine resolves "q35"/"i440fx"/"pc" to the canonical, versioned
// machine type (VM-27). Already pinned names are validated and returned.
func (c *conn) pinMachine(ctx context.Context, m string) (string, error) {
	if m == "" {
		m = "q35"
	}
	alias := m
	if m == "i440fx" {
		alias = "pc"
	}
	caps, err := c.capabilities(ctx)
	if err != nil {
		return "", err
	}
	if canon, ok := caps.machines[alias]; ok {
		return canon, nil
	}
	for _, n := range caps.all {
		if n == m {
			return m, nil
		}
	}
	return "", api.BadRequest("machine type %q is not offered by QEMU", m)
}

// qemuVersion returns the hypervisor version string (e.g. "11.1.2").
func (c *conn) qemuVersion(ctx context.Context) string {
	caps, err := c.capabilities(ctx)
	if err != nil {
		return ""
	}
	return caps.hvVersion
}

// domainPID finds the QEMU process of a running domain: libvirt's pid file
// when readable (root), else a /proc scan for "-name guest=<name>,".
func domainPID(name string) int {
	for _, p := range []string{"/run/libvirt/qemu/" + name + ".pid", "/var/run/libvirt/qemu/" + name + ".pid"} {
		if b, err := os.ReadFile(p); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil {
				return pid
			}
		}
	}
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return 0
	}
	needle := "guest=" + name + ","
	needleEnd := "guest=" + name + "\x00"
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		b, err := os.ReadFile("/proc/" + e.Name() + "/cmdline")
		if err != nil || len(b) == 0 {
			continue
		}
		s := string(b)
		if !strings.Contains(s, "qemu-system") {
			continue
		}
		if strings.Contains(s, needle) || strings.Contains(s, needleEnd) {
			return pid
		}
	}
	return 0
}
