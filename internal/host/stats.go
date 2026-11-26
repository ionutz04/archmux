// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package host

import (
	"context"
	"runtime"
	"sync"
	"time"
)

// Collector samples node metrics every SampleInterval into an RRD.
type Collector struct {
	fs    ProcFS
	rrd   *RRD
	disk  string // filesystem whose usage is reported (state dir)
	mu    sync.Mutex
	prev  sample
	last  map[string]float64
	hasPv bool
	// OnSample, if set, runs after every node sample (guest and storage
	// sampling shares the 10 s tick).
	OnSample func(now time.Time)
}

type sample struct {
	t                   time.Time
	cpuTotal, cpuIdle   uint64
	netIn, netOut       uint64
	diskRead, diskWrite uint64
}

func NewCollector(fs ProcFS, rrd *RRD, diskPath string) *Collector {
	return &Collector{fs: fs, rrd: rrd, disk: diskPath}
}

// Sample takes one measurement and records it (rates need a previous
// sample; the first call only primes the counters).
func (c *Collector) Sample(now time.Time) map[string]float64 {
	s := sample{t: now}
	s.cpuTotal, s.cpuIdle, _ = c.fs.cpuTimes()
	s.netIn, s.netOut = c.fs.netBytes()
	s.diskRead, s.diskWrite = c.fs.diskBytes()
	memTotal, memUsed, swapTotal, swapUsed, _ := c.fs.memInfo()
	rootTotal, rootUsed := fsUsage(c.disk)

	v := map[string]float64{
		"maxcpu":    float64(runtime.NumCPU()),
		"memtotal":  float64(memTotal),
		"memused":   float64(memUsed),
		"swaptotal": float64(swapTotal),
		"swapused":  float64(swapUsed),
		"roottotal": float64(rootTotal),
		"rootused":  float64(rootUsed),
		"loadavg":   c.fs.loadavg(),
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.hasPv {
		dt := s.t.Sub(c.prev.t).Seconds()
		if dt > 0 {
			if dtot := s.cpuTotal - c.prev.cpuTotal; dtot > 0 && s.cpuTotal >= c.prev.cpuTotal {
				busy := float64(dtot-(s.cpuIdle-c.prev.cpuIdle)) / float64(dtot)
				if busy < 0 {
					busy = 0
				}
				v["cpu"] = busy
			}
			rate := func(a, b uint64) float64 {
				if a < b {
					return 0 // counter reset
				}
				return float64(a-b) / dt
			}
			v["netin"] = rate(s.netIn, c.prev.netIn)
			v["netout"] = rate(s.netOut, c.prev.netOut)
			v["diskread"] = rate(s.diskRead, c.prev.diskRead)
			v["diskwrite"] = rate(s.diskWrite, c.prev.diskWrite)
		}
	}
	c.prev, c.hasPv = s, true
	if _, ok := v["cpu"]; ok {
		c.rrd.Add(now, v)
	}
	c.last = v
	return v
}

// Last returns the most recent sample (nil before the first).
func (c *Collector) Last() map[string]float64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.last
}

// Run samples until ctx is done; save is called every saveEvery.
func (c *Collector) Run(ctx context.Context, save func(), saveEvery time.Duration) {
	c.tick(time.Now())
	t := time.NewTicker(SampleInterval)
	defer t.Stop()
	lastSave := time.Now()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			c.tick(now)
			if save != nil && now.Sub(lastSave) >= saveEvery {
				save()
				lastSave = now
			}
		}
	}
}

func (c *Collector) tick(now time.Time) {
	c.Sample(now)
	if c.OnSample != nil {
		c.OnSample(now)
	}
}
