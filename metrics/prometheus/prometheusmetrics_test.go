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

package prometheusmetrics

import (
	"crypto/rand"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kaiachain/kaia/log"
	"github.com/kaiachain/kaia/metrics"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestQualifiedNames checks namespace and subsystem flattening, and that a
// registry name starting with a digit (database shards) is valid behind a prefix.
func TestQualifiedNames(t *testing.T) {
	r := metrics.NewRegistry()
	metrics.NewRegisteredGauge("3get/time", r).Update(42)
	metrics.NewRegisteredGaugeFloat64("3get/fraction", r).Update(0.5)
	for _, tc := range []struct{ namespace, subsystem, prefix string }{
		{"klaytn", "", "klaytn_"},
		{"", "db.sub", "db_sub_"},
		{"main-net", "db", "main_net_db_"},
	} {
		target := prometheus.NewRegistry()
		c := NewPrometheusProvider(r, tc.namespace, tc.subsystem, target, time.Second)
		require.NoError(t, c.UpdatePrometheusMetricsOnce())
		families, err := target.Gather()
		require.NoError(t, err)
		require.Len(t, families, 2)
		require.Equal(t, tc.prefix+"3get_fraction", families[0].GetName())
		require.Equal(t, 0.5, families[0].Metric[0].GetGauge().GetValue())
		require.Equal(t, tc.prefix+"3get_time", families[1].GetName())
		require.Equal(t, "3get/time", families[1].GetHelp())
		require.Equal(t, 42., families[1].Metric[0].GetGauge().GetValue())
	}
}

// scrape serves the registry through the real promhttp handler, as the node
// does, and returns the status and the "name value" lines of the body.
func scrape(t *testing.T, target *prometheus.Registry) (int, map[string]string) {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	promhttp.HandlerFor(target, promhttp.HandlerOpts{}).ServeHTTP(rec, req)
	lines := make(map[string]string)
	for _, line := range strings.Split(rec.Body.String(), "\n") {
		if name, value, ok := strings.Cut(line, " "); ok && !strings.HasPrefix(line, "#") {
			_, repeated := lines[name]
			require.False(t, repeated, "series %s appears twice", name)
			lines[name] = value
		}
	}
	return rec.Code, lines
}

// captureLog records what this package logs during the test.
func captureLog(t *testing.T) *[]*log.Record {
	var mu sync.Mutex
	records := new([]*log.Record)
	previous := logger.GetHandler()
	logger.SetHandler(log.FuncHandler(func(r *log.Record) error {
		mu.Lock()
		defer mu.Unlock()
		*records = append(*records, r)
		return nil
	}))
	t.Cleanup(func() { logger.SetHandler(previous) })
	return records
}

// requireErrors checks that exactly the given number of records were logged,
// all at error level, and that each mentions its expected text in turn.
func requireErrors(t *testing.T, records *[]*log.Record, mentions ...string) {
	t.Helper()
	require.Len(t, *records, len(mentions))
	for i, r := range *records {
		require.Equal(t, log.LvlError, r.Lvl)
		require.Contains(t, r.Msg+" "+fmt.Sprintln(r.Ctx...), mentions[i])
	}
}

// TestTimerPercentileAndMetricOfTheSameName covers a timer whose percentile
// reading has the name of another metric ("time" and "time_0_5"). One of the
// two instruments owns the series for good and the other is reported once:
// the timer when both appear in one publication, else the one seen first.
func TestTimerPercentileAndMetricOfTheSameName(t *testing.T) {
	const timerValue, gaugeValue = 4e9, 7.0
	for _, tc := range []struct {
		name               string
		timerAt, gaugeAt   int // publication before which each instrument is registered
		want               float64
		dropped, keptOwner string
	}{
		{"both at once", 0, 0, timerValue, "dropped time_0_5", "kept time"},
		{"gauge first, timer later", 1, 0, gaugeValue, "dropped time", "kept time_0_5"},
		{"timer first, gauge later", 0, 1, timerValue, "dropped time_0_5", "kept time"},
	} {
		// Repeat with fresh registries: the map order of a registry differs between them.
		for range 10 {
			records := captureLog(t)
			registry := metrics.NewRegistry()
			target := prometheus.NewRegistry()
			c := NewPrometheusProvider(registry, "klaytn", "", target, time.Hour)
			for publication := range 1000 {
				if publication == tc.timerAt {
					metrics.NewRegisteredTimer("time", registry).Update(time.Duration(timerValue))
				}
				if publication == tc.gaugeAt {
					metrics.NewRegisteredGauge("time_0_5", registry).Update(int64(gaugeValue))
				}
				c.publish(true)
				if publication == 0 && tc.timerAt != tc.gaugeAt {
					continue // the second instrument is not registered yet
				}
				families, err := target.Gather()
				require.NoError(t, err, tc.name)
				require.Len(t, families, 7, tc.name)
				for _, family := range families {
					if family.GetName() == "klaytn_time_0_5" {
						require.Equal(t, "time_0_5", family.GetHelp())
						require.Equal(t, tc.want, family.Metric[0].GetGauge().GetValue(), "%s, publication %d", tc.name, publication)
					}
				}
			}
			status, lines := scrape(t, target)
			require.Equal(t, http.StatusOK, status)
			require.Len(t, lines, 7)
			requireErrors(t, records, tc.dropped)
			require.Contains(t, fmt.Sprintln((*records)[0].Ctx...), tc.keptOwner)
		}
	}
}

// TestReservedSeriesName covers a series that another collector publishes on
// the same registerer: the exporter told about it leaves the name alone,
// while an exporter on an independent registry may publish it.
func TestReservedSeriesName(t *testing.T) {
	records := captureLog(t)
	registry := metrics.NewRegistry()
	metrics.NewRegisteredGauge("build/info", registry).Update(5)
	metrics.NewRegisteredGauge("other", registry).Update(6)

	shared, independent := prometheus.NewRegistry(), prometheus.NewRegistry()
	native := prometheus.NewGauge(prometheus.GaugeOpts{Name: "klaytn_build_info", Help: "native", ConstLabels: prometheus.Labels{"version": "v"}})
	native.Set(1)
	shared.MustRegister(native)
	reserving := NewPrometheusProvider(registry, "klaytn", "", shared, time.Hour)
	reserving.Reserve("klaytn_build_info")
	free := NewPrometheusProvider(registry, "klaytn", "", independent, time.Hour)

	for range 3 {
		reserving.publish(true)
		free.publish(true)
		status, lines := scrape(t, shared)
		require.Equal(t, http.StatusOK, status)
		require.Equal(t, map[string]string{`klaytn_build_info{version="v"}`: "1", "klaytn_other": "6"}, lines)
		status, lines = scrape(t, independent)
		require.Equal(t, http.StatusOK, status)
		require.Equal(t, map[string]string{"klaytn_build_info": "5", "klaytn_other": "6"}, lines)
	}
	requireErrors(t, records, "dropped build/info")
}

// TestFlattenedNameCollision covers two registry names that flatten to one
// series name. The endpoint keeps serving one of them, always the same one.
func TestFlattenedNameCollision(t *testing.T) {
	registry := metrics.NewRegistry()
	target := prometheus.NewRegistry()
	c := NewPrometheusProvider(registry, "klaytn", "", target, time.Hour)
	records := captureLog(t)
	metrics.NewRegisteredGauge("a/b", registry).Update(1)
	metrics.NewRegisteredGauge("a_b", registry).Update(2)
	metrics.NewRegisteredGauge("a.b", registry).Update(3)
	metrics.NewRegisteredCounter("other", registry).Inc(5)

	read := func() map[string]string {
		_, err := target.Gather()
		require.NoError(t, err)
		status, lines := scrape(t, target)
		require.Equal(t, http.StatusOK, status)
		return lines
	}
	// All three are new in the first publication: the smallest name is kept.
	want := map[string]string{"klaytn_a_b": "3", "klaytn_other": "5"}
	for range 20 {
		c.publish(true)
		require.Equal(t, want, read())
	}
	families, err := target.Gather()
	require.NoError(t, err)
	require.Equal(t, "a.b", families[0].GetHelp())

	// A name that arrives later never takes over a published series.
	metrics.NewRegisteredGauge("a b", registry).Update(4)
	metrics.NewRegisteredGauge("later", registry).Update(6)
	want["klaytn_later"] = "6"
	for range 20 {
		c.publish(true)
		require.Equal(t, want, read())
	}
	require.Len(t, c.series, 6, "each reading is judged once")
	dropped := make([]any, 0, len(*records))
	for _, r := range *records {
		require.Equal(t, log.LvlError, r.Lvl)
		require.Equal(t, "Metric names collide in Prometheus, dropping one", r.Msg)
		dropped = append(dropped, r.Ctx[slices.Index(r.Ctx, any("dropped"))+1])
	}
	require.ElementsMatch(t, []any{"a/b", "a_b", "a b"}, dropped, "each dropped name is reported once")
}

// TestInvalidSeriesNameIsLeftOut checks that a registry name that is not a
// valid Prometheus name neither panics nor breaks the other series.
func TestInvalidSeriesNameIsLeftOut(t *testing.T) {
	registry := metrics.NewRegistry()
	target := prometheus.NewRegistry()
	c := NewPrometheusProvider(registry, "klaytn", "", target, time.Hour)
	records := captureLog(t)
	metrics.NewRegisteredGauge("bad(name)", registry).Update(1)
	metrics.NewRegisteredGauge("good", registry).Update(2)
	for range 3 {
		require.NoError(t, c.UpdatePrometheusMetricsOnce())
		status, lines := scrape(t, target)
		require.Equal(t, http.StatusOK, status)
		require.Equal(t, map[string]string{"klaytn_good": "2"}, lines)
	}
	requireErrors(t, records, "Metric cannot be exported to Prometheus module")
}

// exported is one Prometheus series as a scraper sees it.
type exported struct {
	help  string
	typ   string
	value float64
}

type fixture struct {
	t    *testing.T
	reg  *metrics.Registry
	prom *prometheus.Registry
	c    *PrometheusConfig
}

// newFixture builds an exporter configured like the node does it: namespace
// "klaytn" and an empty subsystem.
func newFixture(t *testing.T) *fixture {
	reg, prom := metrics.NewRegistry(), prometheus.NewRegistry()
	return &fixture{t, reg, prom, NewPrometheusProvider(reg, "klaytn", "", prom, time.Hour)}
}

// flush publishes once, without ending the max-gauge interval, and returns
// every series of the Prometheus registry.
func (f *fixture) flush() map[string]exported {
	require.NoError(f.t, f.c.UpdatePrometheusMetricsOnce())
	return f.gather()
}

// flushInterval is one pass of the periodic loop.
func (f *fixture) flushInterval() map[string]exported {
	f.c.publish(true)
	return f.gather()
}

func (f *fixture) gather() map[string]exported {
	families, err := f.prom.Gather()
	require.NoError(f.t, err)
	out := make(map[string]exported)
	for _, mf := range families {
		require.Len(f.t, mf.GetMetric(), 1, mf.GetName())
		m := mf.GetMetric()[0]
		require.Empty(f.t, m.GetLabel(), "%s must have no labels", mf.GetName())
		require.NotNil(f.t, m.GetGauge(), "%s must be a gauge", mf.GetName())
		out[mf.GetName()] = exported{mf.GetHelp(), mf.GetType().String(), m.GetGauge().GetValue()}
	}
	return out
}

func names(m map[string]exported) []string {
	return slices.Sorted(maps.Keys(m))
}

// gaugeType is the TYPE every exported series must have.
const gaugeType = "GAUGE"

var timerSuffixes = []string{"", "_0_5", "_0_75", "_0_95", "_0_99", "_0_999", "_0_9999"}

// TestExportScalars covers Counter, Gauge and GaugeFloat64: one gauge series
// each, carrying the current value, with the original name as HELP.
func TestExportScalars(t *testing.T) {
	f := newFixture(t)
	c := metrics.NewRegisteredCounter("test/counter", f.reg)
	g := metrics.NewRegisteredGauge("test/gauge", f.reg)
	gf := metrics.NewRegisteredGaugeFloat64("test/gaugefloat", f.reg)
	untouched := metrics.NewRegisteredCounter("test/untouched", f.reg)
	c.Inc(5)
	c.Dec(2)
	g.Update(-7)
	gf.Update(0.25)

	assert.Empty(t, f.gather(), "nothing is exported before the first flush")

	assert.Equal(t, map[string]exported{
		"klaytn_test_counter":    {"test/counter", gaugeType, 3},
		"klaytn_test_gauge":      {"test/gauge", gaugeType, -7},
		"klaytn_test_gaugefloat": {"test/gaugefloat", gaugeType, 0.25},
		"klaytn_test_untouched":  {"test/untouched", gaugeType, 0}, // present before its first update
	}, f.flush())

	// Values are published by the flush, not read at scrape time.
	c.Inc(10)
	untouched.Dec(4)
	assert.Equal(t, 3.0, f.gather()["klaytn_test_counter"].value)
	got := f.flush()
	assert.Equal(t, 13.0, got["klaytn_test_counter"].value)
	assert.Equal(t, -4.0, got["klaytn_test_untouched"].value, "a counter may be negative")
}

// TestExportNameFlattening checks that ' ', '.', '-', '=' and '/' become '_',
// that nothing else is rewritten, and that the HELP text keeps the original name.
func TestExportNameFlattening(t *testing.T) {
	f := newFixture(t)
	metrics.NewRegisteredGauge("db/a b.c-d=e/F_g:h0", f.reg).Update(1)
	assert.Equal(t, map[string]exported{
		"klaytn_db_a_b_c_d_e_F_g:h0": {"db/a b.c-d=e/F_g:h0", gaugeType, 1},
	}, f.flush())
}

// TestExportMeter checks that a meter is one gauge series holding the
// one-minute moving average rate, not the event count.
func TestExportMeter(t *testing.T) {
	f := newFixture(t)
	m := metrics.NewRegisteredMeter("test/meter", f.reg)
	m.Mark(500)

	// The process-wide tick may fall anywhere in this test, so the published
	// rate is compared with the meter read on both sides of the flush.
	before := m.Rate1()
	got := f.flush()
	after := m.Rate1()
	require.Equal(t, []string{"klaytn_test_meter"}, names(got))
	assert.Equal(t, gaugeType, got["klaytn_test_meter"].typ)
	assert.Equal(t, "test/meter", got["klaytn_test_meter"].help)
	assert.Contains(t, []float64{before, after}, got["klaytn_test_meter"].value)
	assert.NotEqual(t, 500.0, got["klaytn_test_meter"].value, "the event count is not exported")
}

// TestExportTimer checks the seven series of a timer: the mean under the
// plain name and six percentiles, all in nanoseconds.
func TestExportTimer(t *testing.T) {
	f := newFixture(t)
	tm := metrics.NewRegisteredTimer("test/timer", f.reg)

	// A timer without samples is exported right away, as zeros.
	got := f.flush()
	require.Len(t, got, len(timerSuffixes))
	for _, suffix := range timerSuffixes {
		s, ok := got["klaytn_test_timer"+suffix]
		require.True(t, ok, suffix)
		assert.Equal(t, exported{"test/timer" + suffix, gaugeType, 0}, s)
	}

	for i := 1; i <= 100; i++ {
		tm.Update(time.Duration(i) * time.Millisecond)
	}
	got = f.flush()
	require.Len(t, got, len(timerSuffixes))
	// 100 samples fit in the reservoir, so the statistics are exact.
	// Percentile position is p*(n+1) with linear interpolation.
	want := map[string]float64{
		"":        50.5e6,
		"_0_5":    50.5e6,
		"_0_75":   75.75e6,
		"_0_95":   95.95e6,
		"_0_99":   99.99e6,
		"_0_999":  100e6,
		"_0_9999": 100e6,
	}
	for suffix, v := range want {
		assert.InEpsilon(t, v, got["klaytn_test_timer"+suffix].value, 1e-12, suffix)
	}
	assert.Equal(t, tm.Snapshot().Mean(), got["klaytn_test_timer"].value)
}

// TestExportHistogram checks the histogram quirks: no series until the first
// sample, then one gauge holding one element of the reservoir. Which element
// (the last one in heap order) is pinned inside the metrics package.
func TestExportHistogram(t *testing.T) {
	f := newFixture(t)
	h := metrics.NewRegisteredHistogram("test/histogram", f.reg, metrics.NewExpDecaySample(1028, 0.015))

	assert.Empty(t, f.flush(), "an empty histogram has no series")
	assert.Empty(t, f.flushInterval())

	h.Update(42)
	assert.Equal(t, map[string]exported{
		"klaytn_test_histogram": {"test/histogram", gaugeType, 42},
	}, f.flush())

	for i := int64(100); i < 200; i++ {
		h.Update(i)
	}
	got := f.flush()
	require.Equal(t, []string{"klaytn_test_histogram"}, names(got))
	value := got["klaytn_test_histogram"].value
	assert.True(t, value == 42 || (value >= 100 && value < 200), "exported %v is not a sample", value)
	assert.Equal(t, got, f.flush(), "a flush does not disturb the reservoir")
}

// TestExportHybridTimer checks the two series of a hybrid timer and the
// window of the maximum: the periodic flush publishes the maximum of one
// interval and starts the next interval at zero, while a one-off flush
// leaves the interval open.
func TestExportHybridTimer(t *testing.T) {
	f := newFixture(t)
	name := "hybrid_" + rand.Text()
	rate, maximum := "klaytn_"+name, "klaytn_"+name+"_maxgauge"
	ht := metrics.NewRegisteredHybridTimer(name, f.reg)
	c := metrics.NewRegisteredCounter("test/loop/counter", f.reg)
	ht.Update(3 * time.Millisecond)
	ht.Update(9 * time.Millisecond)
	ht.Update(7 * time.Millisecond)
	c.Inc(4)

	got := f.flush()
	require.Equal(t, []string{rate, maximum, "klaytn_test_loop_counter"}, names(got))
	assert.Equal(t, exported{name + "/maxgauge", gaugeType, 9e6}, got[maximum])
	assert.Equal(t, name, got[rate].help)
	assert.Equal(t, 9e6, f.flush()[maximum].value, "a one-off flush does not end the interval")

	assert.Equal(t, 9e6, f.flushInterval()[maximum].value)
	assert.Equal(t, 9e6, f.gather()[maximum].value, "scrapes repeat the published maximum")
	got = f.flushInterval()
	assert.Zero(t, got[maximum].value, "an idle interval reads zero")
	assert.Equal(t, 4.0, got["klaytn_test_loop_counter"].value, "other metrics are not reset")

	ht.Update(time.Millisecond)
	assert.Equal(t, 1e6, f.flushInterval()[maximum].value)
	assert.Zero(t, f.flushInterval()[maximum].value)
}

// TestExportSeriesLifecycle checks when series appear: a metric registered
// later shows up at the next flush, and a metric created under a taken name
// is detached, so its updates are not exported.
func TestExportSeriesLifecycle(t *testing.T) {
	f := newFixture(t)
	metrics.NewRegisteredCounter("test/first", f.reg).Inc(1)
	require.Equal(t, []string{"klaytn_test_first"}, names(f.flush()))

	metrics.NewRegisteredCounter("test/second", f.reg).Inc(2)
	require.Equal(t, []string{"klaytn_test_first"}, names(f.gather()))
	require.Equal(t, []string{"klaytn_test_first", "klaytn_test_second"}, names(f.flush()))

	metrics.NewRegisteredCounter("test/second", f.reg).Inc(100)
	got := f.flush()
	assert.Equal(t, 2.0, got["klaytn_test_second"].value)
	assert.Equal(t, 1.0, got["klaytn_test_first"].value)
	require.Len(t, got, 2)
}
