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
	"math/rand"
	"slices"
	"sync"
	"time"
)

// Distribution is a snapshot of a reservoir. Its values stay in heap order,
// because the histogram series reports the last heap entry.
type Distribution struct {
	count  int64
	values []int64
	sorted bool
}

func (d Distribution) Count() int64 { return d.count }

func (d Distribution) Mean() float64 {
	if len(d.values) == 0 {
		return 0
	}
	var sum int64
	for _, v := range d.values {
		sum += v
	}
	return float64(sum) / float64(len(d.values))
}

func (d Distribution) Min() int64 {
	if len(d.values) == 0 {
		return 0
	}
	return slices.Min(d.values)
}

func (d Distribution) Max() int64 {
	if len(d.values) == 0 {
		return 0
	}
	return slices.Max(d.values)
}

// StdDev adds the squared deviations in the order of the values, so its last
// digit depends on that order.
func (d Distribution) StdDev() float64 {
	if len(d.values) == 0 {
		return 0
	}
	mean := d.Mean()
	var sum float64
	for _, v := range d.values {
		delta := float64(v) - mean
		sum += delta * delta
	}
	return math.Sqrt(sum / float64(len(d.values)))
}

// Sorted returns the distribution with its values in ascending order. The
// expvar handler uses it to keep the StdDev digits that go-metrics produced
// there, where percentiles sorted the snapshot before the deviation was read.
func (d Distribution) Sorted() Distribution {
	if !d.sorted {
		d.values = slices.Clone(d.values)
		slices.Sort(d.values)
		d.sorted = true
	}
	return d
}

func (d Distribution) Percentile(p float64) float64 { return d.Percentiles([]float64{p})[0] }

func (d Distribution) Percentiles(ps []float64) []float64 {
	result := make([]float64, len(ps))
	if len(d.values) == 0 {
		return result
	}
	ordered := d.Sorted().values
	for i, p := range ps {
		pos := p * float64(len(ordered)+1)
		switch {
		case pos < 1:
			result[i] = float64(ordered[0])
		case pos >= float64(len(ordered)):
			result[i] = float64(ordered[len(ordered)-1])
		default:
			lower, upper := float64(ordered[int(pos)-1]), float64(ordered[int(pos)])
			result[i] = lower + (pos-math.Floor(pos))*(upper-lower)
		}
	}
	return result
}

type observation struct {
	weight float64
	value  int64
}

type prioritySample []observation

func (h prioritySample) Less(i, j int) bool { return h[i].weight < h[j].weight }

func (h prioritySample) Swap(i, j int) { h[i], h[j] = h[j], h[i] }

func (h *prioritySample) push(point observation) {
	*h = append(*h, point)
	for child := len(*h) - 1; child > 0; {
		parent := (child - 1) / 2
		if !h.Less(child, parent) {
			break
		}
		h.Swap(child, parent)
		child = parent
	}
}

// popMin removes the lowest weight. On equal weights it descends to the right
// child, as go-metrics did: after a long idle period weights rescale to zero,
// and the choice then decides the last heap entry and which samples survive.
func (h *prioritySample) popMin() {
	items := *h
	last := len(items) - 1
	items.Swap(0, last)
	items = items[:last]
	for parent := 0; ; {
		child := 2*parent + 1
		if child >= len(items) || child < 0 {
			break
		}
		if right := child + 1; right < len(items) && !items.Less(child, right) {
			child = right
		}
		if !items.Less(child, parent) {
			break
		}
		items.Swap(child, parent)
		parent = child
	}
	*h = items
}

type Histogram struct {
	mu     sync.Mutex
	sample prioritySample
	count  int64
	epoch  time.Time
	alpha  float64
	now    clock
}

func NewExpDecaySample(size int, alpha float64) *Histogram {
	return &Histogram{sample: make(prioritySample, 0, size), epoch: time.Now(), alpha: alpha}
}

func NewRegisteredHistogram(name string, r *Registry, h *Histogram) *Histogram {
	return register(r, name, func() *Histogram { return h }, false)
}

// Update samples a value. The timestamp is taken before waiting for the lock,
// as in go-metrics, so a delayed writer keeps the weight and the rescale
// decision of the moment it arrived.
func (h *Histogram) Update(v int64) { h.update(h.now.Now(), v) }

func (h *Histogram) update(now time.Time, v int64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	age := now.Sub(h.epoch)
	h.count++
	if len(h.sample) == cap(h.sample) {
		h.sample.popMin()
	}
	h.sample.push(observation{math.Exp(h.alpha*age.Seconds()) / rand.Float64(), v})
	if age > time.Hour {
		// Rescale the weights and rebuild the heap in its current order: the
		// heap layout decides the published histogram value.
		factor := math.Exp(-h.alpha * age.Seconds())
		old := slices.Clone(h.sample)
		h.sample = h.sample[:0]
		h.epoch = h.epoch.Add(age)
		for _, point := range old {
			point.weight *= factor
			h.sample.push(point)
		}
	}
}

func (h *Histogram) Snapshot() Distribution {
	h.mu.Lock()
	defer h.mu.Unlock()
	d := Distribution{count: h.count, values: make([]int64, len(h.sample))}
	for i, o := range h.sample {
		d.values[i] = o.value
	}
	return d
}

type Timer struct {
	mu        sync.Mutex
	durations *Histogram
	events    *Meter
}

type TimerSnapshot struct {
	Distribution
	Rates
}

func (t TimerSnapshot) Count() int64 { return t.Distribution.Count() }

// Sorted is Distribution.Sorted for a timer snapshot.
func (t TimerSnapshot) Sorted() TimerSnapshot {
	t.Distribution = t.Distribution.Sorted()
	return t
}

func NewRegisteredTimer(name string, r *Registry) *Timer {
	return register(r, name, func() *Timer {
		return &Timer{durations: NewExpDecaySample(1028, 0.015), events: newMeter()}
	}, false)
}

func (t *Timer) Update(d time.Duration) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.durations.Update(int64(d))
	t.events.Mark(1)
}

func (t *Timer) Snapshot() TimerSnapshot {
	t.mu.Lock()
	defer t.mu.Unlock()
	return TimerSnapshot{t.durations.Snapshot(), t.events.Snapshot()}
}
