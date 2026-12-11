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

package metricutils

import (
	"bufio"
	"crypto/rand"
	"io"
	"net/http"
	"net/http/httptest"
	_ "net/http/pprof" // registers /debug/pprof/* on http.DefaultServeMux, like the node binaries
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kaiachain/kaia/metrics"
	prometheusmetrics "github.com/kaiachain/kaia/metrics/prometheus"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestPrometheusExporterDoesNotExposePprof verifies that newPrometheusMux
// serves /metrics and does not expose the pprof routes registered on
// http.DefaultServeMux.
func TestPrometheusExporterDoesNotExposePprof(t *testing.T) {
	server := httptest.NewServer(newPrometheusMux())
	t.Cleanup(server.Close)

	cases := []struct {
		path string
		want int
	}{
		{"/metrics", http.StatusOK},
		{"/debug/pprof/", http.StatusNotFound},
		{"/debug/pprof/cmdline", http.StatusNotFound},
		{"/debug/pprof/goroutine", http.StatusNotFound},
	}
	for _, tc := range cases {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+tc.path, nil)
		require.NoError(t, err, tc.path)
		resp, err := server.Client().Do(req)
		require.NoError(t, err, tc.path)
		resp.Body.Close()
		assert.Equal(t, tc.want, resp.StatusCode, "unexpected status for %s", tc.path)
	}
}

// exposition is a parsed Prometheus text exposition.
type exposition struct {
	help   map[string]string
	typ    map[string]string
	values map[string]float64
}

// scrape fetches /metrics from the server and parses the text format.
func scrape(t *testing.T, server *httptest.Server) exposition {
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+"/metrics", nil)
	require.NoError(t, err)
	resp, err := server.Client().Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.True(t, strings.HasPrefix(resp.Header.Get("Content-Type"), "text/plain; version=0.0.4"),
		"unexpected content type %q", resp.Header.Get("Content-Type"))
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)

	e := exposition{map[string]string{}, map[string]string{}, map[string]float64{}}
	sc := bufio.NewScanner(strings.NewReader(string(body)))
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "# HELP "):
			name, help, _ := strings.Cut(strings.TrimPrefix(line, "# HELP "), " ")
			e.help[name] = help
		case strings.HasPrefix(line, "# TYPE "):
			name, typ, _ := strings.Cut(strings.TrimPrefix(line, "# TYPE "), " ")
			e.typ[name] = typ
		case line != "" && !strings.HasPrefix(line, "#"):
			name, value, ok := strings.Cut(line, " ")
			require.True(t, ok, line)
			v, err := strconv.ParseFloat(value, 64)
			require.NoError(t, err, line)
			_, repeated := e.values[name]
			require.False(t, repeated, "series %s appears twice", name)
			e.values[name] = v // a name with labels keeps its {…} part
		}
	}
	require.NoError(t, sc.Err())
	return e
}

// TestScrapeMetricsEndpoint wires the exporter the way
// StartMetricCollectionAndExport does (namespace "klaytn", empty subsystem,
// default Prometheus registry, the /metrics mux) and checks what a scraper
// receives for one metric of every type.
func TestScrapeMetricsEndpoint(t *testing.T) {
	// Series cannot be removed from the default Prometheus registry and the
	// hybrid timer maxima are process-wide, so every run uses its own names.
	prefix := "scrapetest" + rand.Text()
	reg := metrics.NewRegistry()

	counter := metrics.NewRegisteredCounter(prefix+"/counter", reg)
	gauge := metrics.NewRegisteredGauge(prefix+"/gauge", reg)
	gaugeFloat := metrics.NewRegisteredGaugeFloat64(prefix+"/gauge.float", reg)
	meter := metrics.NewRegisteredMeter(prefix+"/meter", reg)
	timer := metrics.NewRegisteredTimer(prefix+"/timer", reg)
	histogram := metrics.NewRegisteredHistogram(prefix+"/histogram", reg, metrics.NewExpDecaySample(1028, 0.015))
	metrics.NewRegisteredHistogram(prefix+"/histogram/empty", reg, metrics.NewExpDecaySample(1028, 0.015))
	hybrid := metrics.NewRegisteredHybridTimer(prefix+"/hybrid", reg)
	hybridMeter := metrics.GetOrRegisterMeter(prefix+"/hybrid", reg)

	counter.Inc(42)
	gauge.Update(-5)
	gaugeFloat.Update(1.5)
	meter.Mark(500)
	for i := 1; i <= 3; i++ {
		timer.Update(time.Duration(i) * time.Second)
	}
	histogram.Update(7)
	hybrid.Update(2 * time.Second)
	hybrid.Update(time.Second)

	exporter := prometheusmetrics.NewPrometheusProvider(reg, MetricNamespace, "", prometheus.DefaultRegisterer, time.Hour)
	server := httptest.NewServer(newPrometheusMux())
	t.Cleanup(server.Close)

	name := func(suffix string) string { return MetricNamespace + "_" + prefix + suffix }

	before := scrape(t, server)
	for n := range before.typ {
		assert.False(t, strings.HasPrefix(n, name("")), "%s exported before the first flush", n)
	}
	// The Go runtime collector of the default registry shares the endpoint.
	assert.Equal(t, "gauge", before.typ["go_goroutines"])
	assert.Contains(t, before.values, "go_goroutines")

	// The process-wide meter tick may fall anywhere in this test, so the
	// published rates are compared with the meters read around the flush.
	rateBefore, hybridBefore := meter.Rate1(), hybridMeter.Rate1()
	require.NoError(t, exporter.UpdatePrometheusMetricsOnce())
	rateAfter, hybridAfter := meter.Rate1(), hybridMeter.Rate1()
	got := scrape(t, server)

	want := map[string]float64{
		name("_counter"):         42,
		name("_gauge"):           -5,
		name("_gauge_float"):     1.5,
		name("_timer"):           2e9, // mean of 1s, 2s, 3s in nanoseconds
		name("_timer_0_5"):       2e9,
		name("_timer_0_75"):      3e9,
		name("_timer_0_95"):      3e9,
		name("_timer_0_99"):      3e9,
		name("_timer_0_999"):     3e9,
		name("_timer_0_9999"):    3e9,
		name("_histogram"):       7,
		name("_hybrid_maxgauge"): 2e9,
	}
	rates := map[string][]float64{
		name("_meter"):  {rateBefore, rateAfter},     // one-minute moving average of events per second
		name("_hybrid"): {hybridBefore, hybridAfter}, // nanoseconds spent per second
	}
	exported := map[string]float64{}
	for n, v := range got.values {
		if !strings.HasPrefix(n, name("")) {
			continue
		}
		if allowed, isRate := rates[n]; isRate {
			assert.Contains(t, allowed, v, n)
			want[n] = v
		}
		exported[n] = v
	}
	assert.Equal(t, want, exported, "exported series names and values")
	require.Len(t, exported, 14)
	for n := range want {
		assert.Equal(t, "gauge", got.typ[n], "TYPE of %s", n)
		// HELP is the registry name, with the percentile suffix for timers.
		assert.Equal(t, n, MetricNamespace+"_"+strings.NewReplacer("/", "_", ".", "_").Replace(got.help[n]), "HELP of %s", n)
	}
	assert.Equal(t, prefix+"/gauge.float", got.help[name("_gauge_float")])
	assert.Equal(t, prefix+"/timer_0_9999", got.help[name("_timer_0_9999")])
	assert.NotContains(t, got.typ, name("_histogram_empty"), "a histogram without samples has no series")

	// A scrape between two flushes repeats the published values.
	counter.Inc(1)
	assert.Equal(t, 42.0, scrape(t, server).values[name("_counter")])
	require.NoError(t, exporter.UpdatePrometheusMetricsOnce())
	assert.Equal(t, 43.0, scrape(t, server).values[name("_counter")])
}
