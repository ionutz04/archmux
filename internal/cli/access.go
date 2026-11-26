// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package cli

import (
	"bufio"
	"errors"
	"fmt"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"archmox.dev/archmox/internal/api"
)

// `archmox access ...` (pveum-like). Owned by WP-auth.
func init() { Register(accessCmd) }

func accessCmd(a *App) *cobra.Command {
	cmd := &cobra.Command{Use: "access", Aliases: []string{"user-admin"}, Short: "users, groups, roles, ACL, API tokens and pools"}
	cmd.AddCommand(accessMeCmd(a), accessUserCmd(a), accessGroupCmd(a), accessRoleCmd(a), accessACLCmd(a), accessTokenCmd(a), accessPoolCmd(a), accessPermsCmd(a))
	return cmd
}

func esc(s string) string { return url.PathEscape(s) }

func (a *App) printUpdated(c *cobra.Command, method, path string, body any) error {
	var out api.Updated
	if err := a.Do(c.Context(), method, path, body, &out); err != nil {
		return err
	}
	return a.Print(out)
}

func (a *App) del(c *cobra.Command, path string) error {
	return a.Do(c.Context(), "DELETE", path, nil, nil)
}

func listCmd(a *App, use, short, path string, cols ...string) *cobra.Command {
	return &cobra.Command{Use: use, Short: short, Args: cobra.NoArgs, RunE: func(c *cobra.Command, _ []string) error {
		var out any
		if err := a.Do(c.Context(), "GET", path, nil, &out); err != nil {
			return err
		}
		return a.Print(out, cols...)
	}}
}

func accessMeCmd(a *App) *cobra.Command {
	return &cobra.Command{Use: "me", Short: "who am I, and my permissions", Args: cobra.NoArgs, RunE: func(c *cobra.Command, _ []string) error {
		var me api.Me
		if err := a.Do(c.Context(), "GET", "/access/me", nil, &me); err != nil {
			return err
		}
		if a.Output != OutputTable {
			return a.Print(me)
		}
		fmt.Fprintf(a.Out, "userid: %s\nmethod: %s\n", me.UserID, me.Method)
		if me.TokenID != "" {
			fmt.Fprintf(a.Out, "token:  %s\n", me.TokenID)
		}
		for _, p := range sortedMapKeys(me.Permissions) {
			fmt.Fprintf(a.Out, "%s: %s\n", p, strings.Join(me.Permissions[p], " "))
		}
		return nil
	}}
}

func sortedMapKeys[V any](m map[string]V) []string {
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return ks
}

func accessPermsCmd(a *App) *cobra.Command {
	var userid, path string
	cmd := &cobra.Command{Use: "permissions", Short: "effective permissions (path -> privileges)", Args: cobra.NoArgs, RunE: func(c *cobra.Command, _ []string) error {
		q := url.Values{}
		if userid != "" {
			q.Set("userid", userid)
		}
		if path != "" {
			q.Set("path", path)
		}
		var out map[string][]string
		if err := a.Do(c.Context(), "GET", "/access/permissions?"+q.Encode(), nil, &out); err != nil {
			return err
		}
		if a.Output != OutputTable {
			return a.Print(out)
		}
		for _, p := range sortedMapKeys(out) {
			fmt.Fprintf(a.Out, "%s: %s\n", p, strings.Join(out[p], " "))
		}
		return nil
	}}
	cmd.Flags().StringVar(&userid, "userid", "", "another user or user!token (needs Sys.Audit on /access)")
	cmd.Flags().StringVar(&path, "path", "", "only this ACL path")
	return cmd
}

// readPassword reads a password from the terminal or stdin (one line).
func (a *App) readPassword(prompt string) (string, error) {
	if pw := os.Getenv("ARCHMOX_PASSWORD"); pw != "" {
		return pw, nil
	}
	fmt.Fprint(a.Err, prompt)
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil && line == "" {
		return "", err
	}
	return strings.TrimRight(line, "\r\n"), nil
}

func userFlags(cmd *cobra.Command, set map[string]*string, enable *string, groups *string, expire *string) {
	for _, k := range []string{"firstname", "lastname", "email", "comment"} {
		v := new(string)
		set[k] = v
		cmd.Flags().StringVar(v, k, "", k)
	}
	cmd.Flags().StringVar(enable, "enable", "", "true or false")
	cmd.Flags().StringVar(groups, "groups", "", "comma-separated groups (replaces the list; \"\" clears it with --groups=)")
	cmd.Flags().StringVar(expire, "expire", "", "expiry (RFC 3339) or 0 for never")
}

// userBody builds a partial user object from the flags that were set.
func userBody(c *cobra.Command, set map[string]*string, enable, groups, expire string) (map[string]any, error) {
	body := map[string]any{}
	for k, v := range set {
		if c.Flags().Changed(k) {
			body[k] = *v
		}
	}
	if c.Flags().Changed("enable") {
		b, err := strconv.ParseBool(enable)
		if err != nil {
			return nil, usageError{fmt.Errorf("--enable: %w", err)}
		}
		body["enable"] = b
	}
	if c.Flags().Changed("groups") {
		gs := []string{}
		for _, g := range strings.Split(groups, ",") {
			if g = strings.TrimSpace(g); g != "" {
				gs = append(gs, g)
			}
		}
		body["groups"] = gs
	}
	if c.Flags().Changed("expire") {
		if expire == "0" || expire == "" {
			body["expire"] = nil
		} else {
			t, err := time.Parse(time.RFC3339, expire)
			if err != nil {
				return nil, usageError{fmt.Errorf("--expire: %w", err)}
			}
			body["expire"] = t
		}
	}
	return body, nil
}

func accessUserCmd(a *App) *cobra.Command {
	cmd := &cobra.Command{Use: "user", Short: "manage users (name@pam, name@local, login@tailscale)"}
	cmd.AddCommand(listCmd(a, "list", "list users", "/access/users", "userid", "enable", "groups", "email", "managed_by", "comment"))
	cmd.AddCommand(&cobra.Command{Use: "get <userid>", Short: "show a user", Args: cobra.ExactArgs(1), RunE: func(c *cobra.Command, args []string) error {
		var u api.User
		if err := a.Do(c.Context(), "GET", "/access/users/"+esc(args[0]), nil, &u); err != nil {
			return err
		}
		return a.Print(u)
	}})
	for _, op := range []string{"create", "update"} {
		set := map[string]*string{}
		var enable, groups, expire string
		var askPw bool
		op := op
		cc := &cobra.Command{Use: op + " <userid>", Short: op + " a user", Args: cobra.ExactArgs(1), RunE: func(c *cobra.Command, args []string) error {
			body, err := userBody(c, set, enable, groups, expire)
			if err != nil {
				return err
			}
			if askPw {
				pw, err := a.readPassword("password: ")
				if err != nil {
					return err
				}
				body["password"] = pw
			}
			if op == "create" {
				body["userid"] = args[0]
				var u api.User
				if err := a.Do(c.Context(), "POST", "/access/users", body, &u); err != nil {
					return err
				}
				return a.Print(u)
			}
			return a.printUpdated(c, "PUT", "/access/users/"+esc(args[0]), body)
		}}
		userFlags(cc, set, &enable, &groups, &expire)
		cc.Flags().BoolVar(&askPw, "password", false, "set a local-realm password (prompt, or env ARCHMOX_PASSWORD)")
		cmd.AddCommand(cc)
	}
	cmd.AddCommand(&cobra.Command{Use: "delete <userid>", Short: "delete a user, its tokens and ACL entries", Args: cobra.ExactArgs(1), RunE: func(c *cobra.Command, args []string) error {
		return a.del(c, "/access/users/"+esc(args[0]))
	}})
	cmd.AddCommand(&cobra.Command{Use: "passwd <userid>", Short: "set a local-realm password", Args: cobra.ExactArgs(1), RunE: func(c *cobra.Command, args []string) error {
		pw, err := a.readPassword("new password: ")
		if err != nil {
			return err
		}
		return a.Do(c.Context(), "PUT", "/access/password", map[string]string{"userid": args[0], "password": pw}, nil)
	}})
	return cmd
}

func accessGroupCmd(a *App) *cobra.Command {
	cmd := &cobra.Command{Use: "group", Short: "manage groups"}
	cmd.AddCommand(listCmd(a, "list", "list groups", "/access/groups", "groupid", "members", "managed_by", "comment"))
	var comment string
	create := &cobra.Command{Use: "create <groupid>", Short: "create a group", Args: cobra.ExactArgs(1), RunE: func(c *cobra.Command, args []string) error {
		var g api.Group
		if err := a.Do(c.Context(), "POST", "/access/groups", api.Group{GroupID: args[0], Comment: comment}, &g); err != nil {
			return err
		}
		return a.Print(g)
	}}
	create.Flags().StringVar(&comment, "comment", "", "comment")
	cmd.AddCommand(create)
	cmd.AddCommand(&cobra.Command{Use: "delete <groupid>", Short: "delete a group", Args: cobra.ExactArgs(1), RunE: func(c *cobra.Command, args []string) error {
		return a.del(c, "/access/groups/"+esc(args[0]))
	}})
	return cmd
}

func splitPrivs(s string) []string {
	out := []string{}
	for _, p := range strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ' ' }) {
		out = append(out, p)
	}
	return out
}

func accessRoleCmd(a *App) *cobra.Command {
	cmd := &cobra.Command{Use: "role", Short: "manage roles"}
	cmd.AddCommand(listCmd(a, "list", "list built-in and custom roles", "/access/roles", "roleid", "builtin", "privs"))
	cmd.AddCommand(&cobra.Command{Use: "create <roleid> <priv,priv...>", Short: "create a custom role", Args: cobra.ExactArgs(2), RunE: func(c *cobra.Command, args []string) error {
		var r api.Role
		if err := a.Do(c.Context(), "POST", "/access/roles", api.Role{RoleID: args[0], Privs: splitPrivs(args[1])}, &r); err != nil {
			return err
		}
		return a.Print(r)
	}})
	cmd.AddCommand(&cobra.Command{Use: "update <roleid> <priv,priv...>", Short: "replace a custom role's privileges", Args: cobra.ExactArgs(2), RunE: func(c *cobra.Command, args []string) error {
		return a.printUpdated(c, "PUT", "/access/roles/"+esc(args[0]), api.Role{RoleID: args[0], Privs: splitPrivs(args[1])})
	}})
	cmd.AddCommand(&cobra.Command{Use: "delete <roleid>", Short: "delete a custom role (and its ACL entries)", Args: cobra.ExactArgs(1), RunE: func(c *cobra.Command, args []string) error {
		return a.del(c, "/access/roles/"+esc(args[0]))
	}})
	return cmd
}

func accessACLCmd(a *App) *cobra.Command {
	cmd := &cobra.Command{Use: "acl", Short: "manage ACL entries"}
	cmd.AddCommand(listCmd(a, "list", "list ACL entries", "/access/acl", "path", "type", "ugid", "roleid", "propagate", "managed_by"))
	for _, op := range []string{"add", "remove"} {
		var user, group, token, role string
		var noPropagate bool
		op := op
		cc := &cobra.Command{Use: op + " <path>", Short: op + " an ACL entry", Args: cobra.ExactArgs(1), RunE: func(c *cobra.Command, args []string) error {
			e := map[string]any{"path": args[0], "roleid": role, "propagate": !noPropagate}
			n := 0
			for typ, v := range map[string]string{"user": user, "group": group, "token": token} {
				if v != "" {
					e["type"], e["ugid"] = typ, v
					n++
				}
			}
			if n != 1 || role == "" {
				return usageError{errors.New("need --role and exactly one of --user, --group, --token")}
			}
			if op == "remove" {
				e["delete"] = true
			}
			return a.printUpdated(c, "PUT", "/access/acl", e)
		}}
		cc.Flags().StringVar(&user, "user", "", "userid")
		cc.Flags().StringVar(&group, "group", "", "groupid")
		cc.Flags().StringVar(&token, "token", "", "user@realm!tokenid")
		cc.Flags().StringVar(&role, "role", "", "role id")
		cc.Flags().BoolVar(&noPropagate, "no-propagate", false, "apply only to the path itself")
		cmd.AddCommand(cc)
	}
	return cmd
}

func accessTokenCmd(a *App) *cobra.Command {
	cmd := &cobra.Command{Use: "token", Short: "manage API tokens"}
	cmd.AddCommand(&cobra.Command{Use: "list <userid>", Short: "list a user's tokens", Args: cobra.ExactArgs(1), RunE: func(c *cobra.Command, args []string) error {
		var out []api.APIToken
		if err := a.Do(c.Context(), "GET", "/access/users/"+esc(args[0])+"/tokens", nil, &out); err != nil {
			return err
		}
		return a.Print(out, "tokenid", "privsep", "expire", "comment", "created_at")
	}})
	var comment, expire string
	var noPrivsep bool
	create := &cobra.Command{Use: "create <userid> <tokenid>", Short: "create a token; the secret is printed once", Args: cobra.ExactArgs(2), RunE: func(c *cobra.Command, args []string) error {
		body := map[string]any{"comment": comment, "privsep": !noPrivsep}
		if expire != "" {
			t, err := time.Parse(time.RFC3339, expire)
			if err != nil {
				return usageError{fmt.Errorf("--expire: %w", err)}
			}
			body["expire"] = t
		}
		var s api.APITokenSecret
		if err := a.Do(c.Context(), "POST", "/access/users/"+esc(args[0])+"/tokens/"+esc(args[1]), body, &s); err != nil {
			return err
		}
		if a.Output == OutputTable {
			fmt.Fprintf(a.Out, "token:  %s\nsecret: %s\n", s.FullTokenID, s.Value)
			fmt.Fprintf(a.Err, "The secret is shown only once. Use it as --token '%s=<secret>'.\n", s.FullTokenID)
			return nil
		}
		return a.Print(s)
	}}
	create.Flags().StringVar(&comment, "comment", "", "comment")
	create.Flags().StringVar(&expire, "expire", "", "expiry (RFC 3339)")
	create.Flags().BoolVar(&noPrivsep, "no-privsep", false, "the token gets all privileges of its user")
	cmd.AddCommand(create)
	cmd.AddCommand(&cobra.Command{Use: "delete <userid> <tokenid>", Short: "delete a token", Args: cobra.ExactArgs(2), RunE: func(c *cobra.Command, args []string) error {
		return a.del(c, "/access/users/"+esc(args[0])+"/tokens/"+esc(args[1]))
	}})
	return cmd
}

func parseVMIDs(s string) ([]api.VMID, error) {
	var out []api.VMID
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p == "" {
			continue
		}
		v, err := api.ParseVMID(p)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}

func accessPoolCmd(a *App) *cobra.Command {
	cmd := &cobra.Command{Use: "pool", Short: "manage resource pools"}
	cmd.AddCommand(listCmd(a, "list", "list pools", "/pools", "poolid", "vms", "storage", "comment"))
	var comment string
	create := &cobra.Command{Use: "create <poolid>", Short: "create a pool", Args: cobra.ExactArgs(1), RunE: func(c *cobra.Command, args []string) error {
		var p api.Pool
		if err := a.Do(c.Context(), "POST", "/pools", api.Pool{PoolID: args[0], Comment: comment}, &p); err != nil {
			return err
		}
		return a.Print(p)
	}}
	create.Flags().StringVar(&comment, "comment", "", "comment")
	cmd.AddCommand(create)
	for _, op := range []string{"add", "remove"} {
		var vms, storage string
		op := op
		cc := &cobra.Command{Use: op + " <poolid>", Short: op + " pool members", Args: cobra.ExactArgs(1), RunE: func(c *cobra.Command, args []string) error {
			ids, err := parseVMIDs(vms)
			if err != nil {
				return err
			}
			body := map[string]any{"vms": ids, "storage": splitPrivs(storage), "delete": op == "remove"}
			return a.printUpdated(c, "PUT", "/pools/"+esc(args[0]), body)
		}}
		cc.Flags().StringVar(&vms, "vms", "", "comma-separated VMIDs")
		cc.Flags().StringVar(&storage, "storage", "", "comma-separated storage ids")
		cmd.AddCommand(cc)
	}
	cmd.AddCommand(&cobra.Command{Use: "delete <poolid>", Short: "delete an empty pool", Args: cobra.ExactArgs(1), RunE: func(c *cobra.Command, args []string) error {
		return a.del(c, "/pools/"+esc(args[0]))
	}})
	return cmd
}
