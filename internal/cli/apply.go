// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"

	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/config"
)

// `archmox apply`, `archmox config check|apply`, `archmox setup` (WP-core).
func init() {
	Register(applyCmd)
	Register(configCmd)
	Register(setupCmd)
}

// yamlToJSON converts YAML (or JSON, a YAML subset) to JSON keeping
// exactly the keys that were written.
func yamlToJSON(b []byte) ([]byte, error) {
	var v any
	if err := yaml.Unmarshal(b, &v); err != nil {
		return nil, err
	}
	if v == nil {
		return []byte("{}"), nil
	}
	return json.Marshal(v)
}

// setKeys sets top-level keys of a JSON object.
func setKeys(js []byte, kv map[string]any) ([]byte, error) {
	var m map[string]any
	if err := json.Unmarshal(js, &m); err != nil {
		return nil, fmt.Errorf("the document must be a mapping: %w", err)
	}
	for k, v := range kv {
		m[k] = v
	}
	return json.Marshal(m)
}

// runApply posts an apply request, prints the plan and waits for the task.
func (a *App) runApply(ctx context.Context, body []byte) error {
	var res api.ApplyResult
	if err := a.Do(ctx, "POST", "/apply", json.RawMessage(body), &res); err != nil {
		return err
	}
	if a.Output == OutputTable {
		shown := 0
		for _, c := range res.Changes {
			if c.Action == "noop" {
				continue
			}
			shown++
			fmt.Fprintf(a.Out, "%-7s %-10s %s\n", c.Action, c.Kind, c.ID)
			for _, k := range sortedKeys(c.Fields) {
				fmt.Fprintf(a.Out, "        %s: %s\n", k, c.Fields[k])
			}
		}
		if shown == 0 {
			fmt.Fprintln(a.Out, "no changes")
		}
	} else if err := a.Print(res); err != nil {
		return err
	}
	if res.UPID == "" {
		return nil
	}
	if a.Async {
		fmt.Fprintln(a.Err, "apply task:", res.UPID)
		return nil
	}
	_, err := a.WaitTask(ctx, res.UPID, true)
	return err
}

func sortedKeys(m map[string]string) []string {
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return ks
}

func readInput(path string) ([]byte, error) {
	if path == "-" {
		return io.ReadAll(os.Stdin)
	}
	return os.ReadFile(path)
}

func applyCmd(a *App) *cobra.Command {
	var file, owner string
	var dryRun, prune bool
	cmd := &cobra.Command{
		Use:   "apply -f FILE",
		Short: "declaratively apply resources (YAML or JSON, the schema of POST /apply)",
		Long: `Reads an apply request (storages, networks, users, groups, roles, acl, pools,
vms, cts, backup_jobs) and reconciles it. Fields left out of an object are
not changed. --prune deletes objects owned by --owner that are not listed.`,
		Args: cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			if file == "" {
				return usageError{errors.New("-f FILE is required (- for stdin)")}
			}
			b, err := readInput(file)
			if err != nil {
				return err
			}
			js, err := yamlToJSON(b)
			if err != nil {
				return fmt.Errorf("%s: %w", file, err)
			}
			kv := map[string]any{}
			if dryRun {
				kv["dry_run"] = true
			}
			if prune {
				kv["prune"] = true
			}
			if owner != "" {
				kv["owner"] = owner
			}
			if js, err = setKeys(js, kv); err != nil {
				return err
			}
			return a.runApply(c.Context(), js)
		},
	}
	cmd.Flags().StringVarP(&file, "file", "f", "", "file to apply (- for stdin)")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "only show the plan")
	cmd.Flags().BoolVar(&prune, "prune", false, "delete objects owned by --owner that are not listed")
	cmd.Flags().StringVar(&owner, "owner", "", "managed_by value for created objects (required with --prune)")
	return cmd
}

func configCmd(a *App) *cobra.Command {
	var path string
	cmd := &cobra.Command{Use: "config", Short: "check or apply /etc/archmox/archmox.yaml"}
	cmd.PersistentFlags().StringVarP(&path, "config", "c", config.DefaultPath, "config file")
	cmd.AddCommand(&cobra.Command{Use: "check", Short: "validate the config file (no daemon needed)", Args: cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			if _, err := config.Load(path); err != nil {
				return errors.New(config.FormatError(err))
			}
			fmt.Fprintln(a.Out, path+": OK")
			return nil
		}})
	var dryRun bool
	apply := &cobra.Command{Use: "apply", Short: "apply the resources: section now (as at daemon start)", Args: cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			cfg, err := config.Load(path)
			if err != nil {
				return errors.New(config.FormatError(err))
			}
			if len(cfg.ResourcesJSON) == 0 {
				fmt.Fprintln(a.Out, "no resources: section")
				return nil
			}
			js := cfg.ResourcesJSON
			if dryRun {
				if js, err = setKeys(js, map[string]any{"dry_run": true}); err != nil {
					return err
				}
			}
			return a.runApply(c.Context(), js)
		}}
	apply.Flags().BoolVar(&dryRun, "dry-run", false, "only show the plan")
	cmd.AddCommand(apply)
	return cmd
}

// setupTemplate is the initial archmox.yaml written by `archmox setup`.
const setupTemplate = `# /etc/archmox/archmox.yaml - written by "archmox setup".
# Full reference: /usr/share/archmox/archmox.yaml.example
version: 1
node:
  name: %s
auth:
  tailscale:
    users:%s
    autocreate: false
%s`

func setupCmd(a *App) *cobra.Command {
	var out, node, admin, pamUser string
	var force bool
	cmd := &cobra.Command{
		Use:   "setup",
		Short: "write an initial archmox.yaml",
		Long: `Writes a minimal configuration: the node name, the Tailscale login that
becomes Administrator, and optionally a PAM user with an admins group.
Nothing else is changed; enable the units afterwards.`,
		Args: cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			if node == "" {
				node = config.Defaults().Node.Name
			}
			users := " []"
			if admin != "" {
				users = fmt.Sprintf("\n      - login: %s\n        roles: [Administrator]\n        path: /", admin)
			}
			res := ""
			if pamUser != "" {
				res = fmt.Sprintf("resources:\n  groups:\n    - groupid: admins\n  users:\n    - userid: %s@pam\n      groups: [admins]\n  acl:\n    - {path: /, type: group, ugid: admins, roleid: Administrator, propagate: true}\n", pamUser)
			}
			content := fmt.Sprintf(setupTemplate, node, users, res)
			if _, err := config.Parse([]byte(content)); err != nil {
				return errors.New(config.FormatError(err))
			}
			if out == "-" {
				_, err := io.WriteString(a.Out, content)
				return err
			}
			if _, err := os.Stat(out); err == nil && !force {
				return fmt.Errorf("%s exists (use --force to overwrite)", out)
			}
			if err := os.MkdirAll(filepath.Dir(out), 0o750); err != nil {
				return err
			}
			if err := os.WriteFile(out, []byte(content), 0o640); err != nil {
				return err
			}
			fmt.Fprintf(a.Out, "wrote %s\nnext: systemctl enable --now archmoxd archmox-proxy archmox-guests\n", out)
			return nil
		},
	}
	cmd.Flags().StringVar(&out, "output", config.DefaultPath, "file to write (- for stdout)")
	cmd.Flags().StringVar(&node, "node", "", "node name (default: short hostname)")
	cmd.Flags().StringVar(&admin, "admin-login", "", "Tailscale login mapped to Administrator on /")
	cmd.Flags().StringVar(&pamUser, "pam-admin", "", "local Linux user made Administrator through group admins")
	cmd.Flags().BoolVar(&force, "force", false, "overwrite an existing file")
	return cmd
}
