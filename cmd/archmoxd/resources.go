// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/store"
	"archmox.dev/archmox/internal/system"
)

// Live /cluster/resources sources for this node. The system module
// derives guest and storage rows from the store with status "unknown";
// these sources replace the rows of local guests and storages with live
// status and usage. Each source is bounded by sourceTimeout so a slow
// libvirt or storage backend cannot stall the resource list.
const sourceTimeout = 4 * time.Second

type vmStatuser interface {
	Status(ctx context.Context, vmid api.VMID) (api.VMStatus, error)
}

type ctStatuser interface {
	Status(ctx context.Context, vmid api.VMID) (api.CTStatus, error)
}

type storageStatuser interface {
	NodeStatus(ctx context.Context) ([]api.StorageStatus, error)
}

// guestDoc is the part of a guest config document the rows need.
type guestDoc struct {
	VMID     api.VMID `json:"vmid"`
	Name     string   `json:"name"`
	Hostname string   `json:"hostname"`
	Node     string   `json:"node"`
	Tags     []string `json:"tags"`
	Template bool     `json:"template"`
	Lock     string   `json:"lock"`
}

// localGuests lists the guest config documents of type gt placed on node.
func localGuests(ctx context.Context, st store.Store, gt api.GuestType, node string) ([]guestDoc, error) {
	ents, err := st.List(ctx, store.PrefixGuests+string(gt)+"/")
	if err != nil {
		return nil, err
	}
	var out []guestDoc
	for _, e := range ents {
		if !strings.HasSuffix(e.Key, "/config") {
			continue
		}
		var g guestDoc
		if json.Unmarshal(e.Value, &g) != nil || g.VMID == 0 || g.Node != node {
			continue
		}
		out = append(out, g)
	}
	return out, nil
}

// guestResources returns live rows for the local VMs and CTs. A nil
// driver skips that guest type; a failing status call leaves the
// store-derived row (status unknown) in place.
func guestResources(st store.Store, node string, vms vmStatuser, cts ctStatuser) system.ResourceSource {
	return func(ctx context.Context) ([]api.Resource, error) {
		if st == nil {
			return nil, nil
		}
		ctx, cancel := context.WithTimeout(ctx, sourceTimeout)
		defer cancel()
		var (
			mu  sync.Mutex
			out []api.Resource
			wg  sync.WaitGroup
			sem = make(chan struct{}, 8)
		)
		add := func(r api.Resource) {
			mu.Lock()
			out = append(out, r)
			mu.Unlock()
		}
		row := func(gt api.GuestType, g guestDoc) api.Resource {
			name := g.Name
			if name == "" {
				name = g.Hostname
			}
			return api.Resource{ID: fmt.Sprintf("%s/%d", gt, g.VMID), Type: string(gt), Node: g.Node, VMID: g.VMID,
				Name: name, Tags: g.Tags, Template: g.Template, Lock: g.Lock}
		}
		run := func(f func()) {
			wg.Add(1)
			go func() {
				defer wg.Done()
				select {
				case sem <- struct{}{}:
				case <-ctx.Done():
					return
				}
				defer func() { <-sem }()
				f()
			}()
		}
		if vms != nil {
			list, err := localGuests(ctx, st, api.GuestQEMU, node)
			if err != nil {
				return nil, err
			}
			for _, g := range list {
				run(func() {
					s, err := vms.Status(ctx, g.VMID)
					if err != nil {
						return
					}
					r := row(api.GuestQEMU, g)
					r.Status, r.CPU, r.MaxCPU, r.Mem, r.MaxMem = string(s.Status), s.CPU, s.CPUs, s.Mem, s.MaxMem
					r.Disk, r.MaxDisk, r.Uptime = s.Disk, s.MaxDisk, s.Uptime
					if s.Lock != "" {
						r.Lock = s.Lock
					}
					add(r)
				})
			}
		}
		if cts != nil {
			list, err := localGuests(ctx, st, api.GuestLXC, node)
			if err != nil {
				return nil, err
			}
			for _, g := range list {
				run(func() {
					s, err := cts.Status(ctx, g.VMID)
					if err != nil {
						return
					}
					r := row(api.GuestLXC, g)
					r.Status, r.CPU, r.MaxCPU, r.Mem, r.MaxMem = string(s.Status), s.CPU, s.CPUs, s.Mem, s.MaxMem
					r.Disk, r.MaxDisk, r.Uptime = s.Disk, s.MaxDisk, s.Uptime
					if s.Lock != "" {
						r.Lock = s.Lock
					}
					add(r)
				})
			}
		}
		wg.Wait()
		return out, nil
	}
}

// storageResources returns live rows (usage, availability) for the
// storages enabled on this node.
func storageResources(node string, sm storageStatuser) system.ResourceSource {
	return func(ctx context.Context) ([]api.Resource, error) {
		if sm == nil {
			return nil, nil
		}
		ctx, cancel := context.WithTimeout(ctx, sourceTimeout)
		defer cancel()
		list, err := sm.NodeStatus(ctx)
		if err != nil {
			return nil, err
		}
		out := make([]api.Resource, 0, len(list))
		for _, s := range list {
			status := "unknown"
			switch {
			case !s.Enabled:
				status = "disabled"
			case s.Active:
				status = "available"
			}
			out = append(out, api.Resource{ID: "storage/" + node + "/" + s.Storage, Type: "storage", Node: node,
				Storage: s.Storage, Name: s.Storage, Status: status, Disk: s.Used, MaxDisk: s.Total})
		}
		return out, nil
	}
}
