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
	"maps"
	"math"
	"sync"
	"sync/atomic"
)

var DefaultRegistry = NewRegistry()

// Registry indexes node instruments by their original names for Prometheus,
// the expvar handler and the debug RPC.
type Registry struct {
	mu          sync.RWMutex
	instruments map[string]instrument
}

func NewRegistry() *Registry { return &Registry{instruments: make(map[string]instrument)} }

func (r *Registry) Each(visit func(string, any)) {
	r.mu.RLock()
	entries := maps.Clone(r.instruments)
	r.mu.RUnlock()
	for name, instrument := range entries {
		visit(name, instrument)
	}
}

func register[T instrument](r *Registry, name string, create func() T, reuse bool) T {
	if r == nil {
		r = DefaultRegistry
	}
	// Looking up an existing metric happens on request paths: take the shared lock only.
	r.mu.RLock()
	existing, ok := r.instruments[name]
	r.mu.RUnlock()
	if !ok {
		r.mu.Lock()
		if existing, ok = r.instruments[name]; !ok {
			instrument := create()
			r.instruments[name] = instrument
			r.mu.Unlock()
			return instrument
		}
		r.mu.Unlock()
	}
	if reuse {
		return existing.(T)
	}
	// NewRegistered* on a taken name returns an unregistered instrument, as
	// go-metrics did. Databases opened under one name rely on this.
	return create()
}

type Counter struct {
	value atomic.Int64
}

func NewRegisteredCounter(name string, r *Registry) *Counter {
	return register(r, name, func() *Counter { return new(Counter) }, false)
}

func (c *Counter) Inc(n int64) { c.value.Add(n) }

func (c *Counter) Dec(n int64) { c.value.Add(-n) }

func (c *Counter) Count() int64 { return c.value.Load() }

func (c *Counter) Clear() { c.value.Store(0) }

type Gauge struct {
	value atomic.Int64
}

func NewRegisteredGauge(name string, r *Registry) *Gauge {
	return register(r, name, func() *Gauge { return new(Gauge) }, false)
}

func GetOrRegisterGauge(name string, r *Registry) *Gauge {
	return register(r, name, func() *Gauge { return new(Gauge) }, true)
}

func (g *Gauge) Update(n int64) {
	if g != nil {
		g.value.Store(n)
	}
}

func (g *Gauge) Value() int64 {
	if g == nil {
		return 0
	}
	return g.value.Load()
}

// GaugeFloat64 stores the bits of a float64.
type GaugeFloat64 struct {
	bits atomic.Uint64
}

func NewRegisteredGaugeFloat64(name string, r *Registry) *GaugeFloat64 {
	return register(r, name, func() *GaugeFloat64 { return new(GaugeFloat64) }, false)
}

func (g *GaugeFloat64) Update(v float64) { g.bits.Store(math.Float64bits(v)) }

func (g *GaugeFloat64) Value() float64 { return math.Float64frombits(g.bits.Load()) }
