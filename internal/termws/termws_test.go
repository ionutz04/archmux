// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package termws

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// TestProtocol drives the server side with the frames the web UI sends
// (web/src/components/console/XtermConsole.tsx).
func TestProtocol(t *testing.T) {
	var in syncBuf
	var mu sync.Mutex
	var sizes [][2]int
	done := make(chan error, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer c.CloseNow()
		ctx := r.Context()
		if _, err := (Output{Ctx: ctx, Conn: c}).Write([]byte("login: ")); err != nil {
			t.Error(err)
		}
		done <- ReadInput(ctx, c, &in, func(cols, rows int) {
			mu.Lock()
			sizes = append(sizes, [2]int{cols, rows})
			mu.Unlock()
		})
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	typ, msg, err := c.Read(ctx)
	if err != nil || typ != websocket.MessageBinary || string(msg) != "login: " {
		t.Fatalf("output frame: %v %q %v", typ, msg, err)
	}
	send := func(typ websocket.MessageType, s string) {
		t.Helper()
		if err := c.Write(ctx, typ, []byte(s)); err != nil {
			t.Fatal(err)
		}
	}
	send(websocket.MessageText, `{"type":"resize","cols":120,"rows":40}`)
	send(websocket.MessageBinary, "root\r")
	send(websocket.MessageText, `{"type":"ping"}`)
	send(websocket.MessageText, `0:3:abc`) // Proxmox framing: ignored
	send(websocket.MessageText, `{"type":"resize","cols":0,"rows":40}`)
	send(websocket.MessageText, `{"type":"resize","cols":99999,"rows":1}`)
	send(websocket.MessageBinary, "ls\r")
	c.Close(websocket.StatusNormalClosure, "")
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("server did not finish")
	}
	if got := in.String(); got != "root\rls\r" {
		t.Fatalf("input: %q", got)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(sizes) != 1 || sizes[0] != [2]int{120, 40} {
		t.Fatalf("resizes: %v", sizes)
	}
}

func TestParseControl(t *testing.T) {
	for in, want := range map[string]bool{`{"type":"ping"}`: true, `{"type":"resize","cols":1,"rows":2}`: true, `{}`: false, `2`: false, `x`: false} {
		if _, ok := ParseControl([]byte(in)); ok != want {
			t.Errorf("%s: %v", in, ok)
		}
	}
}
