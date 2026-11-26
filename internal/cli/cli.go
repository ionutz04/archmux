// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

// Package cli is the `archmox` command framework and API client. Owned by WP-core.
//
// The CLI is a pure API client: on the node it talks to the daemon socket
// (peercred auth), remotely to https://<node>.<tailnet>.ts.net:8006 with an
// API token. Global flags: --socket, --url, --token, --output json|yaml|table
// (-o), --async.
//
// Areas add their command tree in their own file (cli/vm.go owned by WP-vm,
// cli/ct.go by WP-ct, ...) without touching this file:
//
//	func init() {
//		Register(func(a *App) *cobra.Command {
//			cmd := &cobra.Command{Use: "vm", Short: "manage VMs (qm-like)"}
//			cmd.AddCommand(&cobra.Command{
//				Use: "start <vmid>", Args: cobra.ExactArgs(1),
//				RunE: func(c *cobra.Command, args []string) error {
//					node, err := a.LocalNode(c.Context())
//					if err != nil {
//						return err
//					}
//					return a.RunTask(c.Context(), "POST", "/nodes/"+node+"/qemu/"+args[0]+"/status/start", nil)
//				},
//			})
//			return cmd
//		})
//	}
//
// Helpers on App: Client/Do (REST calls), Print (honours --output),
// RunTask/WaitTask (202 task handling with log following), LocalNode.
package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/auth"
	"archmox.dev/archmox/internal/config"
	"archmox.dev/archmox/internal/version"
)

// ---------------------------------------------------------------- client

// Client calls the archmox REST API.
type Client struct {
	Socket  string // used when BaseURL is empty
	BaseURL string // e.g. https://omarchyhq.tailf118d9.ts.net:8006
	Token   string // "user@realm!tokenid=secret"
	hc      *http.Client
}

func NewClient(socket, baseURL, token string) *Client {
	c := &Client{Socket: socket, BaseURL: strings.TrimRight(baseURL, "/"), Token: token}
	tr := &http.Transport{}
	if c.BaseURL == "" {
		tr.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", socket)
		}
	}
	c.hc = &http.Client{Transport: tr, Timeout: 5 * time.Minute}
	return c
}

// Do sends a request to /api/v1<path> (path may carry a query string).
// body and out may be nil. API errors are returned as *api.Error.
func (c *Client) Do(ctx context.Context, method, path string, body, out any) error {
	base := "http://archmoxd"
	if c.BaseURL != "" {
		base = c.BaseURL
	}
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, base+"/api/v1"+path, rd)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	if c.Token != "" {
		req.Header.Set("Authorization", auth.TokenAuthPref+c.Token)
	}
	if c.BaseURL != "" {
		// CSRF rule for non-GET requests through the proxy (ARCHITECTURE §8.3).
		req.Header.Set("X-Requested-With", "archmox")
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		if c.BaseURL == "" {
			return fmt.Errorf("cannot reach archmoxd on %s (is it running, and are you root or in group archmox?): %w", c.Socket, err)
		}
		return err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode >= 400 {
		var e api.Error
		if json.Unmarshal(data, &e) == nil && e.Code != "" {
			if e.Status == 0 {
				e.Status = resp.StatusCode
			}
			return &e
		}
		return fmt.Errorf("%s %s: %s", method, path, resp.Status)
	}
	if out != nil && len(data) > 0 {
		return json.Unmarshal(data, out)
	}
	return nil
}

// ---------------------------------------------------------------- app

// Output formats.
const (
	OutputTable = "table"
	OutputJSON  = "json"
	OutputYAML  = "yaml"
)

// App is the per-invocation CLI state shared by all commands.
type App struct {
	Socket string
	URL    string
	Token  string
	Output string // table | json | yaml
	// Async makes RunTask print the UPID and return instead of waiting.
	Async bool
	// PollInterval is the task status polling interval (default 500ms).
	PollInterval time.Duration

	Out io.Writer // command results
	Err io.Writer // progress, task logs, errors

	client *Client
}

// Client returns the API client configured from the global flags.
func (a *App) Client() *Client {
	if a.client == nil {
		a.client = NewClient(a.Socket, a.URL, a.Token)
	}
	return a.client
}

// Do is a shortcut for a.Client().Do.
func (a *App) Do(ctx context.Context, method, path string, body, out any) error {
	return a.Client().Do(ctx, method, path, body, out)
}

// LocalNode returns the name of the node answering the API (GET /version).
func (a *App) LocalNode(ctx context.Context) (string, error) {
	var v struct {
		Node string `json:"node"`
	}
	if err := a.Do(ctx, "GET", "/version", nil, &v); err != nil {
		return "", err
	}
	if v.Node == "" {
		return "", errors.New("daemon did not report its node name")
	}
	return v.Node, nil
}

var registry []func(*App) *cobra.Command

// Register adds a top-level command built for each invocation (call from
// init() in cli/<area>.go).
func Register(f func(*App) *cobra.Command) { registry = append(registry, f) }

// NewRootCommand builds the command tree for a.
func NewRootCommand(a *App) *cobra.Command {
	if a.Out == nil {
		a.Out = os.Stdout
	}
	if a.Err == nil {
		a.Err = os.Stderr
	}
	root := &cobra.Command{
		Use:           "archmox",
		Short:         "archmox command line (qm/pct/pvesm/pvesh-like client of the archmox API)",
		SilenceUsage:  true,
		SilenceErrors: true,
		Version:       version.Version + " (" + version.Commit + ")",
		PersistentPreRunE: func(*cobra.Command, []string) error {
			switch a.Output {
			case OutputTable, OutputJSON, OutputYAML:
			default:
				return usageError{fmt.Errorf("invalid --output %q (json, yaml or table)", a.Output)}
			}
			return nil
		},
	}
	root.SetOut(a.Out)
	root.SetErr(a.Err)
	root.SetFlagErrorFunc(func(_ *cobra.Command, err error) error { return usageError{err} })
	pf := root.PersistentFlags()
	pf.StringVar(&a.Socket, "socket", envOr("ARCHMOX_SOCKET", config.DefaultSocket), "daemon socket (env ARCHMOX_SOCKET)")
	pf.StringVar(&a.URL, "url", os.Getenv("ARCHMOX_URL"), "remote API base URL, e.g. https://node.tailnet.ts.net:8006 (env ARCHMOX_URL)")
	pf.StringVar(&a.Token, "token", os.Getenv("ARCHMOX_TOKEN"), "API token user@realm!id=secret (env ARCHMOX_TOKEN)")
	pf.StringVarP(&a.Output, "output", "o", envOr("ARCHMOX_OUTPUT", OutputTable), "output format: table, json or yaml (env ARCHMOX_OUTPUT)")
	pf.BoolVar(&a.Async, "async", false, "do not wait for tasks; print the UPID and return")
	for _, f := range registry {
		root.AddCommand(f(a))
	}
	return root
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

// usageError marks errors that exit with code 2.
type usageError struct{ error }

func (u usageError) Unwrap() error { return u.error }

// Main runs the CLI and returns the exit code: 0 ok, 1 error, 2 usage.
func Main(args []string) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return Run(ctx, &App{}, args)
}

// Run executes args with a (tests pass their own App and writers).
func Run(ctx context.Context, a *App, args []string) int {
	root := NewRootCommand(a)
	root.SetArgs(args)
	err := root.ExecuteContext(ctx)
	if err == nil {
		return 0
	}
	fmt.Fprintln(a.Err, "error:", FormatError(err))
	var u usageError
	if errors.As(err, &u) || strings.HasPrefix(err.Error(), "unknown command") ||
		strings.Contains(err.Error(), "arg(s)") || strings.HasPrefix(err.Error(), "unknown flag") {
		return 2
	}
	return 1
}

// FormatError renders API errors with their code and per-field messages.
func FormatError(err error) string {
	var e *api.Error
	if !errors.As(err, &e) {
		return err.Error()
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s (%s)", e.Detail, e.Code)
	keys := make([]string, 0, len(e.Fields))
	for k := range e.Fields {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Fprintf(&b, "\n  %s: %s", k, e.Fields[k])
	}
	return b.String()
}

// ---------------------------------------------------------------- output

// Print writes v in the --output format. For table output, a list of
// objects becomes one row per object with columns cols (default: all keys,
// sorted); an object becomes KEY/VALUE rows; scalars are printed as is.
func (a *App) Print(v any, cols ...string) error {
	switch a.Output {
	case OutputJSON:
		enc := json.NewEncoder(a.Out)
		enc.SetIndent("", "  ")
		return enc.Encode(v)
	case OutputYAML:
		g, err := generic(v)
		if err != nil {
			return err
		}
		enc := yaml.NewEncoder(a.Out)
		enc.SetIndent(2)
		if err := enc.Encode(g); err != nil {
			return err
		}
		return enc.Close()
	default:
		g, err := generic(v)
		if err != nil {
			return err
		}
		return printTable(a.Out, g, cols)
	}
}

// generic converts v to plain maps/slices using its JSON encoding, so all
// output formats use the API's snake_case field names.
func generic(v any) (any, error) {
	js, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var g any
	dec := json.NewDecoder(bytes.NewReader(js))
	dec.UseNumber()
	if err := dec.Decode(&g); err != nil {
		return nil, err
	}
	return normalizeNumbers(g), nil
}

// normalizeNumbers turns json.Number into int64 or float64 (yaml-friendly).
func normalizeNumbers(v any) any {
	switch x := v.(type) {
	case json.Number:
		if i, err := x.Int64(); err == nil {
			return i
		}
		f, _ := x.Float64()
		return f
	case map[string]any:
		for k, e := range x {
			x[k] = normalizeNumbers(e)
		}
	case []any:
		for i, e := range x {
			x[i] = normalizeNumbers(e)
		}
	}
	return v
}

func printTable(w io.Writer, g any, cols []string) error {
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	switch x := g.(type) {
	case []any:
		if len(cols) == 0 {
			set := map[string]bool{}
			for _, row := range x {
				if m, ok := row.(map[string]any); ok {
					for k := range m {
						set[k] = true
					}
				}
			}
			for k := range set {
				cols = append(cols, k)
			}
			sort.Strings(cols)
		}
		if len(cols) == 0 { // list of scalars
			for _, row := range x {
				fmt.Fprintln(tw, cell(row))
			}
			break
		}
		hdr := make([]string, len(cols))
		for i, c := range cols {
			hdr[i] = strings.ToUpper(c)
		}
		fmt.Fprintln(tw, strings.Join(hdr, "\t"))
		for _, row := range x {
			m, _ := row.(map[string]any)
			vals := make([]string, len(cols))
			for i, c := range cols {
				vals[i] = cell(m[c])
			}
			fmt.Fprintln(tw, strings.Join(vals, "\t"))
		}
	case map[string]any:
		keys := cols
		if len(keys) == 0 {
			for k := range x {
				keys = append(keys, k)
			}
			sort.Strings(keys)
		}
		for _, k := range keys {
			fmt.Fprintf(tw, "%s\t%s\n", k, cell(x[k]))
		}
	default:
		fmt.Fprintln(tw, cell(x))
	}
	return tw.Flush()
}

func cell(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case int64:
		return strconv.FormatInt(x, 10)
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case bool:
		return strconv.FormatBool(x)
	default:
		js, _ := json.Marshal(x)
		return string(js)
	}
}

// ---------------------------------------------------------------- tasks

// TaskError is returned by WaitTask/RunTask when a task ends not "ok".
type TaskError struct{ Task api.Task }

func (e *TaskError) Error() string {
	return fmt.Sprintf("task %s %s: %s", e.Task.UPID, e.Task.Status, e.Task.ExitStatus)
}

// RunTask calls an endpoint that returns 202 + api.TaskRef. With --async
// it prints the UPID; otherwise it waits, streaming the task log to a.Err,
// and fails if the task does not end "ok". With --output json|yaml the
// final api.Task is printed to a.Out.
func (a *App) RunTask(ctx context.Context, method, path string, body any) error {
	var ref api.TaskRef
	if err := a.Do(ctx, method, path, body, &ref); err != nil {
		return err
	}
	if ref.UPID == "" {
		return fmt.Errorf("%s %s: no task returned", method, path)
	}
	return a.FinishTask(ctx, ref.UPID)
}

// FinishTask handles a started task like RunTask does.
func (a *App) FinishTask(ctx context.Context, upid api.UPID) error {
	if a.Async {
		if a.Output == OutputTable {
			fmt.Fprintln(a.Out, upid)
			return nil
		}
		return a.Print(api.TaskRef{UPID: upid})
	}
	t, err := a.WaitTask(ctx, upid, true)
	if a.Output != OutputTable && t.UPID != "" {
		if perr := a.Print(t); perr != nil && err == nil {
			err = perr
		}
	}
	return err
}

// TaskPath returns the API path of a task resource ("" suffix = the task).
func TaskPath(upid api.UPID, suffix string) (string, error) {
	p, err := api.ParseUPID(upid)
	if err != nil {
		return "", err
	}
	return "/nodes/" + url.PathEscape(p.Node) + "/tasks/" + url.PathEscape(string(upid)) + suffix, nil
}

// WaitTask polls the task until it ends. With follow, new log lines are
// written to a.Err as they appear. It returns *TaskError if the task did
// not end "ok". Interrupting (ctx cancelled) leaves the task running.
func (a *App) WaitTask(ctx context.Context, upid api.UPID, follow bool) (api.Task, error) {
	statusPath, err := TaskPath(upid, "/status")
	if err != nil {
		return api.Task{}, err
	}
	logPath, _ := TaskPath(upid, "/log")
	interval := a.PollInterval
	if interval <= 0 {
		interval = 500 * time.Millisecond
	}
	next := 0
	for {
		var t api.Task
		if err := a.Do(ctx, "GET", statusPath, nil, &t); err != nil {
			return api.Task{}, err
		}
		if follow {
			for {
				var lg api.TaskLog
				if err := a.Do(ctx, "GET", fmt.Sprintf("%s?start=%d&limit=500", logPath, next), nil, &lg); err != nil {
					return t, err
				}
				for _, l := range lg.Lines {
					fmt.Fprintln(a.Err, l.T)
				}
				next += len(lg.Lines)
				if len(lg.Lines) == 0 || next >= lg.Total {
					break
				}
			}
		}
		if t.Status != api.TaskRunning {
			if t.Status != api.TaskOK {
				return t, &TaskError{Task: t}
			}
			return t, nil
		}
		select {
		case <-ctx.Done():
			return t, fmt.Errorf("stopped waiting; task %s keeps running: %w", upid, ctx.Err())
		case <-time.After(interval):
		}
	}
}

// ---------------------------------------------------------------- builtin commands

func init() {
	Register(versionCmd)
	Register(apiCmd)
	Register(taskCmd)
}

func versionCmd(a *App) *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "print CLI and daemon versions",
		Args:  cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			out := map[string]any{"cli": map[string]string{"version": version.Version, "commit": version.Commit}}
			var d map[string]any
			derr := a.Do(c.Context(), "GET", "/version", nil, &d)
			if derr == nil {
				out["daemon"] = d
			}
			if a.Output != OutputTable {
				if err := a.Print(out); err != nil {
					return err
				}
				return derr
			}
			fmt.Fprintf(a.Out, "archmox CLI %s (%s)\n", version.Version, version.Commit)
			if derr != nil {
				return fmt.Errorf("daemon: %w", derr)
			}
			fmt.Fprintf(a.Out, "archmoxd %v (%v) api %v on %v\n", d["version"], d["commit"], d["api"], d["node"])
			return nil
		},
	}
}

func apiCmd(a *App) *cobra.Command {
	var data string
	cmd := &cobra.Command{
		Use:   "api <get|post|put|delete|create|set> <path> [json-body]",
		Short: "raw API call (pvesh equivalent); 202 tasks are waited for unless --async",
		Long: `Calls /api/v1<path>. The body is the third argument or --data
(JSON, @file, or - for stdin). "create" and "set" are aliases of post and put.`,
		Example: `  archmox api get /version
  archmox api get '/nodes/omarchyhq/tasks?limit=5' -o json
  archmox api post /apply --data @resources.json`,
		Args: cobra.RangeArgs(2, 3),
		RunE: func(c *cobra.Command, args []string) error {
			method := strings.ToUpper(args[0])
			switch method {
			case "CREATE":
				method = "POST"
			case "SET":
				method = "PUT"
			case "GET", "POST", "PUT", "DELETE":
			default:
				return usageError{fmt.Errorf("unknown method %q", args[0])}
			}
			path := args[1]
			if !strings.HasPrefix(path, "/") {
				path = "/" + path
			}
			raw := data
			if len(args) == 3 {
				if raw != "" {
					return usageError{errors.New("give the body either as argument or with --data")}
				}
				raw = args[2]
			}
			var body any
			if raw != "" {
				b, err := readBody(raw)
				if err != nil {
					return err
				}
				if err := json.Unmarshal(b, &body); err != nil {
					return fmt.Errorf("body: %w", err)
				}
			}
			var out any
			if err := a.Do(c.Context(), method, path, body, &out); err != nil {
				return err
			}
			if m, ok := out.(map[string]any); ok && len(m) == 1 && method != "GET" {
				if u, ok := m["upid"].(string); ok {
					return a.FinishTask(c.Context(), api.UPID(u))
				}
			}
			if out == nil {
				return nil
			}
			return a.Print(out)
		},
	}
	cmd.Flags().StringVarP(&data, "data", "d", "", "JSON body, @file or - (stdin)")
	return cmd
}

func readBody(s string) ([]byte, error) {
	switch {
	case s == "-":
		return io.ReadAll(os.Stdin)
	case strings.HasPrefix(s, "@"):
		return os.ReadFile(s[1:])
	default:
		return []byte(s), nil
	}
}

var taskColumns = []string{"upid", "type", "id", "user", "status", "exitstatus", "starttime"}

func taskCmd(a *App) *cobra.Command {
	cmd := &cobra.Command{Use: "task", Short: "list, inspect, follow and stop tasks"}
	var node, typ, vmid, user string
	var running bool
	var limit, start int
	list := &cobra.Command{
		Use:   "list",
		Short: "list tasks of a node (newest first)",
		Args:  cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			n := node
			if n == "" {
				var err error
				if n, err = a.LocalNode(c.Context()); err != nil {
					return err
				}
			}
			q := url.Values{}
			if typ != "" {
				q.Set("typefilter", typ)
			}
			if vmid != "" {
				q.Set("vmid", vmid)
			}
			if user != "" {
				q.Set("userfilter", user)
			}
			if running {
				q.Set("running", "true")
			}
			q.Set("limit", strconv.Itoa(limit))
			q.Set("start", strconv.Itoa(start))
			var out []api.Task
			if err := a.Do(c.Context(), "GET", "/nodes/"+url.PathEscape(n)+"/tasks?"+q.Encode(), nil, &out); err != nil {
				return err
			}
			if out == nil {
				out = []api.Task{}
			}
			return a.Print(out, taskColumns...)
		},
	}
	f := list.Flags()
	f.StringVar(&node, "node", "", "node (default: the node answering the API)")
	f.StringVar(&typ, "type", "", "only this task type (qmstart, ...)")
	f.StringVar(&vmid, "vmid", "", "only tasks for this object id")
	f.StringVar(&user, "user", "", "only tasks of this user")
	f.BoolVar(&running, "running", false, "only running tasks")
	f.IntVar(&limit, "limit", 50, "maximum number of tasks")
	f.IntVar(&start, "start", 0, "skip this many tasks")

	status := &cobra.Command{
		Use: "status <upid>", Short: "show a task", Args: cobra.ExactArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			p, err := TaskPath(api.UPID(args[0]), "/status")
			if err != nil {
				return err
			}
			var t api.Task
			if err := a.Do(c.Context(), "GET", p, nil, &t); err != nil {
				return err
			}
			return a.Print(t, taskColumns...)
		},
	}

	var follow bool
	var lstart, llimit int
	logc := &cobra.Command{
		Use: "log <upid>", Short: "print a task log (-f follows until the task ends)", Args: cobra.ExactArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			upid := api.UPID(args[0])
			if follow {
				a2 := *a
				a2.Err = a.Out
				_, err := a2.WaitTask(c.Context(), upid, true)
				return err
			}
			p, err := TaskPath(upid, "/log")
			if err != nil {
				return err
			}
			var lg api.TaskLog
			if err := a.Do(c.Context(), "GET", fmt.Sprintf("%s?start=%d&limit=%d", p, lstart, llimit), nil, &lg); err != nil {
				return err
			}
			if a.Output != OutputTable {
				return a.Print(lg)
			}
			for _, l := range lg.Lines {
				fmt.Fprintln(a.Out, l.T)
			}
			return nil
		},
	}
	logc.Flags().BoolVarP(&follow, "follow", "f", false, "follow the log until the task ends")
	logc.Flags().IntVar(&lstart, "start", 0, "first line")
	logc.Flags().IntVar(&llimit, "limit", 5000, "maximum number of lines")

	wait := &cobra.Command{
		Use: "wait <upid>", Short: "wait for a task to end (exit 1 unless it ends ok)", Args: cobra.ExactArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			t, err := a.WaitTask(c.Context(), api.UPID(args[0]), false)
			if t.UPID != "" {
				if perr := a.Print(t, taskColumns...); perr != nil && err == nil {
					err = perr
				}
			}
			return err
		},
	}

	stop := &cobra.Command{
		Use: "stop <upid>", Short: "abort a running task", Args: cobra.ExactArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			p, err := TaskPath(api.UPID(args[0]), "")
			if err != nil {
				return err
			}
			return a.Do(c.Context(), "DELETE", p, nil, nil)
		},
	}
	cmd.AddCommand(list, status, logc, wait, stop)
	return cmd
}
