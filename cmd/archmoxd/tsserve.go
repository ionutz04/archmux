// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"archmox.dev/archmox/internal/config"
)

// tsRunner runs the tailscale CLI (replaced in tests).
type tsRunner func(ctx context.Context, args ...string) ([]byte, error)

func tailscaleCLI(ctx context.Context, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "tailscale", args...).CombinedOutput()
	if err != nil {
		return out, fmt.Errorf("tailscale %s: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return out, nil
}

// serveStatus is the subset of `tailscale serve status --json` we read.
type serveStatus struct {
	TCP map[string]struct {
		HTTPS        bool   `json:"HTTPS"`
		HTTP         bool   `json:"HTTP"`
		TCPForward   string `json:"TCPForward"`
		TerminateTLS string `json:"TerminateTLS"`
	} `json:"TCP"`
	Web map[string]struct {
		Handlers map[string]struct {
			Proxy string `json:"Proxy"`
			Path  string `json:"Path"`
			Text  string `json:"Text"`
		} `json:"Handlers"`
	} `json:"Web"`
}

// portState reports how port is served: "" (not served), "ours" (only our
// unix target on "/"), or a description of the foreign configuration.
func portState(st serveStatus, port int, target string) string {
	p := strconv.Itoa(port)
	tcp, inTCP := st.TCP[p]
	var foreign []string
	ours := false
	for hostport, web := range st.Web {
		if !strings.HasSuffix(hostport, ":"+p) {
			continue
		}
		for mount, h := range web.Handlers {
			if mount == "/" && h.Proxy == target {
				ours = true
				continue
			}
			desc := h.Proxy
			if desc == "" {
				desc = h.Path + h.Text
			}
			foreign = append(foreign, mount+" -> "+desc)
		}
	}
	if inTCP && tcp.TCPForward != "" {
		foreign = append(foreign, "tcp forward to "+tcp.TCPForward)
	}
	switch {
	case len(foreign) > 0:
		return strings.Join(foreign, ", ")
	case ours:
		return "ours"
	case inTCP:
		return "port configured without handlers"
	}
	return ""
}

// tsserve implements `archmoxd tsserve up|down`. It only ever touches
// tailscale.serve.https_port and refuses when that port serves anything
// else; it never runs `tailscale serve reset`.
func tsserve(ctx context.Context, cfg *config.Config, action string, run tsRunner) (string, error) {
	port := cfg.Tailscale.Serve.HTTPSPort
	target := "unix:" + cfg.Listen.ProxySocket
	out, err := run(ctx, "serve", "status", "--json")
	if err != nil {
		return "", err
	}
	var st serveStatus
	if len(strings.TrimSpace(string(out))) > 0 {
		if err := json.Unmarshal(out, &st); err != nil {
			return "", fmt.Errorf("parsing tailscale serve status: %w", err)
		}
	}
	state := portState(st, port, target)
	switch action {
	case "up":
		switch state {
		case "ours":
			return fmt.Sprintf("https:%d already serves %s", port, target), nil
		case "":
			if _, err := run(ctx, "serve", "--bg", fmt.Sprintf("--https=%d", port), target); err != nil {
				return "", err
			}
			return fmt.Sprintf("https:%d now serves %s", port, target), nil
		}
		return "", fmt.Errorf("refusing: https:%d is already served by something else (%s); change tailscale.serve.https_port", port, state)
	case "down":
		switch state {
		case "":
			return fmt.Sprintf("https:%d is not served; nothing to do", port), nil
		case "ours":
			if _, err := run(ctx, "serve", fmt.Sprintf("--https=%d", port), "off"); err != nil {
				return "", err
			}
			return fmt.Sprintf("https:%d removed", port), nil
		}
		return "", fmt.Errorf("refusing: https:%d serves something other than archmox (%s)", port, state)
	}
	return "", fmt.Errorf("usage: archmoxd tsserve up|down")
}
