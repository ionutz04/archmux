// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package network

import (
	"context"
	"fmt"
	"sort"
	"strings"
)

// DockerCompat keeps DOCKER-USER ACCEPT rules for archmox bridges
// (ARCHITECTURE §12.4). Docker sets FORWARD DROP; without these rules
// guests on archmox bridges cannot forward traffic. Each rule carries the
// comment "archmox:<bridge>" and only such rules are ever removed.
type DockerCompat struct {
	Mode string // auto | on | off
	Run  Runner
	// Tools are the iptables front-ends to manage (iptables, ip6tables).
	Tools []string
	// Exists reports whether an interface exists (rules of vanished
	// bridges are always cleaned up).
	Exists func(name string) bool
}

const dockerChain = "DOCKER-USER"

func dockerComment(br string) string { return "archmox:" + br }

// chainExists reports whether DOCKER-USER exists for tool.
func (d *DockerCompat) chainExists(ctx context.Context, tool string) bool {
	_, err := d.Run.Run(ctx, nil, tool, "-w", "5", "-S", dockerChain)
	return err == nil
}

// enabled reports whether rules should be managed for tool.
func (d *DockerCompat) enabled(ctx context.Context, tool string) bool {
	switch d.Mode {
	case "off":
		return false
	case "on":
		return true
	default:
		return d.chainExists(ctx, tool)
	}
}

// archmoxRules parses `iptables -S DOCKER-USER` and returns, per bridge,
// the rule specs (without the leading "-A DOCKER-USER") that archmox owns.
func archmoxRules(listing string) map[string][][]string {
	out := map[string][][]string{}
	for _, line := range strings.Split(listing, "\n") {
		fs := splitRule(line)
		if len(fs) < 2 || fs[0] != "-A" || fs[1] != dockerChain {
			continue
		}
		for i := 0; i+1 < len(fs); i++ {
			if fs[i] == "--comment" {
				c := strings.Trim(fs[i+1], `"`)
				if br, ok := strings.CutPrefix(c, "archmox:"); ok {
					out[br] = append(out[br], fs[2:])
				}
			}
		}
	}
	return out
}

// splitRule splits an iptables -S line honouring double quotes.
func splitRule(line string) []string {
	var out []string
	var cur strings.Builder
	inQ := false
	for _, r := range strings.TrimSpace(line) {
		switch {
		case r == '"':
			inQ = !inQ
		case r == ' ' && !inQ:
			if cur.Len() > 0 {
				out = append(out, cur.String())
				cur.Reset()
			}
		default:
			cur.WriteRune(r)
		}
	}
	if cur.Len() > 0 {
		out = append(out, cur.String())
	}
	return out
}

// Sync inserts missing archmox rules for bridges at the top of DOCKER-USER
// and removes archmox rules of other bridges when this daemon owns them
// (owned[br]) or the bridge no longer exists. Rules of bridges that exist
// but are unknown here (e.g. another archmox instance on the host) and all
// foreign rules are left alone.
func (d *DockerCompat) Sync(ctx context.Context, bridges []string, owned map[string]bool) error {
	want := map[string]bool{}
	for _, b := range bridges {
		if validIfName(b) {
			want[b] = true
		}
	}
	tools := d.Tools
	if len(tools) == 0 {
		tools = []string{"iptables", "ip6tables"}
	}
	var firstErr error
	for _, tool := range tools {
		if !d.enabled(ctx, tool) {
			continue
		}
		out, err := d.Run.Run(ctx, nil, tool, "-w", "5", "-S", dockerChain)
		if err != nil {
			if d.Mode == "on" && firstErr == nil {
				firstErr = fmt.Errorf("docker_compat=on but %s has no %s chain: %w", tool, dockerChain, err)
			}
			continue
		}
		have := archmoxRules(string(out))
		// remove rules for bridges no longer wanted (and malformed duplicates)
		names := make([]string, 0, len(have))
		for br := range have {
			names = append(names, br)
		}
		sort.Strings(names)
		for _, br := range names {
			rules := have[br]
			if want[br] && hasBoth(rules, br) && len(rules) == 2 {
				continue
			}
			if !want[br] && !owned[br] && d.Exists != nil && d.Exists(br) {
				continue
			}
			for _, spec := range rules {
				if _, err := d.Run.Run(ctx, nil, tool, append([]string{"-w", "5", "-D", dockerChain}, spec...)...); err != nil && firstErr == nil {
					firstErr = err
				}
			}
			delete(have, br)
		}
		wanted := make([]string, 0, len(want))
		for br := range want {
			wanted = append(wanted, br)
		}
		sort.Strings(wanted)
		for _, br := range wanted {
			if _, ok := have[br]; ok {
				continue
			}
			for _, dir := range []string{"-o", "-i"} {
				args := []string{"-w", "5", "-I", dockerChain, dir, br, "-m", "comment", "--comment", dockerComment(br), "-j", "ACCEPT"}
				if _, err := d.Run.Run(ctx, nil, tool, args...); err != nil && firstErr == nil {
					firstErr = err
				}
			}
		}
	}
	return firstErr
}

func hasBoth(rules [][]string, br string) bool {
	var in, out bool
	for _, r := range rules {
		for i := 0; i+1 < len(r); i++ {
			if r[i] == "-i" && r[i+1] == br {
				in = true
			}
			if r[i] == "-o" && r[i+1] == br {
				out = true
			}
		}
	}
	return in && out
}
