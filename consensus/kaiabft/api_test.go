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

	"github.com/golang/mock/gomock"
	"github.com/kaiachain/kaia/common"
	"github.com/kaiachain/kaia/consensus"
	valset_mock "github.com/kaiachain/kaia/kaiax/valset/mock"
	"github.com/kaiachain/kaia/networks/rpc"
	"github.com/stretchr/testify/require"
)

// The validator queries accept every block up to the one after the head.
func TestAPIValidators(t *testing.T) {
	chain := &fakeChain{cfg: permissionlessConfig(), current: newEmptyBlock(9, common.Hash{})}
	b, _ := newTestBackend(t, chain)
	apis := b.APIs(chain)
	require.Len(t, apis, 1)
	require.Equal(t, "istanbul", apis[0].Namespace)
	service := apis[0].Service.(*api)
	require.Equal(t, b.timeout, service.GetTimeout())

	latest, pending, early, future := rpc.LatestBlockNumber, rpc.PendingBlockNumber, rpc.BlockNumber(3), rpc.BlockNumber(11)
	_, err := service.GetValidators(&early)
	require.ErrorIs(t, err, errNoModule)

	validators := valset_mock.NewMockValsetModule(gomock.NewController(t))
	b.valsetModule = validators
	for _, tc := range []struct {
		number *rpc.BlockNumber
		want   uint64
	}{{nil, 9}, {&latest, 9}, {&pending, 10}, {&early, 3}} {
		qualified, demoted := []common.Address{{1}}, []common.Address{{2}}
		validators.EXPECT().GetQualifiedValidators(tc.want).Return(qualified, nil)
		validators.EXPECT().GetDemotedValidators(tc.want).Return(demoted, nil)
		got, err := service.GetValidators(tc.number)
		require.NoError(t, err)
		require.Equal(t, qualified, got)
		got, err = service.GetDemotedValidators(tc.number)
		require.NoError(t, err)
		require.Equal(t, demoted, got)
	}
	_, err = service.GetValidators(&future)
	require.ErrorIs(t, err, consensus.ErrUnknownBlock)
}
