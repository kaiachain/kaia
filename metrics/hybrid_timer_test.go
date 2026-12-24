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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestHybridTimer checks the two metrics behind a hybrid timer: a meter that
// accumulates the durations, and a gauge that holds the largest duration
// until a periodic snapshot reads and zeroes it.
func TestHybridTimer(t *testing.T) {
	r := NewRegistry()
	name := "hybrid_" + rand.Text()
	ht := NewRegisteredHybridTimer(name, r)
	ht.Update(3 * time.Millisecond)
	ht.Update(7 * time.Millisecond)
	ht.Update(5 * time.Millisecond)

	meter, gauge := GetOrRegisterMeter(name, r), GetOrRegisterGauge(name+"/maxgauge", r)
	assert.EqualValues(t, 15*time.Millisecond, meter.Count())
	assert.EqualValues(t, 7*time.Millisecond, gauge.Value())

	maximum := func(readings []Reading) float64 {
		for _, reading := range readings {
			if reading.Name == name+"/maxgauge" {
				return reading.Value
			}
		}
		t.Fatal("max gauge missing from the snapshot")
		return 0
	}
	assert.Equal(t, 7e6, maximum(r.Snapshot()), "a one-off snapshot leaves the maximum")
	assert.Equal(t, 7e6, maximum(r.EndInterval()))
	assert.Zero(t, maximum(r.EndInterval()), "an idle interval reads zero")
	assert.EqualValues(t, 15*time.Millisecond, meter.Count(), "the meter is not reset")
}

// TestHybridTimerRegisteredDuringAnIntervalEnd covers a hybrid timer that is
// registered and first updated while a periodic read is in progress: its
// first maximum is published once, by that read or by the next one.
func TestHybridTimerRegisteredDuringAnIntervalEnd(t *testing.T) {
	r := NewRegistry()
	name := "hybrid_" + rand.Text()
	maximum := func(readings []Reading) (float64, bool) {
		for _, reading := range readings {
			if reading.Name == name+"/maxgauge" {
				return reading.Value, true
			}
		}
		return 0, false
	}

	// While the read copies the registry it holds the ownership of the
	// maxima, so no hybrid timer can become an owner between the two copies.
	r.mu.Lock()
	first := make(chan []Reading)
	go func() { first <- r.EndInterval() }()
	held := func() bool {
		if maxGauges.TryLock() {
			maxGauges.Unlock()
			return false
		}
		return true
	}
	require.Eventually(t, held, 5*time.Second, time.Millisecond, "the read must keep the ownership of the maxima while it waits for the registry")
	registered := make(chan HybridTimer)
	go func() {
		ht := NewRegisteredHybridTimer(name, r)
		ht.Update(73 * time.Millisecond)
		registered <- ht
	}()
	r.mu.Unlock()

	<-registered
	readings := <-first
	value, published := maximum(readings)
	total := value
	// The timer was registered either before the copy, with its gauge still
	// zero, or after it. Its maximum of 73 ms was written after the copy.
	if published {
		assert.Contains(t, []float64{0, 73e6}, value)
	}
	for range 2 {
		value, published = maximum(r.EndInterval())
		require.True(t, published)
		total += value
	}
	assert.Equal(t, 73e6, total, "the first maximum is published exactly once")
}

// TestFirstHybridGaugeForANameOwnsTheInterval covers hybrid timers that share
// a name across registries: a periodic snapshot of any registry zeroes the
// gauge registered first under each name, and never a later duplicate.
func TestFirstHybridGaugeForANameOwnsTheInterval(t *testing.T) {
	published, other := NewRegistry(), NewRegistry()
	name := "hybrid_" + rand.Text()
	owner := NewRegisteredHybridTimer(name, published).(*hybridTimer)
	duplicate := NewRegisteredHybridTimer(name, other).(*hybridTimer)
	remote := NewRegisteredHybridTimer(name+"/other", other).(*hybridTimer)
	values := func() [3]int64 { return [3]int64{owner.g.Value(), duplicate.g.Value(), remote.g.Value()} }

	owner.Update(11)
	duplicate.Update(13)
	remote.Update(17)
	other.Snapshot()
	assert.Equal(t, [3]int64{11, 13, 17}, values(), "a one-off snapshot zeroes nothing")
	other.EndInterval()
	assert.Equal(t, [3]int64{0, 13, 0}, values(), "after a periodic snapshot of the other registry")

	owner.Update(19)
	remote.Update(23)
	published.EndInterval()
	assert.Equal(t, [3]int64{0, 13, 0}, values(), "after a periodic snapshot of the owner's registry")
}
