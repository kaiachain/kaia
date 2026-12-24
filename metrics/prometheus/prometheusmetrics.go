// Modifications Copyright 2024 The Kaia Authors
// Copyright 2018 The klaytn Authors
//
// This file is derived from metrics/prometheus/prometheusmetrics.go (2018/06/04).
// See LICENSE in the top directory for the original copyright and license.
// Modified and improved for the Kaia development.

package prometheusmetrics

import (
	"sync"
	"sync/atomic"
	"time"

	"github.com/kaiachain/kaia/log"
	"github.com/kaiachain/kaia/metrics"
	"github.com/prometheus/client_golang/prometheus"
)

var logger = log.NewModuleLogger(log.Metrics)

// reading identifies one reading of one instrument.
type reading struct {
	name       string // registry name of the instrument plus any timer suffix
	instrument string
}

// series is the decision taken for one reading.
type series struct {
	reading
	desc *prometheus.Desc // nil when the reading is not published
	born uint64           // publication that first saw the reading
}

// PrometheusConfig is a Prometheus collector for the node metrics of a registry.
// Every scrape returns the snapshot of the last publication.
type PrometheusConfig struct {
	Registry             *metrics.Registry
	FlushInterval        time.Duration
	namespace, subsystem string
	mu                   sync.Mutex
	series               map[reading]*series
	owners               map[string]*series // by Prometheus series name
	publication          uint64
	published            atomic.Pointer[[]prometheus.Metric]
}

func NewPrometheusProvider(r *metrics.Registry, namespace, subsystem string, target prometheus.Registerer, interval time.Duration) *PrometheusConfig {
	c := &PrometheusConfig{
		Registry:      r,
		FlushInterval: interval,
		namespace:     metrics.FlattenName(namespace),
		subsystem:     metrics.FlattenName(subsystem),
		series:        make(map[reading]*series),
		owners:        make(map[string]*series),
	}
	target.MustRegister(c)
	return c
}

// reserved owns the series names given to Reserve.
var reserved = &series{reading: reading{instrument: "(another collector)"}}

// Reserve marks series names that another collector publishes on the same
// registerer. A node metric that would produce one of them is logged and left
// out, like any other collision. Call it before the first publication.
func (c *PrometheusConfig) Reserve(seriesNames ...string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, name := range seriesNames {
		c.owners[name] = reserved
	}
}

// Describe sends no descriptors, because metrics are also registered at run time.
func (*PrometheusConfig) Describe(chan<- *prometheus.Desc) {}

func (c *PrometheusConfig) Collect(out chan<- prometheus.Metric) {
	if published := c.published.Load(); published != nil {
		for _, metric := range *published {
			out <- metric
		}
	}
}

func (c *PrometheusConfig) UpdatePrometheusMetrics() {
	for range time.Tick(c.FlushInterval) {
		c.publish(true)
	}
}

// UpdatePrometheusMetricsOnce publishes the current readings without ending
// the interval of the hybrid timer maxima.
func (c *PrometheusConfig) UpdatePrometheusMetricsOnce() error { c.publish(false); return nil }

// publish replaces the published snapshot. Every sample in it has a valid
// series name that is unique within this collector.
func (c *PrometheusConfig) publish(endInterval bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.publication++
	var readings []metrics.Reading
	if endInterval {
		readings = c.Registry.EndInterval()
	} else {
		readings = c.Registry.Snapshot()
	}
	// Decide on every new reading before emitting any, because a new reading
	// can take a series from another reading of the same publication.
	for _, r := range readings {
		if id := (reading{r.Name, r.Instrument}); c.series[id] == nil {
			c.admit(id)
		}
	}
	samples := make([]prometheus.Metric, 0, len(readings))
	for _, r := range readings {
		if desc := c.series[reading{r.Name, r.Instrument}].desc; desc != nil {
			samples = append(samples, prometheus.MustNewConstMetric(desc, prometheus.GaugeValue, r.Value))
		}
	}
	c.published.Store(&samples)
}

// admit decides once whether a new reading gets a series. A name that is not
// a valid Prometheus name is logged and left out. So is a reading whose series
// name is owned by a reading of another instrument: two registry names that
// flatten to one name, or a timer percentile and a metric named like it.
func (c *PrometheusConfig) admit(id reading) {
	s := &series{reading: id, born: c.publication}
	c.series[id] = s
	// A digit-leading component is valid when the namespace supplies the first character.
	fqName := prometheus.BuildFQName(c.namespace, c.subsystem, metrics.FlattenName(id.name))
	desc := prometheus.NewDesc(fqName, id.name, nil, nil)
	if _, err := prometheus.NewConstMetric(desc, prometheus.GaugeValue, 0); err != nil {
		logger.Error("Metric cannot be exported to Prometheus", "name", id.name, "series", fqName, "err", err)
		return
	}
	if owner := c.owners[fqName]; owner != nil {
		// The registry is read in map order. Among readings that are new in
		// one publication the smaller name wins, then the smaller instrument
		// name, so that every restart keeps the same one.
		if owner.born != c.publication || owner.name < id.name || (owner.name == id.name && owner.instrument < id.instrument) {
			logger.Error("Metric names collide in Prometheus, dropping one", "series", fqName, "dropped", id.instrument, "kept", owner.instrument)
			return
		}
		logger.Error("Metric names collide in Prometheus, dropping one", "series", fqName, "dropped", owner.instrument, "kept", id.instrument)
		owner.desc = nil
	}
	s.desc = desc
	c.owners[fqName] = s
}
