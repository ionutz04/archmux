// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package backup

// Notifications (NTF-01): one cluster-wide target (sendmail, webhook or
// gotify) and a matcher (the "on" event list). Every node sends its own
// events: backup task results, the pacman update check (event
// node.updates from the host module), VMs running a replaced QEMU binary
// (polled) and cluster membership changes.

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os/exec"
	"strings"
	"sync"
	"time"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/server"
	"archmox.dev/archmox/internal/store"
)

const secretMask = "**********"

var notifyEvents = []string{"backup-failed", "backup-ok", "updates", "needs-restart", "cluster"}

type notifier struct {
	m      *Module
	client *http.Client
	// Sendmail is the sendmail binary (tests replace it).
	sendmail []string

	mu       sync.Mutex
	restarts map[api.VMID]bool // VMs already reported as needing a restart
}

func newNotifier(m *Module) *notifier {
	return &notifier{m: m, client: &http.Client{Timeout: 15 * time.Second}, sendmail: []string{"sendmail", "-t", "-oi"}, restarts: map[api.VMID]bool{}}
}

func (n *notifier) target(ctx context.Context) (api.NotificationTarget, uint64, error) {
	var t api.NotificationTarget
	e, err := n.m.deps.Store.Get(ctx, store.KeyNotifications)
	if err != nil {
		if api.IsCode(err, api.CodeNotFound) {
			return api.NotificationTarget{Type: "none"}, 0, nil
		}
		return t, 0, err
	}
	if err := json.Unmarshal(e.Value, &t); err != nil {
		return t, 0, err
	}
	if t.Type == "" {
		t.Type = "none"
	}
	return t, e.Revision, nil
}

// notify sends ev if the target matches it; errors are logged.
func (n *notifier) notify(ctx context.Context, ev api.Notification) {
	if n == nil {
		return
	}
	t, _, err := n.target(ctx)
	if err != nil || t.Type == "none" || !contains(t.On, ev.Event) {
		return
	}
	if err := n.send(ctx, t, ev); err != nil {
		n.m.log.Warn("notification not sent", "event", ev.Event, "type", t.Type, "err", err)
	}
}

func (n *notifier) send(ctx context.Context, t api.NotificationTarget, ev api.Notification) error {
	if ev.Node == "" {
		ev.Node = n.m.node
	}
	if ev.Time.IsZero() {
		ev.Time = n.m.Now()
	}
	if ev.Severity == "" {
		ev.Severity = "info"
	}
	title := fmt.Sprintf("[archmox %s] %s", ev.Node, ev.Title)
	switch t.Type {
	case "sendmail":
		var msg bytes.Buffer
		fmt.Fprintf(&msg, "To: %s\nSubject: %s\nContent-Type: text/plain; charset=utf-8\nX-Archmox-Event: %s\n\n%s\n\n-- \narchmox on %s, %s\n",
			t.MailTo, mimeHeader(title), ev.Event, ev.Message, ev.Node, ev.Time.Format(time.RFC1123Z))
		if _, err := exec.LookPath(n.sendmail[0]); err != nil {
			return fmt.Errorf("%s not found (install an MTA such as msmtp-mta or postfix): %w", n.sendmail[0], err)
		}
		cmd := exec.CommandContext(ctx, n.sendmail[0], n.sendmail[1:]...)
		cmd.Stdin = &msg
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("sendmail: %v: %s", err, strings.TrimSpace(string(out)))
		}
		return nil
	case "webhook":
		body, _ := json.Marshal(struct {
			api.Notification
			Text string `json:"text"` // Slack/Mattermost-compatible summary
		}{ev, title + "\n" + ev.Message})
		return n.post(ctx, t.WebhookURL, nil, body)
	case "gotify":
		prio := map[string]int{"error": 8, "warning": 5}[ev.Severity]
		if prio == 0 {
			prio = 2
		}
		body, _ := json.Marshal(map[string]any{"title": title, "message": ev.Message, "priority": prio,
			"extras": map[string]any{"archmox": map[string]string{"event": ev.Event, "node": ev.Node}}})
		u := strings.TrimRight(t.GotifyURL, "/") + "/message"
		return n.post(ctx, u, map[string]string{"X-Gotify-Key": t.GotifyToken}, body)
	}
	return nil
}

func mimeHeader(s string) string {
	for _, r := range s {
		if r > 127 {
			return "=?UTF-8?B?" + base64Std(s) + "?="
		}
	}
	return s
}

func (n *notifier) post(ctx context.Context, u string, hdr map[string]string, body []byte) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "archmox")
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := n.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("%s answered %s: %s", u, resp.Status, strings.TrimSpace(string(b)))
	}
	return nil
}

// run turns bus events (and a needs-restart poll) into notifications.
func (n *notifier) run(ctx context.Context) {
	if n.m.deps.Events == nil {
		return
	}
	evs := n.m.deps.Events.Subscribe(ctx, func(e api.Event) bool {
		switch e.Type {
		case "task.end", "node.updates", "cluster.member":
			return true
		}
		return false
	})
	poll := time.NewTicker(10 * time.Minute)
	defer poll.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case e, ok := <-evs:
			if !ok {
				return
			}
			if ev, ok := n.fromEvent(e); ok {
				n.notify(ctx, ev)
			}
		case <-poll.C:
			n.pollRestarts(ctx)
		}
	}
}

// fromEvent maps a bus event to a notification.
func (n *notifier) fromEvent(e api.Event) (api.Notification, bool) {
	switch e.Type {
	case "task.end":
		var t api.Task
		if json.Unmarshal(e.Data, &t) != nil || t.Node != n.m.node || t.Type != "vzdump" {
			return api.Notification{}, false
		}
		what := "guest " + t.ID
		if t.ID == "" {
			what = "guests"
		} else if _, err := api.ParseVMID(t.ID); err != nil {
			what = "job " + t.ID // multi-guest job run: ID is the job id
		}
		if t.ExitStatus == "OK" || t.ExitStatus == "" {
			return api.Notification{Event: "backup-ok", Severity: "info", Title: "Backup of " + what + " finished",
				Message: fmt.Sprintf("Task %s finished successfully.", t.UPID)}, true
		}
		return api.Notification{Event: "backup-failed", Severity: "error", Title: "Backup of " + what + " FAILED",
			Message: fmt.Sprintf("Task %s failed: %s", t.UPID, t.ExitStatus)}, true
	case "node.updates":
		var d struct {
			Count   int      `json:"count"`
			New     *int     `json:"new"`
			Affects []string `json:"affects"`
		}
		// Only when the check found updates that were not there before.
		if json.Unmarshal(e.Data, &d) != nil || d.Count == 0 || d.New != nil && *d.New == 0 || e.Node != n.m.node {
			return api.Notification{}, false
		}
		msg := fmt.Sprintf("%d package update(s) are available on %s.", d.Count, e.Node)
		sev := "info"
		if len(d.Affects) > 0 {
			msg += " They affect " + strings.Join(d.Affects, ", ") + "; running guests keep the old binaries until restarted."
			sev = "warning"
		}
		return api.Notification{Event: "updates", Severity: sev, Title: "Package updates available", Message: msg + " archmox never upgrades by itself: run pacman -Syu on the node."}, true
	case "cluster.member":
		var d struct {
			Node   string `json:"node"`
			Action string `json:"action"`
		}
		if json.Unmarshal(e.Data, &d) != nil {
			return api.Notification{}, false
		}
		return api.Notification{Event: "cluster", Severity: "warning", Title: "Cluster membership changed",
			Message: fmt.Sprintf("Node %s %s.", d.Node, d.Action)}, true
	}
	return api.Notification{}, false
}

// pollRestarts reports running VMs whose QEMU binary was replaced.
func (n *notifier) pollRestarts(ctx context.Context) {
	if n.m.VM == nil {
		return
	}
	guests, err := n.m.localGuests(ctx)
	if err != nil {
		return
	}
	var hit []string
	for _, g := range guests {
		if g.Type != api.GuestQEMU {
			continue
		}
		need, err := n.m.VM.QEMUNeedsRestart(ctx, g.VMID)
		n.mu.Lock()
		was := n.restarts[g.VMID]
		n.restarts[g.VMID] = err == nil && need
		n.mu.Unlock()
		if err == nil && need && !was {
			hit = append(hit, fmt.Sprintf("%d (%s)", g.VMID, g.Name))
		}
	}
	if len(hit) > 0 {
		n.notify(ctx, api.Notification{Event: "needs-restart", Severity: "warning", Title: "VMs need a restart",
			Message: "These VMs run a QEMU binary that was replaced by an update; restart them to use the new version: " + strings.Join(hit, ", ")})
	}
}

// ---------------------------------------------------------------- API

func (m *Module) hGetNotify(r *server.Request) (any, error) {
	t, _, err := m.ntf.target(r.Context())
	if err != nil {
		return nil, err
	}
	if t.GotifyToken != "" {
		t.GotifyToken = secretMask
	}
	if t.On == nil {
		t.On = []string{}
	}
	return t, nil
}

func validURL(s string) bool {
	u, err := url.Parse(s)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
}

func (m *Module) validateTarget(t *api.NotificationTarget, cur api.NotificationTarget) error {
	f := map[string]string{}
	if t.Type == "" {
		t.Type = "none"
	}
	if t.GotifyToken == secretMask {
		t.GotifyToken = cur.GotifyToken
	}
	switch t.Type {
	case "none":
	case "sendmail":
		if !strings.Contains(t.MailTo, "@") || strings.ContainsAny(t.MailTo, "\r\n") {
			f["mailto"] = "an e-mail address is required"
		}
	case "webhook":
		if !validURL(t.WebhookURL) {
			f["webhook_url"] = "an http(s) URL is required"
		}
	case "gotify":
		if !validURL(t.GotifyURL) {
			f["gotify_url"] = "the http(s) URL of the gotify server is required"
		}
		if t.GotifyToken == "" {
			f["gotify_token"] = "an application token is required"
		}
	default:
		f["type"] = "must be none, sendmail, webhook or gotify"
	}
	for _, e := range t.On {
		if !contains(notifyEvents, e) {
			f["on"] = "unknown event " + e + " (" + strings.Join(notifyEvents, ", ") + ")"
		}
	}
	if len(f) > 0 {
		return api.Validation(f)
	}
	return nil
}

func (m *Module) hSetNotify(r *server.Request) (any, error) {
	var t api.NotificationTarget
	if err := r.Decode(&t); err != nil {
		return nil, err
	}
	cur, rev, err := m.ntf.target(r.Context())
	if err != nil {
		return nil, err
	}
	if err := m.validateTarget(&t, cur); err != nil {
		return nil, err
	}
	if jsonEqual(t, cur) {
		return api.Updated{Changed: false}, nil
	}
	b, _ := json.Marshal(t)
	expect := rev
	if rev == 0 {
		expect = store.AnyRevision
	}
	if _, err := m.deps.Store.Put(r.Context(), store.KeyNotifications, b, expect); err != nil {
		return nil, err
	}
	return api.Updated{Changed: true}, nil
}

// testResult is the body of POST /cluster/notifications/test.
type testResult struct {
	Sent    bool   `json:"sent"`
	Type    string `json:"type"`
	Message string `json:"message,omitempty"`
}

// hTestNotify sends a test message to the stored target, or to the target
// in the body (to try settings before saving them).
func (m *Module) hTestNotify(r *server.Request) (any, error) {
	cur, _, err := m.ntf.target(r.Context())
	if err != nil {
		return nil, err
	}
	t := cur
	if r.HTTP.ContentLength != 0 {
		var body api.NotificationTarget
		if err := r.Decode(&body); err != nil {
			return nil, err
		}
		if body.Type != "" {
			t = body
		}
	}
	if err := m.validateTarget(&t, cur); err != nil {
		return nil, err
	}
	if t.Type == "none" {
		return nil, api.BadRequest("no notification target is configured")
	}
	ev := api.Notification{Event: "test", Severity: "info", Title: "Test notification",
		Message: "This is a test notification from archmox. If you can read it, the " + t.Type + " target works."}
	if err := m.ntf.send(r.Context(), t, ev); err != nil {
		return testResult{Sent: false, Type: t.Type, Message: err.Error()}, nil
	}
	return testResult{Sent: true, Type: t.Type}, nil
}

func base64Std(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }
