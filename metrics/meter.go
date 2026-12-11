// Copyright 2026 The Kaia Authors
// This file is part of the Kaia library.
//
// The Kaia library is free software: you can redistribute it and/or modify
// it under the terms of the GNU Lesser General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// The Kaia library is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU Lesser General Public License for more details.
//
// You should have received a copy of the GNU Lesser General Public License
// along with the Kaia library. If not, see <http://www.gnu.org/licenses/>.
//
// This file is derived from github.com/rcrowley/go-metrics (cac0b30c2563),
// Copyright 2012 Richard Crowley. All rights reserved.
// See LICENSE.go-metrics in this directory for the original copyright and license.

package metrics

import (
	"math"
	"sync"
	"time"
)

const rateInterval = 5 * time.Second

var rateAlpha = [...]float64{1 - math.Exp(-5.0/60), 1 - math.Exp(-5.0/300), 1 - math.Exp(-5.0/900)}

// meterClock ticks every meter attached to it, idle or not. The tick source is
// a field so that tests can drive it.
type meterClock struct {
	mu      sync.Mutex
	ticks   <-chan time.Time
	started bool
	meters  []*Meter
}

// add attaches a meter and starts the ticking goroutine on first use.
func (c *meterClock) add(m *Meter) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.meters = append(c.meters, m)
	if !c.started {
		c.started = true
		go c.run()
	}
}

func (c *meterClock) run() {
	for range c.ticks {
		c.tick()
	}
}

func (c *meterClock) tick() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, meter := range c.meters {
		meter.tick()
	}
}

// The ticker is created at package initialisation, as in go-metrics, so rate
// windows are aligned to process start and not to the creation of the first meter.
var (
	rateTicker = time.NewTicker(rateInterval)
	rateClock  = &meterClock{ticks: rateTicker.C}
)

type Rates struct {
	total int64
	ewma  [3]float64
	mean  float64
}

func (r Rates) Count() int64 { return r.total }

func (r Rates) Rate1() float64 { return r.ewma[0] * float64(time.Second) }

func (r Rates) Rate5() float64 { return r.ewma[1] * float64(time.Second) }

func (r Rates) Rate15() float64 { return r.ewma[2] * float64(time.Second) }

func (r Rates) RateMean() float64 { return r.mean }

type Meter struct {
	mu          sync.RWMutex
	rates       Rates
	pending     int64
	initialized bool
	start       time.Time
	now         clock
}

// clock is time.Now unless a test sets it.
type clock func() time.Time

func (c clock) Now() time.Time {
	if c == nil {
		return time.Now()
	}
	return c()
}

// Since is time.Since, which reads only the monotonic clock: Mark is a hot path.
func (c clock) Since(t time.Time) time.Duration {
	if c == nil {
		return time.Since(t)
	}
	return c().Sub(t)
}

func newMeter() *Meter { return newMeterOn(rateClock) }

func newMeterOn(clock *meterClock) *Meter {
	m := &Meter{start: time.Now()}
	clock.add(m)
	return m
}

func NewRegisteredMeter(name string, r *Registry) *Meter {
	return register(r, name, newMeter, false)
}

func GetOrRegisterMeter(name string, r *Registry) *Meter {
	return register(r, name, newMeter, true)
}

func (m *Meter) Mark(n int64) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pending += n
	m.rates.total += n
	m.updateMean()
}

// updateMean reads the clock under the lock, so the count is divided by the
// time elapsed when the mean is stored, also when the caller had to wait.
func (m *Meter) updateMean() {
	m.rates.mean = float64(m.rates.total) / m.now.Since(m.start).Seconds()
}

func (m *Meter) tick() {
	m.mu.Lock()
	defer m.mu.Unlock()
	instant := float64(m.pending) / float64(rateInterval)
	m.pending = 0
	for i, a := range rateAlpha {
		if m.initialized {
			m.rates.ewma[i] += a * (instant - m.rates.ewma[i])
		} else {
			m.rates.ewma[i] = instant
		}
	}
	m.initialized = true
	m.updateMean()
}

func (m *Meter) Snapshot() Rates {
	if m == nil {
		return Rates{}
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.rates
}

func (m *Meter) Count() int64 { return m.Snapshot().Count() }

func (m *Meter) Rate1() float64 { return m.Snapshot().Rate1() }
