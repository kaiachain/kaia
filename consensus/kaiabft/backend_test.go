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
	"math/big"
	"testing"
	"time"

	"github.com/golang/mock/gomock"
	"github.com/kaiachain/kaia/blockchain/state"
	"github.com/kaiachain/kaia/blockchain/types"
	"github.com/kaiachain/kaia/common"
	"github.com/kaiachain/kaia/consensus"
	"github.com/kaiachain/kaia/event"
	valset_mock "github.com/kaiachain/kaia/kaiax/valset/mock"
	"github.com/stretchr/testify/require"
)

// gatedExecutor keeps the header of its build like the real executor does, and
// holds every execution until the test releases it.
type gatedExecutor struct {
	consensus.Executor
	header    *types.Header
	executing chan struct{}
	release   chan struct{}
	finalized chan [2]uint64 // height that was executed, height that was finalized
}

func (e *gatedExecutor) Clone() consensus.Executor {
	return &gatedExecutor{executing: e.executing, release: e.release, finalized: e.finalized}
}

func (e *gatedExecutor) ResetWithState(_ *state.StateDB, header *types.Header) error {
	e.header = header
	return nil
}

func (e *gatedExecutor) Execute(*types.TransactionsByPriceAndNonce, *event.TypeMux) (*consensus.ExecutionResult, error) {
	number := e.header.Number.Uint64()
	e.executing <- struct{}{}
	<-e.release
	return &consensus.ExecutionResult{UsedGas: number}, nil
}

func (e *gatedExecutor) FinalizeState(result *consensus.ExecutionResult) (*types.Block, error) {
	e.finalized <- [2]uint64{result.UsedGas, e.header.Number.Uint64()}
	return types.NewBlock(e.header, nil, nil), nil
}

// Two overlapping builds must not finalize with the header of each other.
func TestOverlappingBuildsUseTheirOwnExecutor(t *testing.T) {
	b, _ := newTestBackend(t, &fakeChain{cfg: legacyConfig()})
	valsetModule := valset_mock.NewMockValsetModule(gomock.NewController(t))
	valsetModule.EXPECT().GetQualifiedValidators(gomock.Any()).Return([]common.Address{b.address}, nil).AnyTimes()
	b.valsetModule = valsetModule
	executor := &gatedExecutor{executing: make(chan struct{}), release: make(chan struct{}), finalized: make(chan [2]uint64, 2)}
	b.executor = executor

	results := make([]<-chan *consensus.ExecutionResult, 0, 2)
	for _, number := range []int64{10, 11} {
		header := &types.Header{Number: big.NewInt(number), Time: big.NewInt(0)}
		results = append(results, b.SubmitTransactions(nil, nil, header, nil))
		<-executor.executing
	}
	close(executor.release)
	for range results {
		got := <-executor.finalized
		require.Equal(t, got[0], got[1], "a build finalized with the header of the other")
	}
	for _, result := range results {
		<-result // the seal fails without a parent header, which ends the build
	}
}

func requireReleased(t *testing.T, commitCh chan *types.Result) {
	select {
	case result := <-commitCh:
		require.Nil(t, result)
	case <-time.After(2 * time.Second):
		t.Fatal("the Seal is still waiting")
	}
}

// A Seal that waits for a block which this node never commits returns once the
// next Seal starts, and its cleanup leaves the newer Seal alone.
func TestSealReleasedByNextSeal(t *testing.T) {
	b, _ := newTestBackend(t, &fakeChain{cfg: legacyConfig()})
	b.commitCh = nil // as Start leaves it
	first := b.initSealState(10, common.Hash{1})
	second := b.initSealState(11, common.Hash{2})
	require.NotNil(t, second)
	requireReleased(t, first)

	b.cleanupSealState(first)
	require.Equal(t, second, b.commitCh)
	require.Equal(t, common.Hash{2}, b.proposedBlockHash)
}

// A Seal for an older block that starts late returns at once.
func TestSealForOlderBlockStartingLate(t *testing.T) {
	b, _ := newTestBackend(t, &fakeChain{cfg: legacyConfig()})
	b.commitCh = nil
	current := b.initSealState(11, common.Hash{2})
	require.Nil(t, b.initSealState(10, common.Hash{1}))
	require.Equal(t, current, b.commitCh)
	require.Equal(t, common.Hash{2}, b.proposedBlockHash)
}

// A Seal returns at once if its block was committed while an older Seal was
// still waiting.
func TestSealStartingAfterItsBlockCommitted(t *testing.T) {
	b, _ := newTestBackend(t, &fakeChain{cfg: legacyConfig()})
	b.commitCh = nil
	waiting := b.initSealState(10, common.Hash{1})
	require.NoError(t, b.commit(newIstanbulBlock(t, b, 11, common.Hash{2}), [][]byte{make([]byte, 65)}))
	requireReleased(t, waiting)
	b.cleanupSealState(waiting)
	require.Nil(t, b.initSealState(11, common.Hash{3}))
}
