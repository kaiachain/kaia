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
// The expected values of the moving-average test are the test vectors of
// github.com/rcrowley/go-metrics (cac0b30c2563), Copyright 2012 Richard
// Crowley. See LICENSE.go-metrics in this directory.

package metrics

import (
	"math"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeClock is a clock that a test moves by hand. Other goroutines may read it.
type fakeClock struct {
	start   time.Time
	elapsed atomic.Int64
}

func newFakeClock() *fakeClock { return &fakeClock{start: time.Now()} }

func (c *fakeClock) now() time.Time { return c.start.Add(time.Duration(c.elapsed.Load())) }

func (c *fakeClock) set(elapsed time.Duration) { c.elapsed.Store(int64(elapsed)) }

// meter returns a meter that reads this clock and is ticked by the test.
func (c *fakeClock) meter() *Meter { return &Meter{start: c.start, now: c.now} }

// TestMeterSignedAndIdleWindows pins exact rates: the first tick seeds the
// average with count/5s, an idle tick decays it, and marks may be negative.
func TestMeterSignedAndIdleWindows(t *testing.T) {
	clock := newFakeClock()
	m := clock.meter()
	tickAt := func(elapsed time.Duration) {
		clock.set(elapsed)
		m.tick()
	}
	clock.set(time.Second)
	m.Mark(11)
	require.Zero(t, m.Rate1(), "marks are invisible before a tick")
	tickAt(rateInterval)
	require.Equal(t, 2.1999999999999997, m.Rate1())
	first := m.Snapshot()
	tickAt(2 * rateInterval)
	require.Equal(t, 2.024097712184511, m.Rate1())
	m.Mark(-3)
	require.Equal(t, 2.024097712184511, m.Rate1(), "a mark must not move the rate before the next tick")
	tickAt(3 * rateInterval)
	snap := m.Snapshot()
	require.EqualValues(t, 8, snap.Count())
	require.Less(t, snap.Rate1(), snap.Rate5())
	require.Less(t, snap.Rate5(), snap.Rate15())
	require.Equal(t, 8./15, snap.RateMean())
	require.Equal(t, 2.1999999999999997, first.Rate1(), "a snapshot must not follow the meter")
}

// TestMeterMeanUsesTheTimeOfItsUpdate delays a tick on the meter lock. The
// tick is due at 5 s, a mark of 60 arrives at 5.5 s, and the tick runs at 6 s:
// the mean rate is 60 events over the 6 s elapsed when it is stored, not over
// the 5 s at which the tick was due. The one-minute rate is not affected.
func TestMeterMeanUsesTheTimeOfItsUpdate(t *testing.T) {
	clock := newFakeClock()
	m := clock.meter()

	clock.set(5 * time.Second)
	m.mu.Lock()
	ticked := make(chan struct{})
	go func() {
		m.tick()
		close(ticked)
	}()
	// Give the tick time to reach the lock. If it has not, the test still
	// passes: it can then only fail to detect a clock read before the lock.
	time.Sleep(50 * time.Millisecond)
	m.pending += 60 // the mark at 5.5 s; Mark itself would wait for the lock
	m.rates.total += 60
	clock.set(6 * time.Second)
	m.mu.Unlock()
	<-ticked

	s := m.Snapshot()
	require.Equal(t, 10.0, s.RateMean())
	require.InEpsilon(t, 12.0, s.Rate1(), 1e-12)
	require.EqualValues(t, 60, s.Count())
}

// TestRegisteredMeterIsPublishedWithItsRate follows a registered meter from a
// mark, through a tick of the process-wide clock, to the reading a publication
// takes. A real tick may fall in between, which decays the rate once more.
func TestRegisteredMeterIsPublishedWithItsRate(t *testing.T) {
	r := NewRegistry()
	m := NewRegisteredMeter("meter", r)
	m.Mark(300)
	rateClock.tick()

	readings := r.Snapshot()
	require.Len(t, readings, 1)
	require.Equal(t, "meter", readings[0].Name)
	require.Equal(t, "meter", readings[0].Instrument)
	seeded, decayed := 59.99999999999999, 59.99999999999999*math.Exp(-5.0/60)
	if got := readings[0].Value; got != seeded {
		require.InEpsilon(t, decayed, got, 1e-12, "the published rate is neither the seeded nor the once-decayed one")
	}
}

// TestMovingAverages checks the three rates against the go-metrics vectors:
// 3 events in the first 5 seconds, then silence. The vectors were produced
// without fused multiply-add, hence the relative tolerance.
func TestMovingAverages(t *testing.T) {
	clock := newFakeClock()
	m := clock.meter()
	ticks := 0
	tick := func() {
		ticks++
		clock.set(time.Duration(ticks) * rateInterval)
		m.tick()
	}
	m.Mark(3)
	tick()
	for minute, want := range [][3]float64{ // Rate1, Rate5, Rate15 after the first tick, then after each further minute
		{0.6, 0.6, 0.6},
		{0.22072766470286553, 0.49123845184678905, 0.5613041910189706},
		{0.08120116994196772, 0.4021920276213837, 0.5251039914257684},
		{0.029872241020718428, 0.32928698165641596, 0.4912384518467888184678905},
		{0.01098938333324054, 0.269597378470333, 0.459557003018789},
		{0.004042768199451294, 0.2207276647028654, 0.4299187863442732},
		{0.0014872513059998212, 0.18071652714732128, 0.4021920276213831},
		{0.0005471291793327122, 0.14795817836496392, 0.37625345116383313},
	} {
		if minute > 0 {
			for range 12 {
				tick()
			}
		}
		s := m.Snapshot()
		assert.InEpsilon(t, want[0], s.Rate1(), 1e-12, "Rate1 after %d minute(s)", minute)
		assert.InEpsilon(t, want[1], s.Rate5(), 1e-12, "Rate5 after %d minute(s)", minute)
		assert.InEpsilon(t, want[2], s.Rate15(), 1e-12, "Rate15 after %d minute(s)", minute)
	}
	assert.EqualValues(t, 3, m.Count())
}

// testClock returns a clock driven by the test. Closing the channel on
// cleanup ends the clock's goroutine.
func testClock(t *testing.T, buffer int) (*meterClock, chan time.Time) {
	ticks := make(chan time.Time, buffer)
	t.Cleanup(func() { close(ticks) })
	return &meterClock{ticks: ticks}, ticks
}

// TestMeterClockPhasePredatesFirstMeter covers a first meter created well
// after the tick source: it follows the phase of the existing source, so 300
// marks read 60/s after its next tick.
func TestMeterClockPhasePredatesFirstMeter(t *testing.T) {
	require.Equal(t, (<-chan time.Time)(rateTicker.C), rateClock.ticks, "the process-wide ticker exists at package initialisation")

	clock, ticks := testClock(t, 0)
	require.False(t, clock.started, "no goroutine before the first meter")

	m := newMeterOn(clock)
	m.Mark(300)
	select {
	case ticks <- time.Now():
	case <-time.After(5 * time.Second):
		t.Fatal("the meter was not attached to the clock: nobody reads its ticks")
	}
	require.Eventually(t, func() bool { return m.Rate1() != 0 }, 5*time.Second, time.Millisecond)
	require.Equal(t, 59.99999999999999, m.Rate1())
}

// TestMeterClockDeliversPendingTick covers a first meter created after a tick
// of the source has already elapsed: that tick is consumed while the meter is
// idle, so later marks are averaged in instead of seeding the rate.
func TestMeterClockDeliversPendingTick(t *testing.T) {
	clock, ticks := testClock(t, 1)
	ticks <- time.Now()
	m := newMeterOn(clock)
	initialized := func() bool {
		m.mu.RLock()
		defer m.mu.RUnlock()
		return m.initialized
	}
	require.Eventually(t, initialized, 5*time.Second, time.Millisecond)

	m.Mark(300)
	clock.tick()
	require.InEpsilon(t, 60*(1-math.Exp(-5.0/60)), m.Rate1(), 1e-12)
}
