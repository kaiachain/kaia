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

import (
	"fmt"
	"sync"
	"testing"
	"time"
)

func BenchmarkCounterInc(b *testing.B) {
	c := NewRegisteredCounter("c", NewRegistry())
	for b.Loop() {
		c.Inc(1)
	}
}

func BenchmarkMeterMark(b *testing.B) {
	m := NewRegisteredMeter("m", NewRegistry())
	for b.Loop() {
		m.Mark(1)
	}
}

func BenchmarkMeterMarkParallel(b *testing.B) {
	m := NewRegisteredMeter("m", NewRegistry())
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			m.Mark(1)
		}
	})
}

func BenchmarkTimerUpdate(b *testing.B) {
	tm := NewRegisteredTimer("t", NewRegistry())
	for b.Loop() {
		tm.Update(time.Millisecond)
	}
}

func BenchmarkTimerUpdateParallel(b *testing.B) {
	tm := NewRegisteredTimer("t", NewRegistry())
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			tm.Update(time.Millisecond)
		}
	})
}

func BenchmarkHybridTimerUpdate(b *testing.B) {
	ht := NewRegisteredHybridTimer("bench/hybrid", NewRegistry())
	for b.Loop() {
		ht.Update(time.Millisecond)
	}
}

// benchRegistry is roughly the size of a running node's registry, with
// every timer reservoir full.
func benchRegistry() *Registry {
	r := NewRegistry()
	for i := range 400 {
		NewRegisteredMeter(fmt.Sprintf("bench/meter/%d", i), r).Mark(int64(i))
	}
	for i := range 200 {
		NewRegisteredGauge(fmt.Sprintf("bench/gauge/%d", i), r).Update(int64(i))
		NewRegisteredCounter(fmt.Sprintf("bench/counter/%d", i), r).Inc(int64(i))
	}
	for i := range 20 {
		tm := NewRegisteredTimer(fmt.Sprintf("bench/timer/%d", i), r)
		for j := range 2000 {
			tm.Update(time.Duration(j))
		}
	}
	return r
}

// BenchmarkRegistryLookup is the request-path cost of GetOrRegister on a
// metric that already exists (for example in networks/p2p/tracker).
func BenchmarkRegistryLookup(b *testing.B) {
	r := benchRegistry()
	for b.Loop() {
		GetOrRegisterGauge("bench/gauge/7", r)
	}
}

// BenchmarkRegistrySnapshot is the read of one periodic publication.
func BenchmarkRegistrySnapshot(b *testing.B) {
	r := benchRegistry()
	b.ReportAllocs()
	for b.Loop() {
		r.Snapshot()
	}
}

// BenchmarkRegistryLookupDuringSnapshot measures a lookup of an existing
// metric while another goroutine takes snapshots back to back.
func BenchmarkRegistryLookupDuringSnapshot(b *testing.B) {
	r := benchRegistry()
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
				r.Snapshot()
			}
		}
	})
	for b.Loop() {
		GetOrRegisterGauge("bench/gauge/7", r)
	}
	close(stop)
	wg.Wait()
}
