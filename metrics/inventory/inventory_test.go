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

package inventory

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	// Every package that registers metrics. TestEveryMetricPackageIsImported
	// fails when one is missing from this list.
	_ "github.com/kaiachain/kaia/blockchain"
	_ "github.com/kaiachain/kaia/consensus/istanbul/core"
	_ "github.com/kaiachain/kaia/datasync/chaindatafetcher"
	_ "github.com/kaiachain/kaia/datasync/downloader"
	_ "github.com/kaiachain/kaia/datasync/fetcher"
	_ "github.com/kaiachain/kaia/kaiax/auction/impl"
	_ "github.com/kaiachain/kaia/kaiax/gasless/impl"
	"github.com/kaiachain/kaia/metrics"
	prometheusmetrics "github.com/kaiachain/kaia/metrics/prometheus"
	metricutils "github.com/kaiachain/kaia/metrics/utils"
	_ "github.com/kaiachain/kaia/networks/p2p"
	_ "github.com/kaiachain/kaia/networks/p2p/discover"
	_ "github.com/kaiachain/kaia/networks/p2p/tracker"
	_ "github.com/kaiachain/kaia/networks/rpc"
	_ "github.com/kaiachain/kaia/node/cn"
	_ "github.com/kaiachain/kaia/node/sc"
	_ "github.com/kaiachain/kaia/node/sc/bridgepool"
	_ "github.com/kaiachain/kaia/snapshot"
	_ "github.com/kaiachain/kaia/storage/database"
	_ "github.com/kaiachain/kaia/storage/statedb"
	_ "github.com/kaiachain/kaia/work"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
)

const modulePath = "github.com/kaiachain/kaia"

var timerSuffixes = []string{"", "_0_5", "_0_75", "_0_95", "_0_99", "_0_999", "_0_9999"}

// TestSeriesNamesAreUnique checks that no two metrics registered at start-up
// are exported under one Prometheus series name, and that the exporter
// publishes every one of them. On a collision it would drop one.
func TestSeriesNamesAreUnique(t *testing.T) {
	owner := make(map[string]string) // series name to registry name
	var published []string
	metrics.DefaultRegistry.Each(func(name string, i any) {
		suffixes := timerSuffixes[:1]
		if _, isTimer := i.(*metrics.Timer); isTimer {
			suffixes = timerSuffixes
		}
		for _, suffix := range suffixes {
			series := metricutils.MetricNamespace + "_" + metrics.FlattenName(name) + suffix
			if other, taken := owner[series]; taken {
				t.Errorf("metrics %q and %q are both exported as %s", other, name, series)
			}
			owner[series] = name
			if _, isHistogram := i.(*metrics.Histogram); !isHistogram { // no series before the first sample
				published = append(published, series)
			}
		}
	})
	require.NotEmpty(t, owner)

	target := prometheus.NewRegistry()
	exporter := prometheusmetrics.NewPrometheusProvider(metrics.DefaultRegistry, metricutils.MetricNamespace, "", target, time.Hour)
	require.NoError(t, exporter.UpdatePrometheusMetricsOnce())
	families, err := target.Gather()
	require.NoError(t, err)
	gathered := make([]string, len(families))
	for i, family := range families {
		gathered[i] = family.GetName()
	}
	require.ElementsMatch(t, published, gathered, "the exporter must publish exactly the start-up metrics")
}

// registersMetrics reports whether a Go source file imports the metrics
// package, under any name, and calls one of its registering constructors.
func registersMetrics(t *testing.T, path string, source []byte) bool {
	const metricsPath = `"` + modulePath + `/metrics"`
	if !strings.Contains(string(source), metricsPath) {
		return false
	}
	file, err := parser.ParseFile(token.NewFileSet(), path, source, parser.SkipObjectResolution)
	require.NoError(t, err)
	name := ""
	for _, spec := range file.Imports {
		if spec.Path.Value == metricsPath {
			name = "metrics"
			if spec.Name != nil {
				name = spec.Name.Name
			}
		}
	}
	found := false
	ast.Inspect(file, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return !found
		}
		function := ""
		switch fun := call.Fun.(type) {
		case *ast.SelectorExpr:
			if pkg, ok := fun.X.(*ast.Ident); ok && pkg.Name == name {
				function = fun.Sel.Name
			}
		case *ast.Ident:
			if name == "." {
				function = fun.Name
			}
		}
		if strings.HasPrefix(function, "NewRegistered") || strings.HasPrefix(function, "GetOrRegister") {
			found = true
		}
		return !found
	})
	return found
}

// TestEveryMetricPackageIsImported keeps the import list of this file
// complete: every package with a file that registers a metric must be
// imported here. What the checks of this package then cover is the metrics
// those packages register while they are initialised (package-level
// variables). Metrics that are registered later, with names built at run time
// (per database, per peer protocol), are not covered.
func TestEveryMetricPackageIsImported(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "inventory_test.go", nil, parser.ImportsOnly)
	require.NoError(t, err)
	imported := make(map[string]bool)
	for _, spec := range file.Imports {
		path, err := strconv.Unquote(spec.Path.Value)
		require.NoError(t, err)
		imported[path] = true
	}

	root := filepath.Join("..", "..")
	var missing []string
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		if d.IsDir() {
			if name := d.Name(); rel != "." && (strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") || name == "testdata" || name == "vendor" || name == "node_modules") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		pkg := modulePath + "/" + filepath.ToSlash(filepath.Dir(rel))
		if imported[pkg] || slices.Contains(missing, pkg) {
			return nil
		}
		source, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if registersMetrics(t, path, source) {
			missing = append(missing, pkg)
		}
		return nil
	})
	require.NoError(t, err)
	require.Empty(t, missing, "these packages register metrics; add them to the imports of inventory_test.go")

	// The check itself: an aliased import is found, a comment is not.
	aliased := "package p\nimport m \"" + modulePath + "/metrics\"\nvar c = m.NewRegisteredCounter(\"x\", nil)\n"
	require.True(t, registersMetrics(t, "aliased.go", []byte(aliased)))
	commented := "package p\nimport \"" + modulePath + "/metrics\"\n// metrics.NewRegisteredCounter\nvar r = metrics.DefaultRegistry\n"
	require.False(t, registersMetrics(t, "commented.go", []byte(commented)))
}
