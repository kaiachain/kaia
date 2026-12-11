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

package metrics

import "strings"

var nameReplacer = strings.NewReplacer(" ", "_", ".", "_", "-", "_", "=", "_", "/", "_")

// FlattenName translates a node metric name to its Prometheus series component.
func FlattenName(name string) string { return nameReplacer.Replace(name) }

// Reading is one gauge value of an instrument. Name is the registry name of
// the instrument, followed by a suffix for the percentiles of a timer.
type Reading struct {
	Name       string
	Value      float64
	Instrument string // registry name of the instrument that produced the reading
}

type instrument interface {
	appendReadings([]Reading, string, bool) []Reading
}

func (c *Counter) appendReadings(dst []Reading, name string, _ bool) []Reading {
	return append(dst, Reading{name, float64(c.Count()), name})
}

func (g *Gauge) appendReadings(dst []Reading, name string, endInterval bool) []Reading {
	if endInterval {
		// Read and zero in one step, so a concurrent maximum belongs to exactly one interval.
		return append(dst, Reading{name, float64(g.value.Swap(0)), name})
	}
	return append(dst, Reading{name, float64(g.Value()), name})
}

func (g *GaugeFloat64) appendReadings(dst []Reading, name string, _ bool) []Reading {
	return append(dst, Reading{name, g.Value(), name})
}

func (m *Meter) appendReadings(dst []Reading, name string, _ bool) []Reading {
	return append(dst, Reading{name, m.Rate1(), name})
}

func (h *Histogram) appendReadings(dst []Reading, name string, _ bool) []Reading {
	h.mu.Lock()
	defer h.mu.Unlock()
	if n := len(h.sample); n > 0 {
		return append(dst, Reading{name, float64(h.sample[n-1].value), name})
	}
	return dst
}

var (
	percentiles      = []float64{.5, .75, .95, .99, .999, .9999}
	percentileSuffix = [...]string{"_0_5", "_0_75", "_0_95", "_0_99", "_0_999", "_0_9999"}
)

func (t *Timer) appendReadings(dst []Reading, name string, _ bool) []Reading {
	d := t.durations.Snapshot()
	dst = append(dst, Reading{name, d.Mean(), name})
	for i, v := range d.Percentiles(percentiles) {
		dst = append(dst, Reading{name + percentileSuffix[i], v, name})
	}
	return dst
}

type entry struct {
	name        string
	instrument  instrument
	endInterval bool
}

// Snapshot returns the current readings and changes nothing.
func (r *Registry) Snapshot() []Reading { return r.read(false) }

// EndInterval returns the current readings and starts the next interval of
// the hybrid timer maxima. It zeroes, process-wide, the gauge registered first
// under each hybrid timer name: those of this registry as they are read, and
// those of other registries without publishing them.
func (r *Registry) EndInterval() []Reading { return r.read(true) }

// read holds the locks only to copy the membership: reading the values sorts
// every timer reservoir and must not delay lookups and registrations.
func (r *Registry) read(endInterval bool) []Reading {
	// Ownership of the maxima and membership are copied in one critical
	// section. A hybrid timer registered meanwhile is then either complete in
	// both or still unused, so its first maximum is published exactly once.
	var elsewhere []*Gauge
	if endInterval {
		maxGauges.Lock()
	}
	r.mu.RLock()
	entries := make([]entry, 0, len(r.instruments))
	for name, in := range r.instruments {
		owned := false
		if endInterval {
			if owner := maxGauges.byName[name]; owner != nil {
				owned = in == instrument(owner)
			}
		}
		entries = append(entries, entry{name, in, owned})
	}
	if endInterval {
		for name, gauge := range maxGauges.byName {
			if r.instruments[name] != instrument(gauge) {
				elsewhere = append(elsewhere, gauge)
			}
		}
	}
	r.mu.RUnlock()
	if endInterval {
		maxGauges.Unlock()
	}

	out := make([]Reading, 0, len(entries))
	for _, e := range entries {
		out = e.instrument.appendReadings(out, e.name, e.endInterval)
	}
	// Maxima owned by other registries or by unregistered duplicates are not
	// published here but share the interval.
	for _, gauge := range elsewhere {
		gauge.Update(0)
	}
	return out
}
