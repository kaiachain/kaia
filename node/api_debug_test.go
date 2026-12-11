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

package node

import (
	"crypto/rand"
	"testing"
	"time"

	"github.com/kaiachain/kaia/metrics"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestDebugMetrics checks the shape and values of debug_metrics, in both
// modes, for every metric type registered in the default registry.
func TestDebugMetrics(t *testing.T) {
	// Metrics cannot be removed from the default registry, so every run
	// uses its own root.
	root := "debugmetricstest" + rand.Text()
	metrics.NewRegisteredCounter(root+"/counter", nil).Inc(7)
	metrics.NewRegisteredGauge(root+"/gauge", nil).Update(3)
	metrics.NewRegisteredGaugeFloat64(root+"/gaugefloat", nil).Update(0.5)
	meter := metrics.NewRegisteredMeter(root+"/sub/meter", nil)
	meter.Mark(20)
	timer := metrics.NewRegisteredTimer(root+"/sub/timer", nil)
	for i := 1; i <= 3; i++ {
		timer.Update(time.Duration(i) * time.Second)
	}
	metrics.NewRegisteredHistogram(root+"/histogram", nil, metrics.NewExpDecaySample(1028, 0.015)).Update(1)

	api := NewDebugNodeAPI(nil)

	// The process-wide meter tick may fall anywhere in this test, so rates
	// are compared with the meters read on both sides of the call.
	meterBefore, timerBefore := meter.Snapshot(), timer.Snapshot()
	raw, err := api.Metrics(true)
	meterAfter, timerAfter := meter.Snapshot(), timer.Snapshot()
	require.NoError(t, err)
	tree := raw[root].(map[string]interface{})
	assert.Equal(t, map[string]interface{}{"Overall": float64(7)}, tree["counter"])
	// Gauges and histograms have no representation in this API.
	assert.Equal(t, "Unknown metric type", tree["gauge"])
	assert.Equal(t, "Unknown metric type", tree["gaugefloat"])
	assert.Equal(t, "Unknown metric type", tree["histogram"])
	assert.Len(t, tree, 5)

	sub := tree["sub"].(map[string]interface{})
	m := sub["meter"].(map[string]interface{})
	assert.Equal(t, float64(20), m["Overall"])
	assert.Contains(t, []float64{meterBefore.Rate1(), meterAfter.Rate1()}, m["AvgRate01Min"])
	assert.Contains(t, []float64{meterBefore.Rate5(), meterAfter.Rate5()}, m["AvgRate05Min"])
	assert.Contains(t, []float64{meterBefore.Rate15(), meterAfter.Rate15()}, m["AvgRate15Min"])
	assert.Greater(t, m["MeanRate"], 0.0)
	assert.Len(t, m, 5)

	tm := sub["timer"].(map[string]interface{})
	assert.Equal(t, float64(3), tm["Overall"])
	assert.Equal(t, 2e9, tm["Mean"])
	assert.InEpsilon(t, 816496580.927726, tm["StdDev"], 1e-12)
	assert.Contains(t, []float64{timerBefore.Rate1(), timerAfter.Rate1()}, tm["AvgRate01Min"])
	assert.Contains(t, []float64{timerBefore.Rate5(), timerAfter.Rate5()}, tm["AvgRate05Min"])
	assert.Contains(t, []float64{timerBefore.Rate15(), timerAfter.Rate15()}, tm["AvgRate15Min"])
	assert.Greater(t, tm["MeanRate"], 0.0)
	assert.Equal(t, map[string]interface{}{
		"5": 1e9, "20": 1e9, "50": 2e9, "80": 3e9, "95": 3e9,
	}, tm["Percentiles"])
	assert.Len(t, tm, 8)

	formatted, err := api.Metrics(false)
	require.NoError(t, err)
	tree = formatted[root].(map[string]interface{})
	assert.Equal(t, map[string]interface{}{"Overall": float64(7)}, tree["counter"])
	assert.Equal(t, "Unknown metric type", tree["gauge"])
	assert.Equal(t, "Unknown metric type", tree["gaugefloat"])
	assert.Equal(t, "Unknown metric type", tree["histogram"])
	sub = tree["sub"].(map[string]interface{})
	m = sub["meter"].(map[string]interface{})
	assert.Regexp(t, `^\d+ \(\d+\.\d\d/s\)$`, m["Avg01Min"])
	assert.Regexp(t, `^\d+ \(\d+\.\d\d/s\)$`, m["Avg05Min"])
	assert.Regexp(t, `^\d+ \(\d+\.\d\d/s\)$`, m["Avg15Min"])
	assert.Regexp(t, `^20 \(.+/s\)$`, m["Overall"])
	assert.Len(t, m, 4)
	tm = sub["timer"].(map[string]interface{})
	assert.Regexp(t, `^3 \(.+/s\)$`, tm["Overall"])
	assert.Equal(t, "3s", tm["Maximum"])
	assert.Equal(t, "1s", tm["Minimum"])
	assert.Equal(t, map[string]interface{}{
		"5": "1s", "20": "1s", "50": "2s", "80": "3s", "95": "3s",
	}, tm["Percentiles"])
	assert.Len(t, tm, 7)
}
