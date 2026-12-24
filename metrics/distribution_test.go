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
	"math"
	"math/rand"
	"runtime"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestReservoirEvictsLowestWeight checks that popMin removes the root and
// that the root is always the lowest weight.
func TestReservoirEvictsLowestWeight(t *testing.T) {
	var sample prioritySample
	for i := range 64 {
		sample.push(observation{rand.Float64(), int64(i)})
	}
	last := -1.0
	for len(sample) > 0 {
		lowest := sample[0].weight
		for _, o := range sample {
			require.GreaterOrEqual(t, o.weight, lowest)
		}
		require.GreaterOrEqual(t, lowest, last)
		last = lowest
		sample.popMin()
	}
}

// TestReservoirEvictionOnEqualWeights pins the right-child choice. After a
// long idle period weights rescale to zero and become equal.
func TestReservoirEvictionOnEqualWeights(t *testing.T) {
	sample := prioritySample{{0, 10}, {0, 20}, {0, 30}, {1, 40}}
	sample.popMin()
	require.Equal(t, prioritySample{{0, 30}, {0, 20}, {1, 40}}, sample)
	sample.push(observation{2, 50})
	sample.popMin()
	require.Equal(t, prioritySample{{0, 20}, {2, 50}, {1, 40}}, sample)
}

// TestReservoirFavoursRecent drives the reservoir far past its size with
// explicit timestamps. The random weights cannot be seeded, so the test
// checks properties: the reservoir is full, it only holds recent values, the
// heap order holds, and the hourly rescale keeps the weights usable.
func TestReservoirFavoursRecent(t *testing.T) {
	const reservoir, updates = 100, 5000
	h := NewExpDecaySample(reservoir, 0.015)
	start := h.epoch
	for i := 1; i <= updates; i++ {
		// 10 seconds apart: 5000 updates span about 14 rescale periods.
		h.update(start.Add(time.Duration(i)*10*time.Second), int64(i))
	}
	d := h.Snapshot()
	assert.EqualValues(t, updates, d.Count())
	assert.Len(t, d.values, reservoir)
	assert.True(t, h.epoch.After(start), "the landmark must have been moved by a rescale")

	// Each step multiplies the weight by e^0.15, so a value 1000 steps old
	// survives only with probability around e^-150.
	assert.Greater(t, d.Min(), int64(updates-1000))
	assert.LessOrEqual(t, d.Max(), int64(updates))
	assert.Greater(t, d.Mean(), float64(updates-300))

	for i := 1; i < len(h.sample); i++ {
		weight := h.sample[i].weight
		assert.False(t, weight < h.sample[(i-1)/2].weight, "min-heap order broken at %d", i)
		assert.False(t, math.IsInf(weight, 0) || math.IsNaN(weight) || weight == 0)
		assert.Equal(t, h.sample[i].value, d.values[i], "a snapshot keeps the reservoir order")
	}

	h.Update(1)
	assert.EqualValues(t, updates, d.Count(), "a snapshot must not follow the reservoir")
}

// TestReservoirRescalesAfterAnHour checks when the landmark moves.
func TestReservoirRescalesAfterAnHour(t *testing.T) {
	h := NewExpDecaySample(4, 0.015)
	start := h.epoch
	h.update(start.Add(30*time.Minute), 1)
	require.Equal(t, start, h.epoch)
	at := start.Add(time.Hour + time.Microsecond)
	h.update(at, 2)
	require.Equal(t, at, h.epoch, "the landmark moves to the sample that crossed the threshold")
	require.Len(t, h.sample, 2)
	for _, o := range h.sample {
		require.False(t, o.weight == 0 || math.IsInf(o.weight, 0) || math.IsNaN(o.weight), "weight %v right after the rescale", o.weight)
	}
	h.update(at.Add(time.Hour), 3)
	require.Equal(t, at, h.epoch, "exactly one hour is not past the threshold")
	require.EqualValues(t, 3, h.Snapshot().Count())
}

// TestReservoirTimestampPrecedesLock delays a writer on the reservoir lock and
// checks that the hourly rescale is decided by the time the writer arrived,
// not by the time it obtained the lock.
func TestReservoirTimestampPrecedesLock(t *testing.T) {
	h := NewExpDecaySample(4, 0.015)
	epoch := h.epoch
	var elapsed atomic.Int64
	read := make(chan struct{})
	h.now = func() time.Time {
		defer close(read)
		return epoch.Add(time.Duration(elapsed.Load()))
	}

	elapsed.Store(int64(30 * time.Minute))
	h.mu.Lock()
	done := make(chan struct{})
	go func() {
		h.Update(1)
		close(done)
	}()
	select {
	case <-read:
	case <-time.After(5 * time.Second):
		h.mu.Unlock()
		t.Fatal("Update did not read the clock before waiting for the lock")
	}
	elapsed.Store(int64(2 * time.Hour)) // the lock is granted long after the arrival
	h.mu.Unlock()
	<-done

	h.mu.Lock()
	defer h.mu.Unlock()
	require.Equal(t, epoch, h.epoch, "a writer that arrived within the hour must not rescale")
	require.Len(t, h.sample, 1)
}

func TestReservoirSizes(t *testing.T) {
	for _, tc := range []struct{ reservoir, updates, want int }{
		{100, 10, 10},
		{1000, 100, 100},
		{100, 1000, 100},
	} {
		h := NewExpDecaySample(tc.reservoir, 0.99)
		for i := range tc.updates {
			h.Update(int64(i))
		}
		d := h.Snapshot()
		assert.EqualValues(t, tc.updates, d.Count())
		assert.Len(t, d.values, tc.want)
		for _, v := range d.values {
			assert.True(t, v >= 0 && v < int64(tc.updates), "value %d out of range", v)
		}
	}
}

// The size cases of TestReservoirSizes are those of sample_test.go in
// github.com/rcrowley/go-metrics (cac0b30c2563), Copyright 2012 Richard
// Crowley. See LICENSE.go-metrics in this directory.

// TestPercentiles pins the interpolation: position p*(n+1), clipped to the
// smallest and largest value.
func TestPercentiles(t *testing.T) {
	assert.Equal(t, []float64{0, 0}, Distribution{}.Percentiles([]float64{0.5, 0.99}), "empty")
	one := Distribution{count: 1, values: []int64{7}}
	assert.Equal(t, []float64{7, 7, 7}, one.Percentiles([]float64{0, 0.5, 1}))

	d := Distribution{count: 5, values: []int64{5, 1, 4, 2, 3}}
	// 0.5 -> position 3 (third value); 0.75 -> 4.5 (between 4 and 5); 0.99 -> past the end.
	assert.Equal(t, []float64{1, 3, 4.5, 5}, d.Percentiles([]float64{0.1, 0.5, 0.75, 0.99}))
	assert.Equal(t, 4.5, d.Percentile(0.75))
	assert.Equal(t, []int64{5, 1, 4, 2, 3}, d.values, "reading percentiles must not reorder the snapshot")
}

func TestDistributionStatistics(t *testing.T) {
	empty := NewExpDecaySample(4, 0.015).Snapshot()
	assert.Zero(t, empty.Count())
	assert.Zero(t, empty.Min())
	assert.Zero(t, empty.Max())
	assert.Zero(t, empty.Mean())
	assert.Zero(t, empty.StdDev())
	assert.Empty(t, empty.Sorted().values)

	h := NewExpDecaySample(1028, 0.015)
	for i := int64(1); i <= 1000; i++ {
		h.Update(i)
	}
	// 1000 updates fit in the reservoir, so the statistics are exact.
	d := h.Snapshot()
	assert.EqualValues(t, 1000, d.Count())
	assert.EqualValues(t, 1, d.Min())
	assert.EqualValues(t, 1000, d.Max())
	assert.Equal(t, 500.5, d.Mean())
	assert.InEpsilon(t, 288.6749902572095, d.StdDev(), 1e-12)
	assert.Equal(t, []float64{500.5, 750.75, 990.99}, d.Percentiles([]float64{0.5, 0.75, 0.99}))
}

// TestStdDevFollowsValueOrder pins the summation order of the deviation. On
// CPUs that fuse multiply-add, the reservoir order and the ascending order
// give different last digits for these eight values; go-metrics produced the
// first through its live accessors and the second through a snapshot whose
// percentiles had been read.
func TestStdDevFollowsValueOrder(t *testing.T) {
	// reference adds the squared deviations in the given order.
	reference := func(values []int64) float64 {
		var total int64
		for _, v := range values {
			total += v
		}
		mean := float64(total) / float64(len(values))
		var sum float64
		for _, v := range values {
			d := float64(v) - mean
			sum += d * d
		}
		return math.Sqrt(sum / float64(len(values)))
	}
	reservoir := []int64{
		2767587291155, 5522547624110, 7311711907162, 2986101437734,
		5153390899619, 6995189708707, 906981738401, 8280779633032,
	}
	ascending := slices.Sorted(slices.Values(reservoir))

	d := Distribution{count: 8, values: slices.Clone(reservoir)}
	sorted := d.Sorted()
	require.Equal(t, reference(reservoir), d.StdDev())
	require.Equal(t, reference(ascending), sorted.StdDev())
	require.Equal(t, ascending, sorted.values)
	require.Equal(t, reservoir, d.values, "Sorted must not reorder the snapshot it was taken from")
	require.Equal(t, sorted.StdDev(), TimerSnapshot{Distribution: d}.Sorted().StdDev())

	if runtime.GOARCH == "arm64" {
		// Measured with go-metrics cac0b30c2563 on arm64.
		require.Equal(t, 2.402509875604901e+12, d.StdDev())
		require.Equal(t, 2.4025098756049014e+12, sorted.StdDev())
	}
}

// TestHistogramReading pins what the Prometheus series of a histogram holds:
// nothing while it is empty, then the last entry of the reservoir in heap order.
func TestHistogramReading(t *testing.T) {
	h := NewExpDecaySample(1028, 0.015)
	assert.Empty(t, h.appendReadings(nil, "h", false))

	h.Update(42)
	assert.Equal(t, []Reading{{"h", 42, "h"}}, h.appendReadings(nil, "h", false))

	for i := int64(100); i < 3000; i++ {
		h.Update(i)
		last := h.sample[len(h.sample)-1].value
		require.Equal(t, []Reading{{"h", float64(last), "h"}}, h.appendReadings(nil, "h", true))
	}
}

func TestTimer(t *testing.T) {
	tm := NewRegisteredTimer("t", NewRegistry())
	assert.Zero(t, tm.Snapshot().Count())
	// An empty timer still reads as seven zeros.
	readings := tm.appendReadings(nil, "t", false)
	require.Len(t, readings, 7)
	for i, suffix := range []string{"", "_0_5", "_0_75", "_0_95", "_0_99", "_0_999", "_0_9999"} {
		assert.Equal(t, Reading{"t" + suffix, 0, "t"}, readings[i], "every reading names its instrument")
	}

	for i := 1; i <= 100; i++ {
		tm.Update(time.Duration(i) * time.Millisecond)
	}
	s := tm.Snapshot()
	assert.EqualValues(t, 100, s.Count())
	assert.EqualValues(t, 100, s.Rates.Count(), "the timer's meter counts events")
	assert.EqualValues(t, time.Millisecond, s.Min())
	assert.EqualValues(t, 100*time.Millisecond, s.Max())
	assert.Equal(t, 50.5e6, s.Mean())
	assert.Equal(t, 50.5e6, s.Percentile(0.5))
	assert.Greater(t, s.RateMean(), 0.0)

	tm.Update(time.Hour)
	assert.EqualValues(t, 100, s.Count(), "a snapshot must not follow the timer")
	assert.EqualValues(t, 101, tm.Snapshot().Count())
}
