// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package host

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

// RRD is a set of round-robin archives at several resolutions, each point
// the average of the samples that fell into its step (MON-01).
type RRD struct {
	mu    sync.Mutex
	Tiers []*Tier `json:"tiers"`
}

type Tier struct {
	Step   time.Duration `json:"step"`
	Size   int           `json:"size"`
	Points []Point       `json:"points"` // oldest first
}

type Point struct {
	T int64              `json:"t"` // bucket start, unix seconds
	N int                `json:"n"` // samples averaged
	V map[string]float64 `json:"v"`
}

// SampleInterval is the collector period.
const SampleInterval = 10 * time.Second

// NewRRD creates the default archives: 10 s × 1 h (for timeframe=hour),
// 1 min × 70 h, 30 min × 35 d and 6 h × 1 y (ARCHITECTURE §14).
func NewRRD() *RRD {
	return &RRD{Tiers: []*Tier{
		{Step: SampleInterval, Size: 360},
		{Step: time.Minute, Size: 70 * 60},
		{Step: 30 * time.Minute, Size: 35 * 48},
		{Step: 6 * time.Hour, Size: 4 * 366},
	}}
}

// Add records a sample at t.
func (r *RRD) Add(t time.Time, v map[string]float64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, tr := range r.Tiers {
		b := t.Truncate(tr.Step).Unix()
		if n := len(tr.Points); n > 0 && tr.Points[n-1].T == b {
			p := &tr.Points[n-1]
			for k, x := range v {
				p.V[k] = (p.V[k]*float64(p.N) + x) / float64(p.N+1)
			}
			p.N++
			continue
		}
		cp := make(map[string]float64, len(v))
		for k, x := range v {
			cp[k] = x
		}
		tr.Points = append(tr.Points, Point{T: b, N: 1, V: cp})
		if len(tr.Points) > tr.Size {
			tr.Points = append(tr.Points[:0:0], tr.Points[len(tr.Points)-tr.Size:]...)
		}
	}
}

// Timeframes map the API's timeframe parameter to (tier step, window).
var Timeframes = map[string]struct {
	Step   time.Duration
	Window time.Duration
}{
	"hour":  {SampleInterval, time.Hour},
	"day":   {time.Minute, 24 * time.Hour},
	"week":  {30 * time.Minute, 7 * 24 * time.Hour},
	"month": {30 * time.Minute, 30 * 24 * time.Hour},
	"year":  {6 * time.Hour, 365 * 24 * time.Hour},
}

// Series returns the points of timeframe ending at now, as rows
// {"time": unix, <metric>: value, ...}.
func (r *RRD) Series(timeframe string, now time.Time) ([]map[string]any, bool) {
	tf, ok := Timeframes[timeframe]
	if !ok {
		return nil, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	var tr *Tier
	for _, t := range r.Tiers {
		if t.Step == tf.Step {
			tr = t
		}
	}
	out := []map[string]any{}
	if tr == nil {
		return out, true
	}
	from := now.Add(-tf.Window).Unix()
	for _, p := range tr.Points {
		if p.T < from {
			continue
		}
		row := make(map[string]any, len(p.V)+1)
		row["time"] = p.T
		keys := make([]string, 0, len(p.V))
		for k := range p.V {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			row[k] = p.V[k]
		}
		out = append(out, row)
	}
	return out, true
}

// Save writes the archives to path atomically.
func (r *RRD) Save(path string) error {
	r.mu.Lock()
	b, err := json.Marshal(r)
	r.mu.Unlock()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// LoadRRD reads archives saved by Save; tiers whose step or size changed
// are reset.
func LoadRRD(path string) *RRD {
	r := NewRRD()
	b, err := os.ReadFile(path)
	if err != nil {
		return r
	}
	var saved RRD
	if json.Unmarshal(b, &saved) != nil {
		return r
	}
	for i, t := range r.Tiers {
		for _, s := range saved.Tiers {
			if s.Step == t.Step && s.Size == t.Size && len(s.Points) <= s.Size {
				r.Tiers[i].Points = s.Points
			}
		}
	}
	return r
}
