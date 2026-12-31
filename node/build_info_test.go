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
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kaiachain/kaia/metrics"
	metricutils "github.com/kaiachain/kaia/metrics/utils"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The build-info collector can be registered once per process.
var registerBuildInfo sync.Once

// TestMetricNamedLikeBuildInfoKeepsTheScrape registers the node's build-info
// series and its exporter on the default Prometheus registerer, as a node
// does, and adds a node metric whose series name is the build-info name. The
// endpoint must keep serving: build info intact, the metric left out, other
// metrics present.
func TestMetricNamedLikeBuildInfoKeepsTheScrape(t *testing.T) {
	registerBuildInfo.Do(func() {
		enabled := metricutils.Enabled
		metricutils.Enabled = true
		defer func() { metricutils.Enabled = enabled }()
		RegisterBuildInfo("v0.0.0-test")
	})

	registry := metrics.NewRegistry()
	other := "buildinfotest" + rand.Text() // series stay on the default registerer between runs
	metrics.NewRegisteredGauge("build/info", registry).Update(5)
	metrics.NewRegisteredGauge(other, registry).Update(6)
	exporter := metricutils.NewPrometheusExporter(registry, time.Hour)
	require.NoError(t, exporter.UpdatePrometheusMetricsOnce())

	rec := httptest.NewRecorder()
	promhttp.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	body, err := io.ReadAll(rec.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, rec.Code, string(body))

	var buildInfo []string
	for _, line := range strings.Split(string(body), "\n") {
		if strings.HasPrefix(line, metricutils.BuildInfoSeries) {
			buildInfo = append(buildInfo, line)
		}
	}
	require.Len(t, buildInfo, 1, "one build-info series, from its own collector")
	assert.Contains(t, buildInfo[0], `version="v0.0.0-test"`)
	assert.True(t, strings.HasSuffix(buildInfo[0], "} 1"), buildInfo[0])
	assert.Contains(t, string(body), "\n"+metricutils.MetricNamespace+"_"+other+" 6\n")
}
