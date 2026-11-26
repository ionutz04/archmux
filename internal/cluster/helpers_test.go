// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package cluster

import (
	"bytes"
	"encoding/json"
	"io"
	"testing"

	"github.com/hashicorp/raft"
)

func logCmd(t *testing.T, c command) *raft.Log {
	t.Helper()
	b, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	return &raft.Log{Type: raft.LogCommand, Data: b}
}

// memSink is an in-memory raft.SnapshotSink.
type memSink struct {
	bytes.Buffer
	cancelled bool
}

func (s *memSink) ID() string                  { return "mem" }
func (s *memSink) Cancel() error               { s.cancelled = true; return nil }
func (s *memSink) Close() error                { return nil }
func (s *memSink) reader() io.ReadCloser       { return io.NopCloser(bytes.NewReader(s.Bytes())) }
func (s *memSink) Write(p []byte) (int, error) { return s.Buffer.Write(p) }
