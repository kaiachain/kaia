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

package kaiabft

import (
	"testing"

	"github.com/rcrowley/go-metrics"
	"github.com/stretchr/testify/require"
)

// The metrics are registered once for each engine. A second machine, which a
// restart creates, must update the registered objects.
func TestMetricsSurviveRestart(t *testing.T) {
	old, registry := metrics.DefaultRegistry, metrics.NewRegistry()
	metrics.DefaultRegistry = registry
	defer func() { metrics.DefaultRegistry = old }()
	b, _ := newTestBackend(t, &fakeChain{cfg: legacyConfig()})
	newMachine(b).metrics.CurrentRound.Update(1)
	newMachine(b).metrics.CurrentRound.Update(3)
	gauge := registry.Get("consensus/istanbul/core/currentRound").(metrics.Gauge)
	require.EqualValues(t, 3, gauge.Value())
}
