// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package firewall

import (
	"fmt"
	"strconv"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/auth"
	"archmox.dev/archmox/internal/server"
	"archmox.dev/archmox/internal/store"
)

// level identifies where rules live.
type level struct {
	key   string
	guest int // 0 for the node level
}

func (m *Module) Routes(r server.Router) {
	clAudit := server.Perm{Path: "/", Privs: []auth.Priv{auth.SysAudit}}
	clMod := server.Perm{Path: "/", Privs: []auth.Priv{auth.SysModify}}
	ndAudit := server.Perm{Path: "/nodes/{node}", Privs: []auth.Priv{auth.SysAudit}}
	ndMod := server.Perm{Path: "/nodes/{node}", Privs: []auth.Priv{auth.SysModify}}
	gAudit := server.Perm{Path: "/vms/{vmid}", Privs: []auth.Priv{auth.VMAudit}}
	gMod := server.Perm{Path: "/vms/{vmid}", Privs: []auth.Priv{auth.VMConfigNetwork}}
	add := func(method, pattern string, perm server.Perm, nodeLocal bool, h server.Handler) {
		r.Add(server.Route{Method: method, Pattern: pattern, Perm: perm, NodeLocal: nodeLocal, Handler: h, Summary: "firewall"})
	}

	// cluster (datacenter) level
	add("GET", "/cluster/firewall/options", clAudit, false, m.hClusterOptions)
	add("PUT", "/cluster/firewall/options", clMod, false, m.hSetClusterOptions)
	add("GET", "/cluster/firewall/rules", clAudit, false, func(r *server.Request) (any, error) {
		d, _, err := m.loadCluster(r.Context())
		return withPos(d.Rules), err
	})
	add("POST", "/cluster/firewall/rules", clMod, false, func(r *server.Request) (any, error) {
		return m.clusterRuleOp(r, "", -1)
	})
	add("PUT", "/cluster/firewall/rules/{pos}", clMod, false, func(r *server.Request) (any, error) {
		return m.clusterRuleOp(r, "", posOf(r))
	})
	add("DELETE", "/cluster/firewall/rules/{pos}", clMod, false, func(r *server.Request) (any, error) {
		return m.clusterRuleDelete(r, "", posOf(r))
	})
	add("GET", "/cluster/firewall/macros", server.Perm{}, false, func(*server.Request) (any, error) { return MacroList(), nil })

	// security groups
	add("GET", "/cluster/firewall/groups", clAudit, false, m.hListGroups)
	add("POST", "/cluster/firewall/groups", clMod, false, m.hCreateGroup)
	add("GET", "/cluster/firewall/groups/{group}", clAudit, false, func(r *server.Request) (any, error) {
		d, _, err := m.loadCluster(r.Context())
		if err != nil {
			return nil, err
		}
		g, ok := d.Groups[r.PathValue("group")]
		if !ok {
			return nil, api.NotFound("security group %s not found", r.PathValue("group"))
		}
		return withPos(g.Rules), nil
	})
	add("POST", "/cluster/firewall/groups/{group}", clMod, false, func(r *server.Request) (any, error) {
		return m.clusterRuleOp(r, r.PathValue("group"), -1)
	})
	add("DELETE", "/cluster/firewall/groups/{group}", clMod, false, m.hDeleteGroup)
	add("PUT", "/cluster/firewall/groups/{group}/{pos}", clMod, false, func(r *server.Request) (any, error) {
		return m.clusterRuleOp(r, r.PathValue("group"), posOf(r))
	})
	add("DELETE", "/cluster/firewall/groups/{group}/{pos}", clMod, false, func(r *server.Request) (any, error) {
		return m.clusterRuleDelete(r, r.PathValue("group"), posOf(r))
	})

	// IP sets
	add("GET", "/cluster/firewall/ipset", clAudit, false, m.hListIPSets)
	add("POST", "/cluster/firewall/ipset", clMod, false, m.hCreateIPSet)
	add("GET", "/cluster/firewall/ipset/{name}", clAudit, false, func(r *server.Request) (any, error) {
		d, _, err := m.loadCluster(r.Context())
		if err != nil {
			return nil, err
		}
		s, ok := d.IPSets[r.PathValue("name")]
		if !ok {
			return nil, api.NotFound("IP set %s not found", r.PathValue("name"))
		}
		if s.Entries == nil {
			return []api.IPSetEntry{}, nil
		}
		return s.Entries, nil
	})
	add("POST", "/cluster/firewall/ipset/{name}", clMod, false, m.hAddIPSetEntry)
	add("DELETE", "/cluster/firewall/ipset/{name}", clMod, false, m.hDeleteIPSet)
	add("DELETE", "/cluster/firewall/ipset/{name}/{cidr}", clMod, false, m.hDeleteIPSetEntry)

	// node level
	nodeLevel := func(r *server.Request) level { return level{key: store.KeyFirewallNode(r.Node)} }
	add("GET", "/nodes/{node}/firewall/options", ndAudit, true, func(r *server.Request) (any, error) {
		return m.levelOptions(r, nodeLevel(r))
	})
	add("PUT", "/nodes/{node}/firewall/options", ndMod, true, func(r *server.Request) (any, error) {
		return m.setLevelOptions(r, nodeLevel(r))
	})
	add("GET", "/nodes/{node}/firewall/rules", ndAudit, true, func(r *server.Request) (any, error) {
		d, _, err := m.loadLevel(r.Context(), nodeLevel(r).key)
		return withPos(d.Rules), err
	})
	add("POST", "/nodes/{node}/firewall/rules", ndMod, true, func(r *server.Request) (any, error) {
		return m.levelRuleOp(r, nodeLevel(r), -1)
	})
	add("PUT", "/nodes/{node}/firewall/rules/{pos}", ndMod, true, func(r *server.Request) (any, error) {
		return m.levelRuleOp(r, nodeLevel(r), posOf(r))
	})
	add("DELETE", "/nodes/{node}/firewall/rules/{pos}", ndMod, true, func(r *server.Request) (any, error) {
		return m.levelRuleDelete(r, nodeLevel(r), posOf(r))
	})
	add("GET", "/nodes/{node}/firewall/log", server.Perm{Path: "/nodes/{node}", Privs: []auth.Priv{auth.SysSyslog}}, true, func(r *server.Request) (any, error) {
		limit, _ := strconv.Atoi(r.HTTP.URL.Query().Get("limit"))
		return m.Log(r.Context(), limit)
	})
	add("GET", "/nodes/{node}/firewall/ruleset", ndAudit, true, func(r *server.Request) (any, error) {
		return m.Ruleset(r.Context())
	})

	// guest level
	guestLevel := func(r *server.Request) (level, error) {
		gt := r.PathValue("guesttype")
		if gt != string(api.GuestQEMU) && gt != string(api.GuestLXC) {
			return level{}, api.NotFound("unknown guest type %s", gt)
		}
		id, err := r.VMID()
		if err != nil {
			return level{}, api.BadRequest("%v", err)
		}
		return level{key: store.KeyFirewallGuest(int(id)), guest: int(id)}, nil
	}
	withGuest := func(fn func(*server.Request, level) (any, error)) server.Handler {
		return func(r *server.Request) (any, error) {
			l, err := guestLevel(r)
			if err != nil {
				return nil, err
			}
			return fn(r, l)
		}
	}
	add("GET", "/nodes/{node}/{guesttype}/{vmid}/firewall/options", gAudit, true, withGuest(m.levelOptions))
	add("PUT", "/nodes/{node}/{guesttype}/{vmid}/firewall/options", gMod, true, withGuest(m.setLevelOptions))
	add("GET", "/nodes/{node}/{guesttype}/{vmid}/firewall/rules", gAudit, true, withGuest(func(r *server.Request, l level) (any, error) {
		d, _, err := m.loadLevel(r.Context(), l.key)
		return withPos(d.Rules), err
	}))
	add("POST", "/nodes/{node}/{guesttype}/{vmid}/firewall/rules", gMod, true, withGuest(func(r *server.Request, l level) (any, error) {
		return m.levelRuleOp(r, l, -1)
	}))
	add("PUT", "/nodes/{node}/{guesttype}/{vmid}/firewall/rules/{pos}", gMod, true, withGuest(func(r *server.Request, l level) (any, error) {
		return m.levelRuleOp(r, l, posOf(r))
	}))
	add("DELETE", "/nodes/{node}/{guesttype}/{vmid}/firewall/rules/{pos}", gMod, true, withGuest(func(r *server.Request, l level) (any, error) {
		return m.levelRuleDelete(r, l, posOf(r))
	}))
}

func (m *Module) ready() error {
	if m.st == nil {
		return api.Unavailable("firewall module not initialised")
	}
	return nil
}

func posOf(r *server.Request) int {
	p, err := strconv.Atoi(r.PathValue("pos"))
	if err != nil || p < 0 {
		return -2
	}
	return p
}

func withPos(rules []api.FirewallRule) []api.FirewallRule {
	out := make([]api.FirewallRule, len(rules))
	for i, r := range rules {
		r.Pos = i
		out[i] = r
	}
	return out
}

type updated struct {
	Changed bool   `json:"changed"`
	Digest  string `json:"digest"`
}

// insertRule puts r at the top (Proxmox semantics) or replaces pos.
func insertRule(rules []api.FirewallRule, r api.FirewallRule, pos int) ([]api.FirewallRule, error) {
	r.Pos = 0
	r.MoveTo = nil // write-only, never stored
	switch {
	case pos == -1:
		return append([]api.FirewallRule{r}, rules...), nil
	case pos >= 0 && pos < len(rules):
		out := append([]api.FirewallRule(nil), rules...)
		out[pos] = r
		return out, nil
	default:
		return nil, api.NotFound("no rule at position %d", pos)
	}
}

// moveRule applies the body field moveto (api.FirewallRule.MoveTo) of a
// PUT .../rules/{pos}: the updated rule is moved to that position.
func moveRule(rules []api.FirewallRule, from int, moveto *int) ([]api.FirewallRule, error) {
	if moveto == nil {
		return rules, nil
	}
	to := *moveto
	if to < 0 {
		return nil, api.Validation(map[string]string{"moveto": "must be >= 0"})
	}
	if to >= len(rules) {
		to = len(rules) - 1
	}
	x := rules[from]
	out := append(append([]api.FirewallRule(nil), rules[:from]...), rules[from+1:]...)
	out = append(out[:to], append([]api.FirewallRule{x}, out[to:]...)...)
	return out, nil
}

func deleteRule(rules []api.FirewallRule, pos int) ([]api.FirewallRule, error) {
	if pos < 0 || pos >= len(rules) {
		return nil, api.NotFound("no rule at position %d", pos)
	}
	return append(append([]api.FirewallRule(nil), rules[:pos]...), rules[pos+1:]...), nil
}

func (m *Module) clusterRuleOp(r *server.Request, group string, pos int) (any, error) {
	if err := m.ready(); err != nil {
		return nil, err
	}
	var rule api.FirewallRule
	if err := r.Decode(&rule); err != nil {
		return nil, err
	}
	_, err := m.mutateCluster(r.Context(), "", func(d *ClusterDoc) error {
		rules := d.Rules
		if group != "" {
			g, ok := d.Groups[group]
			if !ok {
				return api.NotFound("security group %s not found", group)
			}
			if rule.Type == "group" {
				return api.Validation(map[string]string{"type": "groups cannot nest"})
			}
			rules = g.Rules
		}
		nr, err := insertRule(rules, rule, pos)
		if err != nil {
			return err
		}
		if pos >= 0 {
			if nr, err = moveRule(nr, pos, rule.MoveTo); err != nil {
				return err
			}
		}
		if group != "" {
			g := d.Groups[group]
			g.Rules = nr
			d.Groups[group] = g
		} else {
			d.Rules = nr
		}
		return nil
	})
	return nil, err
}

func (m *Module) clusterRuleDelete(r *server.Request, group string, pos int) (any, error) {
	if err := m.ready(); err != nil {
		return nil, err
	}
	_, err := m.mutateCluster(r.Context(), "", func(d *ClusterDoc) error {
		if group == "" {
			nr, err := deleteRule(d.Rules, pos)
			d.Rules = nr
			return err
		}
		g, ok := d.Groups[group]
		if !ok {
			return api.NotFound("security group %s not found", group)
		}
		nr, err := deleteRule(g.Rules, pos)
		g.Rules = nr
		d.Groups[group] = g
		return err
	})
	return nil, err
}

func (m *Module) levelRuleOp(r *server.Request, l level, pos int) (any, error) {
	if err := m.ready(); err != nil {
		return nil, err
	}
	var rule api.FirewallRule
	if err := r.Decode(&rule); err != nil {
		return nil, err
	}
	_, err := m.mutateLevel(r.Context(), l.key, l.guest, "", func(d *LevelDoc) error {
		nr, err := insertRule(d.Rules, rule, pos)
		if err != nil {
			return err
		}
		if pos >= 0 {
			if nr, err = moveRule(nr, pos, rule.MoveTo); err != nil {
				return err
			}
		}
		d.Rules = nr
		return nil
	})
	return nil, err
}

func (m *Module) levelRuleDelete(r *server.Request, l level, pos int) (any, error) {
	if err := m.ready(); err != nil {
		return nil, err
	}
	_, err := m.mutateLevel(r.Context(), l.key, l.guest, "", func(d *LevelDoc) error {
		nr, err := deleteRule(d.Rules, pos)
		d.Rules = nr
		return err
	})
	return nil, err
}

func (m *Module) hClusterOptions(r *server.Request) (any, error) {
	if err := m.ready(); err != nil {
		return nil, err
	}
	d, rev, err := m.loadCluster(r.Context())
	if err != nil {
		return nil, err
	}
	o := d.Options
	o.PolicyIn = policyOr(o.PolicyIn, "DROP")
	o.PolicyOut = policyOr(o.PolicyOut, "ACCEPT")
	if rev != store.MustNotExist {
		o.Digest = fmt.Sprintf("%x", rev)
	}
	return o, nil
}

func (m *Module) hSetClusterOptions(r *server.Request) (any, error) {
	if err := m.ready(); err != nil {
		return nil, err
	}
	var o api.FirewallOptions
	if err := r.Decode(&o); err != nil {
		return nil, err
	}
	if !validPolicy(o.PolicyIn) || !validPolicy(o.PolicyOut) {
		return nil, api.Validation(map[string]string{"policy": "must be ACCEPT, DROP or REJECT"})
	}
	changed := false
	dg, err := m.mutateCluster(r.Context(), o.Digest, func(d *ClusterDoc) error {
		o.Digest = ""
		changed = d.Options != o
		d.Options = o
		return nil
	})
	if err != nil {
		return nil, err
	}
	return updated{Changed: changed, Digest: dg}, nil
}

func (m *Module) levelOptions(r *server.Request, l level) (any, error) {
	if err := m.ready(); err != nil {
		return nil, err
	}
	d, rev, err := m.loadLevel(r.Context(), l.key)
	if err != nil {
		return nil, err
	}
	o := d.Options
	if l.guest == 0 && !d.Set {
		o.Enable = true // node firewall rules are active by default
	}
	if l.guest != 0 {
		o.PolicyIn = policyOr(o.PolicyIn, "DROP")
		o.PolicyOut = policyOr(o.PolicyOut, "ACCEPT")
	}
	if rev != store.MustNotExist {
		o.Digest = fmt.Sprintf("%x", rev)
	}
	return o, nil
}

func (m *Module) setLevelOptions(r *server.Request, l level) (any, error) {
	if err := m.ready(); err != nil {
		return nil, err
	}
	var o api.FirewallOptions
	if err := r.Decode(&o); err != nil {
		return nil, err
	}
	if !validPolicy(o.PolicyIn) || !validPolicy(o.PolicyOut) {
		return nil, api.Validation(map[string]string{"policy": "must be ACCEPT, DROP or REJECT"})
	}
	changed := false
	dg, err := m.mutateLevel(r.Context(), l.key, l.guest, o.Digest, func(d *LevelDoc) error {
		o.Digest = ""
		changed = d.Options != o || !d.Set
		d.Options = o
		d.Set = true
		return nil
	})
	if err != nil {
		return nil, err
	}
	return updated{Changed: changed, Digest: dg}, nil
}

func (m *Module) hListGroups(r *server.Request) (any, error) {
	if err := m.ready(); err != nil {
		return nil, err
	}
	d, rev, err := m.loadCluster(r.Context())
	if err != nil {
		return nil, err
	}
	out := []api.FirewallGroup{}
	for _, n := range sortedKeys(d.Groups) {
		out = append(out, api.FirewallGroup{Group: n, Comment: d.Groups[n].Comment, Rules: withPos(d.Groups[n].Rules), Digest: fmt.Sprintf("%x", rev)})
	}
	return out, nil
}

func (m *Module) hCreateGroup(r *server.Request) (any, error) {
	if err := m.ready(); err != nil {
		return nil, err
	}
	var g api.FirewallGroup
	if err := r.Decode(&g); err != nil {
		return nil, err
	}
	if !nameRe.MatchString(g.Group) {
		return nil, api.Validation(map[string]string{"group": "letters, digits, _ and -; max 32; letter first"})
	}
	_, err := m.mutateCluster(r.Context(), "", func(d *ClusterDoc) error {
		if _, ok := d.Groups[g.Group]; ok {
			return api.Conflict("security group %s already exists", g.Group)
		}
		if d.Groups == nil {
			d.Groups = map[string]GroupDoc{}
		}
		for _, rule := range g.Rules {
			if rule.Type == "group" {
				return api.Validation(map[string]string{"rules": "groups cannot nest"})
			}
		}
		d.Groups[g.Group] = GroupDoc{Comment: g.Comment, Rules: g.Rules}
		return nil
	})
	return nil, err
}

func (m *Module) hDeleteGroup(r *server.Request) (any, error) {
	if err := m.ready(); err != nil {
		return nil, err
	}
	name := r.PathValue("group")
	ctx := r.Context()
	_, err := m.mutateCluster(ctx, "", func(d *ClusterDoc) error {
		if _, ok := d.Groups[name]; !ok {
			return api.NotFound("security group %s not found", name)
		}
		if where, err := m.referenced(ctx, *d, name, ""); err != nil {
			return err
		} else if where != "" {
			return api.Conflict("security group %s is used by %s", name, where)
		}
		delete(d.Groups, name)
		return nil
	})
	return nil, err
}

func (m *Module) hListIPSets(r *server.Request) (any, error) {
	if err := m.ready(); err != nil {
		return nil, err
	}
	d, rev, err := m.loadCluster(r.Context())
	if err != nil {
		return nil, err
	}
	out := []api.FirewallIPSet{}
	for _, n := range sortedKeys(d.IPSets) {
		out = append(out, api.FirewallIPSet{Name: n, Comment: d.IPSets[n].Comment, Entries: d.IPSets[n].Entries, Digest: fmt.Sprintf("%x", rev)})
	}
	return out, nil
}

func (m *Module) hCreateIPSet(r *server.Request) (any, error) {
	if err := m.ready(); err != nil {
		return nil, err
	}
	var s api.FirewallIPSet
	if err := r.Decode(&s); err != nil {
		return nil, err
	}
	if !nameRe.MatchString(s.Name) {
		return nil, api.Validation(map[string]string{"name": "letters, digits, _ and -; max 32; letter first"})
	}
	_, err := m.mutateCluster(r.Context(), "", func(d *ClusterDoc) error {
		if _, ok := d.IPSets[s.Name]; ok {
			return api.Conflict("IP set %s already exists", s.Name)
		}
		if d.IPSets == nil {
			d.IPSets = map[string]IPSetDoc{}
		}
		d.IPSets[s.Name] = IPSetDoc{Comment: s.Comment, Entries: s.Entries}
		return nil
	})
	return nil, err
}

func (m *Module) hDeleteIPSet(r *server.Request) (any, error) {
	if err := m.ready(); err != nil {
		return nil, err
	}
	name := r.PathValue("name")
	ctx := r.Context()
	_, err := m.mutateCluster(ctx, "", func(d *ClusterDoc) error {
		if _, ok := d.IPSets[name]; !ok {
			return api.NotFound("IP set %s not found", name)
		}
		if where, err := m.referenced(ctx, *d, "", name); err != nil {
			return err
		} else if where != "" {
			return api.Conflict("IP set %s is used by %s", name, where)
		}
		delete(d.IPSets, name)
		return nil
	})
	return nil, err
}

func (m *Module) hAddIPSetEntry(r *server.Request) (any, error) {
	if err := m.ready(); err != nil {
		return nil, err
	}
	var e api.IPSetEntry
	if err := r.Decode(&e); err != nil {
		return nil, err
	}
	if err := validateIPSetEntry(e); err != nil {
		return nil, api.Validation(map[string]string{"cidr": err.Error()})
	}
	name := r.PathValue("name")
	_, err := m.mutateCluster(r.Context(), "", func(d *ClusterDoc) error {
		s, ok := d.IPSets[name]
		if !ok {
			return api.NotFound("IP set %s not found", name)
		}
		for _, x := range s.Entries {
			if x.CIDR == e.CIDR {
				return api.Conflict("%s is already in IP set %s", e.CIDR, name)
			}
		}
		s.Entries = append(s.Entries, e)
		d.IPSets[name] = s
		return nil
	})
	return nil, err
}

func (m *Module) hDeleteIPSetEntry(r *server.Request) (any, error) {
	if err := m.ready(); err != nil {
		return nil, err
	}
	name, cidr := r.PathValue("name"), r.PathValue("cidr")
	_, err := m.mutateCluster(r.Context(), "", func(d *ClusterDoc) error {
		s, ok := d.IPSets[name]
		if !ok {
			return api.NotFound("IP set %s not found", name)
		}
		for i, x := range s.Entries {
			if x.CIDR == cidr {
				s.Entries = append(s.Entries[:i], s.Entries[i+1:]...)
				d.IPSets[name] = s
				return nil
			}
		}
		return api.NotFound("%s is not in IP set %s", cidr, name)
	})
	return nil, err
}
