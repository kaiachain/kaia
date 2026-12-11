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

package exp

import (
	"crypto/rand"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kaiachain/kaia/metrics"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// get serves one /debug/metrics request and returns the decoded variables.
func get(t *testing.T, r *metrics.Registry) map[string]any {
	rec := httptest.NewRecorder()
	ExpHandler(r).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/debug/metrics", nil))
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "application/json; charset=utf-8", rec.Header().Get("Content-Type"))
	var vars map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &vars))
	return vars
}

// stdDevInOrder adds the squared deviations in the given order.
func stdDevInOrder(values []int64) float64 {
	var total int64
	for _, v := range values {
		total += v
	}
	m := float64(total) / float64(len(values))
	var sum float64
	for _, v := range values {
		d := float64(v) - m
		sum += d * d
	}
	return math.Sqrt(sum / float64(len(values)))
}

// TestStdDevIsSummedInSortedOrder checks the last digit of std-dev. This
// handler has always read the deviation from a snapshot that its percentiles
// had sorted, so the squared deviations are added in ascending order whatever
// the order of the reservoir.
func TestStdDevIsSummedInSortedOrder(t *testing.T) {
	values := []int64{
		2767587291155, 5522547624110, 7311711907162, 2986101437734,
		5153390899619, 6995189708707, 906981738401, 8280779633032,
	}
	want := stdDevInOrder(slices.Sorted(slices.Values(values)))

	r := metrics.NewRegistry()
	prefix := "exptest_" + rand.Text()
	// The reservoir order is random: repeat to meet orders that sum differently.
	keys := make([]string, 0, 2*64)
	for i := range 64 {
		name := prefix + "/" + string(rune('A'+i/26)) + string(rune('a'+i%26))
		histogram := metrics.NewRegisteredHistogram(name+"/histogram", r, metrics.NewExpDecaySample(1028, 0.015))
		timer := metrics.NewRegisteredTimer(name+"/timer", r)
		for _, v := range values {
			histogram.Update(v)
			timer.Update(time.Duration(v))
		}
		keys = append(keys, name+"/histogram.std-dev", name+"/timer.std-dev")
	}
	vars := get(t, r)
	for _, key := range keys {
		require.Equal(t, want, vars[key], key)
	}
}

// TestExpHandler checks the expvar keys and values published for every
// metric type by the /debug/metrics handler.
func TestExpHandler(t *testing.T) {
	r := metrics.NewRegistry()
	// expvar variables are process-wide and cannot be removed.
	p := "exptest_" + rand.Text()
	metrics.NewRegisteredCounter(p+"/counter", r).Inc(3)
	metrics.NewRegisteredGauge(p+"/gauge", r).Update(-4)
	metrics.NewRegisteredGaugeFloat64(p+"/gaugefloat", r).Update(0.5)
	meter := metrics.NewRegisteredMeter(p+"/meter", r)
	meter.Mark(10)
	timer := metrics.NewRegisteredTimer(p+"/timer", r)
	histogram := metrics.NewRegisteredHistogram(p+"/histogram", r, metrics.NewExpDecaySample(1028, 0.015))
	for i := 1; i <= 3; i++ {
		timer.Update(time.Duration(i) * time.Second)
		histogram.Update(int64(i * 10))
	}

	// The process-wide meter tick may fall anywhere in this test, so rates
	// are compared with the meters read on both sides of the request.
	meterBefore, timerBefore := meter.Snapshot(), timer.Snapshot()
	all := get(t, r)
	meterAfter, timerAfter := meter.Snapshot(), timer.Snapshot()

	vars := map[string]any{}
	for key, v := range all {
		if strings.HasPrefix(key, p) {
			vars[strings.TrimPrefix(key, p+"/")] = v
		}
	}

	want := map[string]float64{
		"counter":    3,
		"gauge":      -4,
		"gaugefloat": 0.5,

		"meter.count": 10,

		"histogram.count":          3,
		"histogram.min":            10,
		"histogram.max":            30,
		"histogram.mean":           20,
		"histogram.50-percentile":  20,
		"histogram.75-percentile":  30,
		"histogram.95-percentile":  30,
		"histogram.99-percentile":  30,
		"histogram.999-percentile": 30,

		"timer.count":          3,
		"timer.min":            1e9,
		"timer.max":            3e9,
		"timer.mean":           2e9,
		"timer.50-percentile":  2e9,
		"timer.75-percentile":  3e9,
		"timer.95-percentile":  3e9,
		"timer.99-percentile":  3e9,
		"timer.999-percentile": 3e9,
	}
	for key, v := range want {
		require.Contains(t, vars, key)
		assert.Equal(t, v, vars[key], key)
	}
	rates := map[string][]float64{
		"meter.one-minute":     {meterBefore.Rate1(), meterAfter.Rate1()},
		"meter.five-minute":    {meterBefore.Rate5(), meterAfter.Rate5()},
		"meter.fifteen-minute": {meterBefore.Rate15(), meterAfter.Rate15()},
		"timer.one-minute":     {timerBefore.Rate1(), timerAfter.Rate1()},
		"timer.five-minute":    {timerBefore.Rate5(), timerAfter.Rate5()},
		"timer.fifteen-minute": {timerBefore.Rate15(), timerAfter.Rate15()},
	}
	for key, allowed := range rates {
		require.Contains(t, vars, key)
		assert.Contains(t, allowed, vars[key], key)
	}
	// Time dependent values: only presence and sign are checked.
	positive := []string{"meter.mean", "timer.mean-rate", "histogram.std-dev", "timer.std-dev"}
	for _, key := range positive {
		require.Contains(t, vars, key)
		assert.Greater(t, vars[key], 0.0, key)
	}
	assert.InEpsilon(t, 8.16496580927726, vars["histogram.std-dev"], 1e-12)
	assert.InEpsilon(t, 816496580.927726, vars["timer.std-dev"], 1e-12)
	assert.Len(t, vars, len(want)+len(rates)+len(positive), "no key beyond the documented set")
}
