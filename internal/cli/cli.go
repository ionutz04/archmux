// Package cli is the `archmox` command framework and API client. Owned by WP-core.
//
// Skeleton: stdlib flag parsing with a flat command registry. In phase 0
// WP-core switches to spf13/cobra and keeps Register's role: each area adds
// its command tree in its own file (cli/vm.go owned by WP-vm, cli/ct.go by
// WP-ct, ...) through init() { Register(...) }, so nobody edits main.go.
//
// The CLI is a pure API client: on the node it talks to the daemon socket
// (peercred auth), remotely to https://<node>.<tailnet>.ts.net:8006 with an
// API token. Every command has --output json|yaml|table.
package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/auth"
	"archmox.dev/archmox/internal/config"
	"archmox.dev/archmox/internal/version"
)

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

// Do sends a request to /api/v1<path>. body and out may be nil.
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
	if c.Token != "" {
		req.Header.Set("Authorization", auth.TokenAuthPref+c.Token)
	}
	resp, err := c.hc.Do(req)
	if err != nil {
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
			return &e
		}
		return fmt.Errorf("%s %s: %s", method, path, resp.Status)
	}
	if out != nil && len(data) > 0 {
		return json.Unmarshal(data, out)
	}
	return nil
}

// Command is a top-level CLI command.
type Command struct {
	Name    string
	Summary string
	Run     func(ctx context.Context, c *Client, args []string) error
}

var commands = map[string]Command{}

// Register adds a top-level command (call from init()).
func Register(cmd Command) { commands[cmd.Name] = cmd }

func init() {
	Register(Command{Name: "version", Summary: "print CLI and daemon versions", Run: runVersion})
	Register(Command{Name: "api", Summary: "raw API call: api get|post|put|delete <path> [json-body] (pvesh equivalent)", Run: runAPI})
}

func runVersion(ctx context.Context, c *Client, _ []string) error {
	fmt.Printf("archmox CLI %s (%s)\n", version.Version, version.Commit)
	var v map[string]any
	if err := c.Do(ctx, "GET", "/version", nil, &v); err != nil {
		return fmt.Errorf("daemon: %w", err)
	}
	fmt.Printf("archmoxd %v on %v\n", v["version"], v["node"])
	return nil
}

func runAPI(ctx context.Context, c *Client, args []string) error {
	if len(args) < 2 {
		return fmt.Errorf("usage: archmox api get|post|put|delete <path> [json-body]")
	}
	var body any
	if len(args) > 2 {
		if err := json.Unmarshal([]byte(args[2]), &body); err != nil {
			return fmt.Errorf("body: %w", err)
		}
	}
	var out any
	if err := c.Do(ctx, strings.ToUpper(args[0]), args[1], body, &out); err != nil {
		return err
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(out)
}

// Main runs the CLI and returns the exit code.
func Main(args []string) int {
	fs := flag.NewFlagSet("archmox", flag.ContinueOnError)
	socket := fs.String("socket", config.DefaultSocket, "daemon socket")
	url := fs.String("url", os.Getenv("ARCHMOX_URL"), "remote API base URL (https://node.tailnet.ts.net:8006)")
	token := fs.String("token", os.Getenv("ARCHMOX_TOKEN"), "API token user@realm!id=secret")
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: archmox [--socket S | --url U --token T] <command> [args]")
		names := make([]string, 0, len(commands))
		for n := range commands {
			names = append(names, n)
		}
		sort.Strings(names)
		for _, n := range names {
			fmt.Fprintf(os.Stderr, "  %-10s %s\n", n, commands[n].Summary)
		}
	}
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() == 0 {
		fs.Usage()
		return 2
	}
	cmd, ok := commands[fs.Arg(0)]
	if !ok {
		fmt.Fprintf(os.Stderr, "unknown command %q\n", fs.Arg(0))
		fs.Usage()
		return 2
	}
	c := NewClient(*socket, *url, *token)
	if err := cmd.Run(context.Background(), c, fs.Args()[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		return 1
	}
	return 0
}
