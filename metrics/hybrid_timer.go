// Modifications Copyright 2024 The Kaia Authors
// Copyright 2021 The klaytn Authors
// This file is part of the klaytn library.
//
// The klaytn library is free software: you can redistribute it and/or modify
// it under the terms of the GNU Lesser General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// The klaytn library is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU Lesser General Public License for more details.
//
// You should have received a copy of the GNU Lesser General Public License
// along with the klaytn library. If not, see <http://www.gnu.org/licenses/>.
// Modified and improved for the Kaia development.

package metrics

import (
	"sync"
	"time"
)

const gaugeSuffix = "/maxgauge"

// maxGauges holds, for each name, the first hybrid gauge registered under it
// in any registry. These are the gauges a periodic publication zeroes.
var maxGauges = struct {
	sync.Mutex
	byName map[string]*Gauge
}{byName: make(map[string]*Gauge)}

// HybridTimer holds both *Meter and *Gauge to track
// meter-wise value and temporal maximum value during the certain period.
type HybridTimer interface {
	Update(d time.Duration)
}

type hybridTimer struct {
	m *Meter
	g *Gauge
}

// NewRegisteredHybridTimer constructs and registers a new HybridTimer.
// `name` is used by meter and `name`+"/maxgauge" is used by gauge.
func NewRegisteredHybridTimer(name string, r *Registry) HybridTimer {
	meter := NewRegisteredMeter(name, r)
	gaugeName := name + gaugeSuffix

	g := NewRegisteredGauge(gaugeName, r)
	maxGauges.Lock()
	if _, exists := maxGauges.byName[gaugeName]; !exists {
		maxGauges.byName[gaugeName] = g
	}
	maxGauges.Unlock()
	return &hybridTimer{m: meter, g: g}
}

// Update updates the value of meter and gauge.
// The gauge is raised only if d is greater than its current value.
func (mg *hybridTimer) Update(d time.Duration) {
	for old := mg.g.Value(); old < int64(d); old = mg.g.Value() {
		if mg.g.value.CompareAndSwap(old, int64(d)) {
			break
		}
	}
	mg.m.Mark(int64(d))
}
