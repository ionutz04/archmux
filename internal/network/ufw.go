// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package network

import (
	"context"
	"sort"
	"strings"
)

// UFW keeps one "allow in on <bridge>" rule per bridge or libvirt network
// that archmox itself created (config network.ufw_allow_bridges). With ufw
// active and its default "deny incoming", guests on a new bridge cannot
// reach the host's dnsmasq (DHCP/DNS) without it.
//
// Ownership: each rule is added with the comment "archmox:<bridge>" and
// only rules carrying that comment are ever deleted. A rule the admin
// added by hand for the same interface is never touched (ufw then skips
// archmox's duplicate, so it never gets the comment). No other ufw rule,
// policy or the enabled state is changed. Adopted libvirt networks
// (default, sportradar) are not archmox-created and get no rule.
type UFW struct {
	// Mode: nil = auto (manage the rules when ufw is active), true = the
	// same (nothing to do while ufw is inactive), false = never run ufw.
	Mode *bool
	Run  Runner
}

func ufwComment(br string) string { return "archmox:" + br }

// Enabled reports whether rules are managed now.
func (u *UFW) Enabled(ctx context.Context) bool {
	if u == nil || u.Run == nil || (u.Mode != nil && !*u.Mode) {
		return false
	}
	out, err := u.Run.Run(ctx, nil, "ufw", "status")
	return err == nil && strings.Contains(string(out), "Status: active")
}

// Owned returns the interfaces that have an archmox-commented allow rule,
// from `ufw show added` (lines like
// "ufw allow in on amxbr0 comment 'archmox:amxbr0'").
func (u *UFW) Owned(ctx context.Context) (map[string]bool, error) {
	out, err := u.Run.Run(ctx, nil, "ufw", "show", "added")
	if err != nil {
		return nil, err
	}
	return parseUFWAdded(string(out)), nil
}

func parseUFWAdded(listing string) map[string]bool {
	owned := map[string]bool{}
	for _, line := range strings.Split(listing, "\n") {
		f := strings.Fields(line)
		// ufw allow in on <if> comment '<c>'
		if len(f) < 7 || f[0] != "ufw" || f[1] != "allow" || f[2] != "in" || f[3] != "on" || f[5] != "comment" {
			continue
		}
		br := f[4]
		if strings.Trim(strings.Join(f[6:], " "), `'"`) == ufwComment(br) {
			owned[br] = true
		}
	}
	return owned
}

// Allow adds the rule for br unless it exists.
func (u *UFW) Allow(ctx context.Context, br string) error {
	return u.Sync(ctx, []string{br}, nil)
}

// Remove deletes archmox's rule for br, if archmox added one.
func (u *UFW) Remove(ctx context.Context, br string) error {
	return u.Sync(ctx, nil, map[string]bool{br: true})
}

// Sync adds the rule for every interface in want and deletes the
// archmox rules of the interfaces in owned that are not in want. Rules of
// interfaces in neither set are left alone.
func (u *UFW) Sync(ctx context.Context, want []string, owned map[string]bool) error {
	if !u.Enabled(ctx) {
		return nil
	}
	have, err := u.Owned(ctx)
	if err != nil {
		return err
	}
	wanted := map[string]bool{}
	var firstErr error
	keep := func(err error) {
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}
	for _, br := range want {
		if !validIfName(br) {
			continue
		}
		wanted[br] = true
		if have[br] {
			continue
		}
		_, err := u.Run.Run(ctx, nil, "ufw", "allow", "in", "on", br, "comment", ufwComment(br))
		keep(err)
	}
	names := make([]string, 0, len(owned))
	for br := range owned {
		names = append(names, br)
	}
	sort.Strings(names)
	for _, br := range names {
		if wanted[br] || !have[br] || !validIfName(br) {
			continue
		}
		// ufw keeps at most one identical rule, so this is the commented one.
		_, err := u.Run.Run(ctx, nil, "ufw", "delete", "allow", "in", "on", br)
		keep(err)
	}
	return firstErr
}
