// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

// Package termws implements the one WebSocket protocol of every
// .../termproxy/ws endpoint (node shell, VM serial console, CT console and
// shell) and the web UI's xterm.js console:
//
//	URL              .../termproxy/ws?vncticket=<one-time ticket from POST .../termproxy>
//	server -> client binary frames: terminal output bytes
//	client -> server binary frames: terminal input bytes
//	                 text frames:   JSON control messages
//	                   {"type":"resize","cols":N,"rows":M}  (on open and on every resize)
//	                   {"type":"ping"}                      (keepalive, ignored)
//
// Unknown or malformed control messages are ignored. There is no
// handshake message: output starts with the first binary frame. The
// Proxmox "0:<len>:<data>" framing is not supported.
package termws

import (
	"context"
	"encoding/json"
	"io"

	"github.com/coder/websocket"
)

// Control is a client -> server text frame.
type Control struct {
	Type string `json:"type"` // "resize" | "ping"
	Cols int    `json:"cols,omitempty"`
	Rows int    `json:"rows,omitempty"`
}

// MaxDim bounds accepted terminal sizes.
const MaxDim = 10000

// ParseControl decodes a text frame. ok is false for anything that is not
// a well-formed control message.
func ParseControl(data []byte) (c Control, ok bool) {
	if json.Unmarshal(data, &c) != nil || c.Type == "" {
		return Control{}, false
	}
	return c, true
}

// ReadInput reads client frames until the connection fails or ctx ends:
// binary frames are written to in, resize messages call resize (nil:
// ignored, e.g. for a serial line). It returns the read or write error.
func ReadInput(ctx context.Context, c *websocket.Conn, in io.Writer, resize func(cols, rows int)) error {
	for {
		typ, data, err := c.Read(ctx)
		if err != nil {
			return err
		}
		if typ == websocket.MessageBinary {
			if len(data) == 0 {
				continue
			}
			if _, err := in.Write(data); err != nil {
				return err
			}
			continue
		}
		ctl, ok := ParseControl(data)
		if !ok {
			continue
		}
		if ctl.Type == "resize" && resize != nil && ctl.Cols > 0 && ctl.Rows > 0 && ctl.Cols < MaxDim && ctl.Rows < MaxDim {
			resize(ctl.Cols, ctl.Rows)
		}
	}
}

// Output is an io.Writer that sends each Write as one binary frame.
type Output struct {
	Ctx  context.Context
	Conn *websocket.Conn
}

func (w Output) Write(p []byte) (int, error) {
	if err := w.Conn.Write(w.Ctx, websocket.MessageBinary, p); err != nil {
		return 0, err
	}
	return len(p), nil
}
