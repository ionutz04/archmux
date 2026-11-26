// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package ct

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/container"
)

// lxcTool drives the lxc-* command line tools (decision D3: no liblxc).
// Container names are the VMID; the lxc path is config lxc.path.
type lxcTool struct {
	Path  string // lxc.lxcpath (/var/lib/lxc)
	Run   Runner
	Units Units

	cpuMu   sync.Mutex
	lastCPU map[api.VMID]cpuSample
}

type cpuSample struct {
	usec uint64
	at   time.Time
}

// lxcInfo is the parsed output of `lxc-info`.
type lxcInfo struct {
	State string // RUNNING, STOPPED, FROZEN, ...
	PID   int
	IPs   []string
}

func (l *lxcTool) args(vmid api.VMID, extra ...string) []string {
	return append([]string{"-n", vmid.String(), "-P", l.Path}, extra...)
}

func (l *lxcTool) configPath(vmid api.VMID) string {
	return filepath.Join(l.Path, vmid.String(), "config")
}

// defined reports whether /var/lib/lxc/<vmid>/config exists.
func (l *lxcTool) defined(vmid api.VMID) bool {
	_, err := os.Stat(l.configPath(vmid))
	return err == nil
}

func (l *lxcTool) info(ctx context.Context, vmid api.VMID) (lxcInfo, error) {
	if !l.defined(vmid) {
		return lxcInfo{State: "STOPPED"}, nil
	}
	out, err := output(ctx, l.Run, "lxc-info", l.args(vmid, "-s", "-p", "-i", "-H")...)
	if err != nil {
		return lxcInfo{}, err
	}
	return parseLXCInfo(out), nil
}

func parseLXCInfo(out string) lxcInfo {
	var in lxcInfo
	sc := bufio.NewScanner(strings.NewReader(out))
	for sc.Scan() {
		k, v, ok := strings.Cut(sc.Text(), ":")
		if !ok {
			continue
		}
		v = strings.TrimSpace(v)
		switch strings.TrimSpace(k) {
		case "State":
			in.State = v
		case "PID":
			in.PID, _ = strconv.Atoi(v)
		case "IP":
			if v != "" {
				in.IPs = append(in.IPs, v)
			}
		}
	}
	return in
}

func guestStatus(state string) api.GuestStatus {
	switch state {
	case "RUNNING", "STARTING", "STOPPING":
		return api.StatusRunning
	case "FROZEN", "FREEZING", "THAWED":
		return api.StatusPaused
	case "STOPPED", "":
		return api.StatusStopped
	}
	return api.StatusUnknown
}

// start starts the unit and waits until lxc reports RUNNING.
func (l *lxcTool) start(ctx context.Context, vmid api.VMID) error {
	if err := l.Units.Start(ctx, vmid); err != nil {
		return err
	}
	deadline := time.Now().Add(60 * time.Second)
	for {
		in, err := l.info(ctx, vmid)
		if err == nil && in.State == "RUNNING" {
			return nil
		}
		st, _ := l.Units.ActiveState(ctx, vmid)
		if st == "failed" || st == "inactive" {
			return fmt.Errorf("container %d did not start (unit %s is %s; see journalctl -u %s)", vmid, UnitName(vmid), st, UnitName(vmid))
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("container %d not running after 60s (unit %s)", vmid, UnitName(vmid))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// waitStopped waits until lxc reports STOPPED and the unit has exited.
func (l *lxcTool) waitStopped(ctx context.Context, vmid api.VMID, max time.Duration) error {
	deadline := time.Now().Add(max)
	for {
		in, err := l.info(ctx, vmid)
		st, _ := l.Units.ActiveState(ctx, vmid)
		if err == nil && in.State == "STOPPED" && st != "active" && st != "deactivating" && st != "activating" {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("container %d still %s after %s (unit %s)", vmid, in.State, max, st)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func (l *lxcTool) stop(ctx context.Context, vmid api.VMID) error {
	in, err := l.info(ctx, vmid)
	if err != nil {
		return err
	}
	if in.State != "STOPPED" {
		if err := run(ctx, l.Run, "lxc-stop", l.args(vmid, "-k")...); err != nil {
			// It may have stopped in the meantime.
			if in2, e := l.info(ctx, vmid); e != nil || in2.State != "STOPPED" {
				return err
			}
		}
	}
	return l.waitStopped(ctx, vmid, 30*time.Second)
}

func (l *lxcTool) shutdown(ctx context.Context, vmid api.VMID, timeout time.Duration, force bool) error {
	in, err := l.info(ctx, vmid)
	if err != nil {
		return err
	}
	if in.State == "STOPPED" {
		return l.waitStopped(ctx, vmid, 10*time.Second)
	}
	if in.State == "FROZEN" {
		if err := l.unfreeze(ctx, vmid); err != nil {
			return err
		}
	}
	secs := int(timeout.Seconds())
	if secs <= 0 {
		secs = 60
	}
	a := l.args(vmid, "-t", strconv.Itoa(secs))
	if !force {
		a = append(a, "--nokill")
	}
	if err := run(ctx, l.Run, "lxc-stop", a...); err != nil {
		if in2, e := l.info(ctx, vmid); e == nil && in2.State == "STOPPED" {
			return l.waitStopped(ctx, vmid, 10*time.Second)
		}
		if !force {
			return fmt.Errorf("clean shutdown did not finish within %ds (use force_stop): %w", secs, err)
		}
		return err
	}
	return l.waitStopped(ctx, vmid, 30*time.Second)
}

func (l *lxcTool) freeze(ctx context.Context, vmid api.VMID) error {
	return run(ctx, l.Run, "lxc-freeze", l.args(vmid)...)
}

func (l *lxcTool) unfreeze(ctx context.Context, vmid api.VMID) error {
	return run(ctx, l.Run, "lxc-unfreeze", l.args(vmid)...)
}

// setCgroup changes a cgroup2 value of a running container.
func (l *lxcTool) setCgroup(ctx context.Context, vmid api.VMID, key, value string) error {
	return run(ctx, l.Run, "lxc-cgroup", l.args(vmid, key, value)...)
}

func (l *lxcTool) exec(ctx context.Context, vmid api.VMID, argv []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	if len(argv) == 0 {
		return -1, api.BadRequest("empty command")
	}
	a := l.args(vmid, "--clear-env", "--set-var", "PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin", "--")
	a = append(a, argv...)
	err := l.Run.Run(ctx, stdin, stdout, stderr, "lxc-attach", a...)
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode(), nil
	}
	if err != nil {
		return -1, err
	}
	return 0, nil
}

// cgroupDir returns the container's cgroup v2 directory from its init pid.
// systemd inside the container moves init into a child cgroup
// (init.scope), so the path is cut after the lxc payload component.
func cgroupDir(pid int, vmid api.VMID) (string, error) {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/cgroup", pid))
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(string(data), "\n") {
		rest, ok := strings.CutPrefix(line, "0::")
		if !ok {
			continue
		}
		return "/sys/fs/cgroup" + payloadCgroup(rest, vmid), nil
	}
	return "", errors.New("no cgroup v2 entry")
}

func payloadCgroup(p string, vmid api.VMID) string {
	parts := strings.Split(p, "/")
	want := "lxc.payload." + vmid.String()
	for i, s := range parts {
		if s == want || strings.HasSuffix(s, "payload."+vmid.String()) {
			return strings.Join(parts[:i+1], "/")
		}
	}
	return p
}

func readInt(path string) (int64, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	s := strings.TrimSpace(string(b))
	if s == "max" {
		return 0, false
	}
	n, err := strconv.ParseInt(s, 10, 64)
	return n, err == nil
}

func cpuUsageUsec(dir string) (uint64, bool) {
	b, err := os.ReadFile(filepath.Join(dir, "cpu.stat"))
	if err != nil {
		return 0, false
	}
	sc := bufio.NewScanner(bytes.NewReader(b))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) == 2 && f[0] == "usage_usec" {
			n, err := strconv.ParseUint(f[1], 10, 64)
			return n, err == nil
		}
	}
	return 0, false
}

// procUptime returns how long pid has been running, in seconds.
func procUptime(pid int) int64 {
	stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0
	}
	s := string(stat)
	i := strings.LastIndexByte(s, ')')
	if i < 0 {
		return 0
	}
	f := strings.Fields(s[i+1:])
	// fields after ')' start at field 3 (state); starttime is field 22.
	if len(f) < 20 {
		return 0
	}
	start, err := strconv.ParseInt(f[19], 10, 64)
	if err != nil {
		return 0
	}
	up, err := os.ReadFile("/proc/uptime")
	if err != nil {
		return 0
	}
	sec, err := strconv.ParseFloat(strings.Fields(string(up))[0], 64)
	if err != nil {
		return 0
	}
	const clkTck = 100 // USER_HZ on Linux
	d := int64(sec) - start/clkTck
	if d < 0 {
		return 0
	}
	return d
}

// fillRuntime adds cgroup, network and uptime stats of a running container.
func (l *lxcTool) fillRuntime(st *api.CTStatus, cfg api.CTConfig, in lxcInfo) {
	st.PID = in.PID
	st.IPs = in.IPs
	st.Uptime = procUptime(in.PID)
	dir, err := cgroupDir(in.PID, cfg.VMID)
	if err == nil {
		if v, ok := readInt(filepath.Join(dir, "memory.current")); ok {
			st.Mem = v
		}
		if v, ok := readInt(filepath.Join(dir, "memory.max")); ok {
			st.MaxMem = v
		}
		if v, ok := readInt(filepath.Join(dir, "memory.swap.current")); ok {
			st.Swap = v
		}
		if v, ok := readInt(filepath.Join(dir, "memory.swap.max")); ok {
			st.MaxSwap = v
		}
		if u, ok := cpuUsageUsec(dir); ok {
			st.CPU = l.cpuFraction(cfg.VMID, u, st.CPUs)
		}
	}
	for _, slot := range sortedSlots(cfg.Nets) {
		dev := vethName(cfg.VMID, slotIndex(slot))
		// Host side of the veth: host rx = container tx.
		if v, ok := readInt("/sys/class/net/" + dev + "/statistics/rx_bytes"); ok {
			st.NetOut += v
		}
		if v, ok := readInt("/sys/class/net/" + dev + "/statistics/tx_bytes"); ok {
			st.NetIn += v
		}
	}
}

// cpuFraction turns cumulative usage into a 0..1 share of the CT's CPUs
// since the previous sample.
func (l *lxcTool) cpuFraction(vmid api.VMID, usec uint64, cpus int) float64 {
	l.cpuMu.Lock()
	defer l.cpuMu.Unlock()
	if l.lastCPU == nil {
		l.lastCPU = map[api.VMID]cpuSample{}
	}
	now := time.Now()
	prev, ok := l.lastCPU[vmid]
	l.lastCPU[vmid] = cpuSample{usec: usec, at: now}
	if !ok || usec < prev.usec {
		return 0
	}
	el := now.Sub(prev.at).Microseconds()
	if el <= 0 || cpus <= 0 {
		return 0
	}
	f := float64(usec-prev.usec) / float64(el) / float64(cpus)
	if f > 1 {
		f = 1
	}
	return f
}

// ---------------------------------------------------------------- container.Driver

// Driver implements container.Driver for backup and the console layer.
type Driver struct{ m *Module }

var _ container.Driver = (*Driver)(nil)

func (d *Driver) Status(ctx context.Context, vmid api.VMID) (api.CTStatus, error) {
	if err := d.m.ready(); err != nil {
		return api.CTStatus{}, err
	}
	cfg, _, err := d.m.loadCT(ctx, vmid)
	if err != nil {
		return api.CTStatus{}, err
	}
	return d.m.status(ctx, cfg), nil
}

func (d *Driver) Start(ctx context.Context, vmid api.VMID) error {
	if err := d.m.ready(); err != nil {
		return err
	}
	return d.m.doStart(ctx, vmid, nopLog{})
}

func (d *Driver) Shutdown(ctx context.Context, vmid api.VMID, timeout time.Duration, forceStop bool) error {
	if err := d.m.ready(); err != nil {
		return err
	}
	return d.m.lxc.shutdown(ctx, vmid, timeout, forceStop)
}

func (d *Driver) Stop(ctx context.Context, vmid api.VMID) error {
	if err := d.m.ready(); err != nil {
		return err
	}
	return d.m.lxc.stop(ctx, vmid)
}

func (d *Driver) Freeze(ctx context.Context, vmid api.VMID) error {
	if err := d.m.ready(); err != nil {
		return err
	}
	return d.m.lxc.freeze(ctx, vmid)
}

func (d *Driver) Unfreeze(ctx context.Context, vmid api.VMID) error {
	if err := d.m.ready(); err != nil {
		return err
	}
	return d.m.lxc.unfreeze(ctx, vmid)
}

func (d *Driver) Exec(ctx context.Context, vmid api.VMID, argv []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	if err := d.m.ready(); err != nil {
		return -1, err
	}
	return d.m.lxc.exec(ctx, vmid, argv, stdin, stdout, stderr)
}

// RootfsPath returns the rootfs directory: the volume directory for
// directory volumes, /proc/<pid>/root for a running CT on an image or
// block volume.
func (d *Driver) RootfsPath(ctx context.Context, vmid api.VMID) (string, error) {
	if err := d.m.ready(); err != nil {
		return "", err
	}
	cfg, _, err := d.m.loadCT(ctx, vmid)
	if err != nil {
		return "", err
	}
	v, err := d.m.resolveVolume(ctx, cfg.RootFS.Volume)
	if err != nil {
		return "", err
	}
	if v.Kind == kindDir {
		return v.Path, nil
	}
	in, err := d.m.lxc.info(ctx, vmid)
	if err != nil {
		return "", err
	}
	if in.State == "RUNNING" && in.PID > 0 {
		return fmt.Sprintf("/proc/%d/root", in.PID), nil
	}
	return "", api.NotSupported("rootfs of CT %d is a %s volume and the CT is stopped", vmid, v.Kind)
}

type nopLog struct{}

func (nopLog) Printf(string, ...any) {}
func (nopLog) Progress(float64)      {}
