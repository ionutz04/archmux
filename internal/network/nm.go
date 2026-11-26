// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package network

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/godbus/dbus/v5"

	"archmox.dev/archmox/internal/api"
)

const (
	nmDest        = "org.freedesktop.NetworkManager"
	nmPath        = "/org/freedesktop/NetworkManager"
	nmSettingsObj = "/org/freedesktop/NetworkManager/Settings"
	nmIface       = "org.freedesktop.NetworkManager"
	nmSettingsIf  = "org.freedesktop.NetworkManager.Settings"
	nmConnIf      = "org.freedesktop.NetworkManager.Settings.Connection"
	nmDeviceIf    = "org.freedesktop.NetworkManager.Device"

	// NM_CHECKPOINT_CREATE_FLAG_DELETE_NEW_CONNECTIONS
	nmCheckpointDeleteNew = 0x02

	nmDeviceActivated = 100
	nmDeviceFailed    = 120

	// NMDeviceType values used for port connection types.
	nmDevEthernet = 1
	nmDevDummy    = 22
)

// nmClient is a thin NetworkManager D-Bus client.
type nmClient struct {
	mu   sync.Mutex
	conn *dbus.Conn
}

func (c *nmClient) bus() (*dbus.Conn, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.conn != nil && c.conn.Connected() {
		return c.conn, nil
	}
	conn, err := dbus.ConnectSystemBus()
	if err != nil {
		return nil, api.Unavailable("system D-Bus: %v", err)
	}
	c.conn = conn
	return conn, nil
}

func (c *nmClient) call(ctx context.Context, path dbus.ObjectPath, method string, out []any, args ...any) error {
	conn, err := c.bus()
	if err != nil {
		return err
	}
	call := conn.Object(nmDest, path).CallWithContext(ctx, method, 0, args...)
	if call.Err != nil {
		return fmt.Errorf("NetworkManager %s: %w", method[strings.LastIndexByte(method, '.')+1:], call.Err)
	}
	if len(out) > 0 {
		return call.Store(out...)
	}
	return nil
}

func (c *nmClient) prop(ctx context.Context, path dbus.ObjectPath, name string) (dbus.Variant, error) {
	conn, err := c.bus()
	if err != nil {
		return dbus.Variant{}, err
	}
	var v dbus.Variant
	err = conn.Object(nmDest, path).CallWithContext(ctx, "org.freedesktop.DBus.Properties.Get", 0,
		name[:strings.LastIndexByte(name, '.')], name[strings.LastIndexByte(name, '.')+1:]).Store(&v)
	return v, err
}

// running reports whether NetworkManager owns its bus name.
func (c *nmClient) running(ctx context.Context) bool {
	conn, err := c.bus()
	if err != nil {
		return false
	}
	var has bool
	err = conn.BusObject().CallWithContext(ctx, "org.freedesktop.DBus.NameHasOwner", 0, nmDest).Store(&has)
	return err == nil && has
}

type nmSettings = map[string]map[string]dbus.Variant

// nmExisting is a stored NM connection.
type nmExisting struct {
	Path     dbus.ObjectPath
	ID       string
	UUID     string
	Iface    string
	User     map[string]string
	Settings nmSettings
}

func (e nmExisting) hash() string { return e.User[nmUserHash] }

func vstr(s nmSettings, sec, key string) string {
	if v, ok := s[sec][key]; ok {
		if x, ok := v.Value().(string); ok {
			return x
		}
	}
	return ""
}

func (c *nmClient) listConnections(ctx context.Context, prefix string) ([]nmExisting, error) {
	var paths []dbus.ObjectPath
	if err := c.call(ctx, nmSettingsObj, nmSettingsIf+".ListConnections", []any{&paths}); err != nil {
		return nil, err
	}
	var out []nmExisting
	for _, p := range paths {
		var s nmSettings
		if err := c.call(ctx, p, nmConnIf+".GetSettings", []any{&s}); err != nil {
			continue // deleted meanwhile
		}
		e := nmExisting{Path: p, ID: vstr(s, "connection", "id"), UUID: vstr(s, "connection", "uuid"), Iface: vstr(s, "connection", "interface-name"), Settings: s}
		if !strings.HasPrefix(e.ID, prefix) {
			continue
		}
		if v, ok := s["user"]["data"]; ok {
			e.User, _ = v.Value().(map[string]string)
		}
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// toDBus converts rendered settings into D-Bus variants.
func toDBus(s map[string]map[string]any, uuid string) nmSettings {
	out := nmSettings{}
	for sec, kv := range s {
		m := map[string]dbus.Variant{}
		for k, v := range kv {
			if ad, ok := v.([]map[string]any); ok {
				var arr []map[string]dbus.Variant
				for _, e := range ad {
					x := map[string]dbus.Variant{}
					for ek, ev := range e {
						x[ek] = dbus.MakeVariant(ev)
					}
					arr = append(arr, x)
				}
				m[k] = dbus.MakeVariant(arr)
				continue
			}
			m[k] = dbus.MakeVariant(v)
		}
		out[sec] = m
	}
	if uuid != "" {
		out["connection"]["uuid"] = dbus.MakeVariant(uuid)
	}
	return out
}

func (c *nmClient) add(ctx context.Context, s nmSettings) (dbus.ObjectPath, error) {
	var p dbus.ObjectPath
	err := c.call(ctx, nmSettingsObj, nmSettingsIf+".AddConnection", []any{&p}, s)
	return p, err
}

func (c *nmClient) update(ctx context.Context, p dbus.ObjectPath, s nmSettings) error {
	return c.call(ctx, p, nmConnIf+".Update", nil, s)
}

func (c *nmClient) delete(ctx context.Context, p dbus.ObjectPath) error {
	return c.call(ctx, p, nmConnIf+".Delete", nil)
}

func (c *nmClient) activate(ctx context.Context, p dbus.ObjectPath) error {
	var ac dbus.ObjectPath
	return c.call(ctx, nmPath, nmIface+".ActivateConnection", []any{&ac}, p, dbus.ObjectPath("/"), dbus.ObjectPath("/"))
}

// device returns the NM device for iface (ok=false if NM has none or it
// is not realized).
func (c *nmClient) device(ctx context.Context, iface string) (path dbus.ObjectPath, devType uint32, state uint32, ok bool) {
	var devs []dbus.ObjectPath
	if err := c.call(ctx, nmPath, nmIface+".GetAllDevices", []any{&devs}); err != nil {
		return "", 0, 0, false
	}
	for _, d := range devs {
		v, err := c.prop(ctx, d, nmDeviceIf+".Interface")
		if err != nil || v.Value() != iface {
			continue
		}
		if r, err := c.prop(ctx, d, nmDeviceIf+".Real"); err != nil || r.Value() != true {
			continue
		}
		t, _ := c.prop(ctx, d, nmDeviceIf+".DeviceType")
		st, _ := c.prop(ctx, d, nmDeviceIf+".State")
		tv, _ := t.Value().(uint32)
		sv, _ := st.Value().(uint32)
		return d, tv, sv, true
	}
	return "", 0, 0, false
}

// NM_SETTINGS_CONNECTION_FLAG_EXTERNAL: in-memory connections NM generates
// to reflect externally configured devices are not "foreign" user
// connections. (Auto-default "Wired connection N" profiles are only
// NM_GENERATED and do count: they carry the uplink.)
const nmConnFlagExternal = 0x8

// foreignConnection returns the id of a non-archmox, user-defined NM
// connection active on iface ("" if none).
func (c *nmClient) foreignConnection(ctx context.Context, iface string) string {
	dev, _, _, ok := c.device(ctx, iface)
	if !ok {
		return ""
	}
	v, err := c.prop(ctx, dev, nmDeviceIf+".ActiveConnection")
	if err != nil {
		return ""
	}
	ac, _ := v.Value().(dbus.ObjectPath)
	if ac == "" || ac == "/" {
		return ""
	}
	cv, err := c.prop(ctx, ac, "org.freedesktop.NetworkManager.Connection.Active.Connection")
	if err != nil {
		return ""
	}
	conn, _ := cv.Value().(dbus.ObjectPath)
	if conn == "" || conn == "/" {
		return ""
	}
	if fv, err := c.prop(ctx, conn, nmConnIf+".Flags"); err == nil {
		if f, ok := fv.Value().(uint32); ok && f&nmConnFlagExternal != 0 {
			return ""
		}
	}
	var s nmSettings
	if err := c.call(ctx, conn, nmConnIf+".GetSettings", []any{&s}); err != nil {
		return ""
	}
	id := vstr(s, "connection", "id")
	if strings.HasPrefix(id, ConnPrefix) {
		return ""
	}
	return id
}

// ForeignConnection implements foreignConnChecker for the validator.
func (b *NMBackend) ForeignConnection(ctx context.Context, iface string) string {
	return b.nm.foreignConnection(ctx, iface)
}

func (c *nmClient) checkpointCreate(ctx context.Context, devs []dbus.ObjectPath, timeout time.Duration) (dbus.ObjectPath, error) {
	var cp dbus.ObjectPath
	err := c.call(ctx, nmPath, nmIface+".CheckpointCreate", []any{&cp}, devs, uint32(timeout/time.Second), uint32(nmCheckpointDeleteNew))
	return cp, err
}

func (c *nmClient) checkpointRollback(ctx context.Context, cp dbus.ObjectPath) error {
	var res map[string]uint32
	return c.call(ctx, nmPath, nmIface+".CheckpointRollback", []any{&res}, cp)
}

func (c *nmClient) checkpointDestroy(ctx context.Context, cp dbus.ObjectPath) error {
	return c.call(ctx, nmPath, nmIface+".CheckpointDestroy", nil, cp)
}

// ---------------------------------------------------------------- backend

// NMBackend writes archmox interfaces as NetworkManager connections.
type NMBackend struct {
	nm   *nmClient
	host *HostInfo
	// ActivateTimeout bounds the wait for devices to become activated.
	ActivateTimeout time.Duration
}

func NewNMBackend(h *HostInfo) *NMBackend {
	return &NMBackend{nm: &nmClient{}, host: h, ActivateTimeout: 30 * time.Second}
}

func (b *NMBackend) Name() string { return "networkmanager" }

func (b *NMBackend) Available(ctx context.Context) bool { return b.nm.running(ctx) }

func (b *NMBackend) Current(ctx context.Context) ([]api.NetworkConfig, error) {
	conns, err := b.nm.listConnections(ctx, ConnPrefix)
	if err != nil {
		return nil, err
	}
	var out []api.NetworkConfig
	for _, e := range conns {
		raw := e.User[nmUserConfig]
		if raw == "" {
			continue // port connection or not ours
		}
		var c api.NetworkConfig
		if json.Unmarshal([]byte(raw), &c) != nil {
			continue
		}
		_, _, st, ok := b.nm.device(ctx, c.ID)
		c.Active = ok && st == nmDeviceActivated
		out = append(out, c)
	}
	return out, nil
}

func (b *NMBackend) portType(ctx context.Context) nmPortType {
	return func(iface string) string {
		if _, t, _, ok := b.nm.device(ctx, iface); ok && t == nmDevDummy {
			return "dummy"
		}
		return "802-3-ethernet"
	}
}

// nmPlan is the set of connection operations for a desired state.
type nmPlan struct {
	add    []nmConn
	update []nmUpdate
	del    []nmExisting
}

type nmUpdate struct {
	old nmExisting
	new nmConn
}

func (b *NMBackend) plan(ctx context.Context, desired []api.NetworkConfig) (nmPlan, error) {
	existing, err := b.nm.listConnections(ctx, ConnPrefix)
	if err != nil {
		return nmPlan{}, err
	}
	all := map[string]api.NetworkConfig{}
	for _, c := range desired {
		all[c.ID] = c
	}
	var want []nmConn
	ids := make([]string, 0, len(all))
	for id := range all {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	pt := b.portType(ctx)
	for _, id := range ids {
		want = append(want, renderNM(all[id], all, pt)...)
	}
	byID := map[string]nmExisting{}
	for _, e := range existing {
		byID[e.ID] = e
	}
	var p nmPlan
	seen := map[string]bool{}
	for _, w := range want {
		seen[w.ID] = true
		e, ok := byID[w.ID]
		switch {
		case !ok:
			p.add = append(p.add, w)
		case e.hash() != w.hash():
			p.update = append(p.update, nmUpdate{old: e, new: w})
		}
	}
	for _, e := range existing {
		if !seen[e.ID] {
			p.del = append(p.del, e)
		}
	}
	return p, nil
}

func (b *NMBackend) Diff(ctx context.Context, desired []api.NetworkConfig) (string, error) {
	p, err := b.plan(ctx, desired)
	if err != nil {
		return "", err
	}
	var sb strings.Builder
	for _, a := range p.add {
		fmt.Fprintf(&sb, "+ connection %s (%s %s)\n", a.ID, a.Settings["connection"]["type"], a.Iface)
	}
	for _, u := range p.update {
		fmt.Fprintf(&sb, "~ connection %s (%s)\n", u.new.ID, u.new.Iface)
	}
	for _, d := range p.del {
		fmt.Fprintf(&sb, "- connection %s (%s)\n", d.ID, d.Iface)
	}
	return sb.String(), nil
}

// nmCheckpointData is the backend-specific rollback state.
type nmCheckpointData struct {
	NMCheckpoint string       `json:"nm_checkpoint,omitempty"`
	Created      []string     `json:"created,omitempty"` // connection IDs added by the apply
	Previous     []nmSavedCon `json:"previous,omitempty"`
}

// nmSavedCon is a connection as it was before the apply (updated or deleted).
type nmSavedCon struct {
	ID       string          `json:"id"`
	UUID     string          `json:"uuid"`
	Hash     string          `json:"hash"`
	Iface    string          `json:"iface"`
	Port     bool            `json:"port"`
	Settings json.RawMessage `json:"settings"` // nmSettings via dbus.Variant JSON (see encodeSettings)
}

func (b *NMBackend) Apply(ctx context.Context, desired []api.NetworkConfig, opts ApplyOptions) (Checkpoint, error) {
	p, err := b.plan(ctx, desired)
	if err != nil {
		return Checkpoint{}, err
	}
	cd := nmCheckpointData{}
	// Devices whose current state the change touches: existing archmox
	// interfaces that change or go away, and NICs that get a new port
	// connection. Brand-new software devices need no checkpoint (they are
	// deleted by DELETE_NEW_CONNECTIONS / our own restore).
	var devs []dbus.ObjectPath
	seenDev := map[dbus.ObjectPath]bool{}
	addDev := func(iface string) {
		if d, _, _, ok := b.nm.device(ctx, iface); ok && !seenDev[d] {
			seenDev[d] = true
			devs = append(devs, d)
		}
	}
	for _, u := range p.update {
		addDev(u.old.Iface)
	}
	for _, d := range p.del {
		addDev(d.Iface)
	}
	for _, a := range p.add {
		if a.Port {
			addDev(a.Iface)
		}
	}
	if len(devs) > 0 {
		timeout := opts.RollbackTimeout
		if timeout <= 0 {
			timeout = 150 * time.Second
		}
		cp, err := b.nm.checkpointCreate(ctx, devs, timeout)
		if err != nil {
			return Checkpoint{}, err
		}
		cd.NMCheckpoint = string(cp)
	}
	for _, u := range p.update {
		cd.Previous = append(cd.Previous, saveCon(u.old))
	}
	for _, d := range p.del {
		cd.Previous = append(cd.Previous, saveCon(d))
	}
	cpOut := func() Checkpoint {
		data, _ := json.Marshal(cd)
		return Checkpoint{ID: cd.NMCheckpoint, Backend: b.Name(), Data: data}
	}

	// Delete ports before their controllers, then update, then add.
	sort.SliceStable(p.del, func(i, j int) bool { return p.del[i].User[nmUserOwner] != "" && p.del[j].User[nmUserOwner] == "" })
	for _, d := range p.del {
		if err := b.nm.delete(ctx, d.Path); err != nil {
			return cpOut(), err
		}
	}
	var activate []dbus.ObjectPath
	var waitFor []string
	for _, u := range p.update {
		if err := b.nm.update(ctx, u.old.Path, toDBus(u.new.Settings, u.old.UUID)); err != nil {
			return cpOut(), err
		}
		activate = append(activate, u.old.Path)
		if !u.new.Port {
			waitFor = append(waitFor, u.new.Iface)
		}
	}
	for _, a := range p.add {
		path, err := b.nm.add(ctx, toDBus(a.Settings, ""))
		if err != nil {
			return cpOut(), err
		}
		cd.Created = append(cd.Created, a.ID)
		activate = append(activate, path)
		if !a.Port {
			waitFor = append(waitFor, a.Iface)
		}
	}
	// Controllers come first in the rendered order; activate in that order.
	for _, path := range activate {
		if err := b.nm.activate(ctx, path); err != nil {
			return cpOut(), err
		}
	}
	if err := b.waitActive(ctx, waitFor); err != nil {
		return cpOut(), err
	}
	return cpOut(), nil
}

func (b *NMBackend) waitActive(ctx context.Context, ifaces []string) error {
	deadline := time.Now().Add(b.ActivateTimeout)
	for _, iface := range ifaces {
		for {
			_, _, st, ok := b.nm.device(ctx, iface)
			if ok && st == nmDeviceActivated {
				break
			}
			if ok && st == nmDeviceFailed {
				return fmt.Errorf("NetworkManager failed to activate %s", iface)
			}
			if time.Now().After(deadline) {
				return fmt.Errorf("timeout waiting for %s to become active (state %d)", iface, st)
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(250 * time.Millisecond):
			}
		}
	}
	return nil
}

func saveCon(e nmExisting) nmSavedCon {
	return nmSavedCon{ID: e.ID, UUID: e.UUID, Hash: e.hash(), Iface: e.Iface, Port: e.User[nmUserOwner] != "", Settings: encodeSettings(e.Settings)}
}

func (b *NMBackend) Restore(ctx context.Context, cp Checkpoint) error {
	var cd nmCheckpointData
	if len(cp.Data) > 0 {
		if err := json.Unmarshal(cp.Data, &cd); err != nil {
			return err
		}
	}
	var errs []error
	if cd.NMCheckpoint != "" {
		// May already be gone (rolled back by NM's own timeout).
		if err := b.nm.checkpointRollback(ctx, dbus.ObjectPath(cd.NMCheckpoint)); err != nil && !strings.Contains(err.Error(), "not exist") && !strings.Contains(err.Error(), "UnknownObject") && !strings.Contains(err.Error(), "No such") {
			errs = append(errs, err)
		}
	}
	existing, err := b.nm.listConnections(ctx, ConnPrefix)
	if err != nil {
		return errors.Join(append(errs, err)...)
	}
	byID := map[string]nmExisting{}
	for _, e := range existing {
		byID[e.ID] = e
	}
	for _, id := range cd.Created {
		if e, ok := byID[id]; ok {
			if err := b.nm.delete(ctx, e.Path); err != nil {
				errs = append(errs, err)
			}
			delete(byID, id)
		}
	}
	// Controllers before ports when re-adding.
	prev := append([]nmSavedCon(nil), cd.Previous...)
	sort.SliceStable(prev, func(i, j int) bool { return !prev[i].Port && prev[j].Port })
	var activate []dbus.ObjectPath
	for _, s := range prev {
		settings, err := decodeSettings(s.Settings)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if e, ok := byID[s.ID]; ok {
			if e.hash() == s.Hash {
				continue // already restored (NM checkpoint)
			}
			if err := b.nm.update(ctx, e.Path, settings); err != nil {
				errs = append(errs, err)
				continue
			}
			activate = append(activate, e.Path)
			continue
		}
		path, err := b.nm.add(ctx, settings)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		activate = append(activate, path)
	}
	for _, p := range activate {
		if err := b.nm.activate(ctx, p); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (b *NMBackend) Commit(ctx context.Context, cp Checkpoint) error {
	var cd nmCheckpointData
	if len(cp.Data) > 0 {
		_ = json.Unmarshal(cp.Data, &cd)
	}
	if cd.NMCheckpoint == "" {
		return nil
	}
	err := b.nm.checkpointDestroy(ctx, dbus.ObjectPath(cd.NMCheckpoint))
	if err != nil && (strings.Contains(err.Error(), "not exist") || strings.Contains(err.Error(), "UnknownObject")) {
		return nil
	}
	return err
}

// ---------------------------------------------------------------- settings (de)serialisation

// encodeSettings stores NM settings as JSON with D-Bus signatures so they
// can be re-added unchanged on restore.
func encodeSettings(s nmSettings) json.RawMessage {
	type sv struct {
		Sig string `json:"sig"`
		Val string `json:"val"` // dbus text format of the value
	}
	out := map[string]map[string]sv{}
	for sec, kv := range s {
		m := map[string]sv{}
		for k, v := range kv {
			m[k] = sv{Sig: v.Signature().String(), Val: v.String()}
		}
		out[sec] = m
	}
	b, _ := json.Marshal(out)
	return b
}

func decodeSettings(raw json.RawMessage) (nmSettings, error) {
	var in map[string]map[string]struct {
		Sig string `json:"sig"`
		Val string `json:"val"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return nil, err
	}
	out := nmSettings{}
	for sec, kv := range in {
		m := map[string]dbus.Variant{}
		for k, x := range kv {
			sig, err := dbus.ParseSignature(x.Sig)
			if err != nil {
				return nil, err
			}
			v, err := dbus.ParseVariant(x.Val, sig)
			if err != nil {
				return nil, fmt.Errorf("restore %s.%s: %w", sec, k, err)
			}
			m[k] = v
		}
		out[sec] = m
	}
	return out, nil
}
