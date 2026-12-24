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
	"crypto/rand"
	"math"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestCounter(t *testing.T) {
	c := NewRegisteredCounter("c", NewRegistry())
	c.Inc(5)
	c.Dec(2)
	assert.EqualValues(t, 3, c.Count())
	c.Dec(10)
	assert.EqualValues(t, -7, c.Count(), "a counter may go below zero")
	c.Clear()
	assert.Zero(t, c.Count())
}

// TestGaugeReadBack checks that a gauge returns the int64 it was given. The
// node uses gauges as program state (p2p tracker, transaction resend), so a
// value that does not fit a float64 mantissa must survive.
func TestGaugeReadBack(t *testing.T) {
	g := NewRegisteredGauge("g", NewRegistry())
	assert.Zero(t, g.Value())
	for _, v := range []int64{47, -3, 1<<53 + 1, math.MaxInt64, math.MinInt64, 0} {
		g.Update(v)
		assert.Equal(t, v, g.Value())
	}
	g.Update(g.Value() + 1)
	g.Update(g.Value() + 1)
	g.Update(g.Value() - 1)
	assert.EqualValues(t, 1, g.Value(), "read-modify-write as the p2p tracker does it")

	f := NewRegisteredGaugeFloat64("f", NewRegistry())
	assert.Zero(t, f.Value())
	for _, v := range []float64{47.5, -0.25, math.MaxFloat64, math.SmallestNonzeroFloat64, math.Inf(-1)} {
		f.Update(v)
		assert.Equal(t, v, f.Value())
	}
	f.Update(math.NaN())
	assert.True(t, math.IsNaN(f.Value()))
}

// TestNilReceivers covers the defaults of optional metrics: a nil gauge or
// meter accepts updates and reads as zero.
func TestNilReceivers(t *testing.T) {
	var g *Gauge
	g.Update(7)
	assert.Zero(t, g.Value())

	var m *Meter
	m.Mark(7)
	assert.Zero(t, m.Count())
	assert.Zero(t, m.Rate1())
	assert.Equal(t, Rates{}, m.Snapshot())
}

// TestDuplicateRegistration pins the rule the database metrics rely on:
// NewRegistered under a taken name returns a detached metric without
// panicking, and GetOrRegister returns the registered one.
func TestDuplicateRegistration(t *testing.T) {
	r := NewRegistry()
	c := NewRegisteredCounter("counter", r)
	c.Inc(1)
	NewRegisteredCounter("counter", r).Inc(100)
	g := NewRegisteredGauge("gauge", r)
	m := NewRegisteredMeter("meter", r)
	f := NewRegisteredGaugeFloat64("float", r)
	tm := NewRegisteredTimer("timer", r)
	h := NewRegisteredHistogram("histogram", r, NewExpDecaySample(8, 0.015))

	assert.NotSame(t, g, NewRegisteredGauge("gauge", r))
	assert.NotSame(t, m, NewRegisteredMeter("meter", r))
	assert.NotSame(t, f, NewRegisteredGaugeFloat64("float", r))
	assert.NotSame(t, tm, NewRegisteredTimer("timer", r))
	other := NewExpDecaySample(8, 0.015)
	assert.Same(t, other, NewRegisteredHistogram("histogram", r, other), "the caller keeps its own reservoir")
	assert.NotPanics(t, func() { NewRegisteredGauge("counter", r).Update(5) }, "a duplicate of another kind")

	assert.Same(t, g, GetOrRegisterGauge("gauge", r))
	assert.Same(t, m, GetOrRegisterMeter("meter", r))
	assert.Same(t, GetOrRegisterGauge("gauge2", r), GetOrRegisterGauge("gauge2", r))
	assert.Panics(t, func() { GetOrRegisterGauge("counter", r) }, "reusing a name for another kind")

	seen := map[string]any{}
	r.Each(func(name string, i any) { seen[name] = i })
	assert.Equal(t, map[string]any{
		"counter": c, "gauge": g, "gauge2": GetOrRegisterGauge("gauge2", r),
		"meter": m, "float": f, "timer": tm, "histogram": h,
	}, seen)
	assert.EqualValues(t, 1, c.Count(), "updates of a detached duplicate do not reach the registered metric")

	// A nil registry means the default registry.
	name := "metricstest_" + rand.Text()
	inDefault := GetOrRegisterGauge(name, nil)
	assert.Same(t, inDefault, GetOrRegisterGauge(name, DefaultRegistry))
}

// blockingInstrument parks a snapshot while it reads its values.
type blockingInstrument struct {
	entered chan struct{}
	release chan struct{}
}

func (b *blockingInstrument) appendReadings(dst []Reading, name string, _ bool) []Reading {
	close(b.entered)
	<-b.release
	return append(dst, Reading{name, 1, name})
}

// TestSnapshotDoesNotBlockRegistry holds a periodic snapshot in the middle of
// reading values and checks that lookups, registrations and iteration still
// complete: the registry lock covers only the copy of the membership.
func TestSnapshotDoesNotBlockRegistry(t *testing.T) {
	r := NewRegistry()
	existing := GetOrRegisterGauge("existing", r)
	slow := &blockingInstrument{make(chan struct{}), make(chan struct{})}
	r.instruments["slow"] = slow

	snapshot := make(chan []Reading)
	go func() { snapshot <- r.EndInterval() }()
	<-slow.entered

	finished := make(chan struct{})
	go func() {
		defer close(finished)
		assert.Same(t, existing, GetOrRegisterGauge("existing", r))
		NewRegisteredCounter("added during the snapshot", r).Inc(1)
		NewRegisteredHybridTimer("hybrid_"+rand.Text(), r).Update(time.Second)
		r.Each(func(string, any) {})
	}()
	select {
	case <-finished:
	case <-time.After(10 * time.Second):
		t.Fatal("registry operations waited for a snapshot that was still reading values")
	}

	close(slow.release)
	assert.Len(t, <-snapshot, 2, "the snapshot holds the membership at the time it started")
	r.mu.Lock()
	delete(r.instruments, "slow")
	r.mu.Unlock()
	assert.Len(t, r.Snapshot(), 4, "the next snapshot has what was registered meanwhile")
}

// TestConcurrency exercises updates, lookups and snapshots under the race
// detector and checks that no update is lost.
func TestConcurrency(t *testing.T) {
	const workers, loops = 8, 500
	r := NewRegistry()
	c, f := NewRegisteredCounter("c", r), NewRegisteredGaugeFloat64("f", r)
	ht := NewRegisteredHybridTimer("hybrid_"+rand.Text(), r).(*hybridTimer)

	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range loops {
				c.Inc(1)
				f.Update(float64(i))
				GetOrRegisterGauge("g", r).Update(int64(i))
				GetOrRegisterMeter("m", r).Mark(2)
				NewRegisteredCounter("c", r).Inc(1) // a detached duplicate
				ht.Update(time.Duration(i))
				r.Each(func(string, any) {})
				r.Snapshot()
			}
		}()
	}
	wg.Wait()
	assert.EqualValues(t, workers*loops, c.Count())
	assert.EqualValues(t, 2*workers*loops, GetOrRegisterMeter("m", r).Count())
	assert.EqualValues(t, loops-1, ht.g.Value(), "concurrent updates must leave the largest duration")
	assert.Len(t, r.Snapshot(), 6, "counter, float gauge, gauge, meter and the two hybrid metrics")
}

// TestIntervalEndCountsAConcurrentMaximumOnce races one hybrid timer update
// against a periodic snapshot. The maximum must appear in that snapshot or in
// the next one, and never in both or in neither.
func TestIntervalEndCountsAConcurrentMaximumOnce(t *testing.T) {
	r := NewRegistry()
	name := "hybrid_" + rand.Text()
	ht := NewRegisteredHybridTimer(name, r)
	maximum := func() float64 {
		for _, reading := range r.EndInterval() {
			if reading.Name == name+"/maxgauge" {
				return reading.Value
			}
		}
		t.Fatal("max gauge missing from the snapshot")
		return 0
	}
	for i := range 20000 {
		d := time.Duration(i + 1)
		var closing float64
		var wg sync.WaitGroup
		start := make(chan struct{})
		wg.Go(func() { <-start; ht.Update(d) })
		wg.Go(func() { <-start; closing = maximum() })
		close(start)
		wg.Wait()
		next := maximum()
		if !(closing == float64(d) && next == 0) && !(closing == 0 && next == float64(d)) {
			t.Fatalf("update %d: closing snapshot read %v and the next one %v", d, closing, next)
		}
	}
}
