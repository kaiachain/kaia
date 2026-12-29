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
	"github.com/kaiachain/kaia/consensus/bft"
	"github.com/kaiachain/kaia/consensus/istanbul"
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
	valsetModule.EXPECT().GetProposer(gomock.Any(), gomock.Any()).Return(b.address, nil).AnyTimes()
	b.valsetModule = valsetModule
	executor := &gatedExecutor{executing: make(chan struct{}), release: make(chan struct{}), finalized: make(chan [2]uint64, 2)}
	b.run = &run{executor: executor}

	results := make([]<-chan *consensus.ExecutionResult, 0, 2)
	for _, number := range []int64{10, 11} {
		header := &types.Header{Number: big.NewInt(number), ParentHash: common.Hash{byte(number)}, Time: big.NewInt(0)}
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

// requireReleased checks that the Seal waiting on commitCh returns without a block.
func requireReleased(t *testing.T, commitCh chan *types.Block) {
	select {
	case _, ok := <-commitCh:
		require.False(t, ok)
	case <-time.After(2 * time.Second):
		t.Fatal("the Seal is still waiting")
	}
}

// A Seal waits for one block at a time, and only while the height of its block is
// being decided by the run of the engine that it belongs to.
func TestSealState(t *testing.T) {
	block := func(number int64, id byte) *types.Block { return newEmptyBlock(number, common.Hash{id}) }

	t.Run("the next Seal ends the previous one", func(t *testing.T) {
		b, _ := newTestBackend(t, &fakeChain{cfg: legacyConfig()})
		first := b.initSealState(&build{}, block(10, 1))
		second := b.initSealState(&build{}, block(11, 2))
		requireReleased(t, first)
		require.NotNil(t, second)
		require.Equal(t, second, b.commitCh)
	})
	t.Run("a late Seal leaves the one of a newer block alone", func(t *testing.T) {
		b, _ := newTestBackend(t, &fakeChain{cfg: legacyConfig()})
		current := b.initSealState(&build{}, block(11, 2))
		require.Nil(t, b.initSealState(&build{}, block(10, 1)))
		require.Equal(t, current, b.commitCh)
		require.Equal(t, block(11, 2).Hash(), b.proposedBlockHash)
	})
	t.Run("the next height ends it", func(t *testing.T) {
		b, _ := newTestBackend(t, &fakeChain{cfg: legacyConfig()})
		b.startSealHeight(10)
		waiting := b.initSealState(&build{}, block(10, 1))
		b.startSealHeight(11)
		requireReleased(t, waiting)
		require.Nil(t, b.initSealState(&build{}, block(10, 1)), "a Seal that starts after its height")
	})
	t.Run("the next height keeps the Seal of its own block", func(t *testing.T) {
		b, _ := newTestBackend(t, &fakeChain{cfg: legacyConfig()})
		waiting := b.initSealState(&build{}, block(11, 1))
		b.startSealHeight(11)
		require.Equal(t, waiting, b.commitCh)
	})
	t.Run("another decided block does not end it", func(t *testing.T) {
		// The decided block may fail to be stored. This node then proposes its own
		// block in a later round, and the worker must get that decision.
		b, _ := newTestBackend(t, &fakeChain{cfg: legacyConfig()})
		own := newIstanbulBlock(t, b, 10, common.Hash{1})
		seals := [][]byte{make([]byte, 65)}
		waiting := b.initSealState(&build{}, own)
		require.NoError(t, b.commit(newIstanbulBlock(t, b, 10, common.Hash{2}), seals))
		require.Empty(t, waiting)
		require.NoError(t, b.commit(own, seals))
		require.Equal(t, own.Hash(), (<-waiting).Hash())
	})
	t.Run("a build of an earlier run is ignored", func(t *testing.T) {
		b, _ := newTestBackend(t, &fakeChain{cfg: legacyConfig()})
		first := &build{run: &run{}}
		b.setRun(first.run)
		waiting := b.initSealState(first, block(10, 1))
		b.setRun(nil)
		requireReleased(t, waiting)
		require.Nil(t, b.initSealState(first, block(10, 1)), "after a stop")
		require.Nil(t, b.SubmitTransactions(nil, nil, block(10, 1).Header(), nil))
		b.setRun(&run{})
		require.Nil(t, b.initSealState(first, block(10, 1)), "after a restart")
	})
}

// The worker follows only the channel of its last call. A second call for the same
// parent must not start another build while the first one runs, and it proposes a
// block again that is already built.
func TestRepeatedBuildRequest(t *testing.T) {
	parent := newEmptyBlock(9, common.Hash{8})
	chain := &fakeChain{cfg: legacyConfig(), headers: map[common.Hash]*types.Header{parent.Hash(): parent.Header()}}
	b, _ := newTestBackend(t, chain)
	valsetModule := valset_mock.NewMockValsetModule(gomock.NewController(t))
	valsetModule.EXPECT().GetQualifiedValidators(gomock.Any()).Return([]common.Address{b.address}, nil).AnyTimes()
	valsetModule.EXPECT().GetProposer(gomock.Any(), gomock.Any()).Return(b.address, nil).AnyTimes()
	b.valsetModule = valsetModule
	executor := &gatedExecutor{executing: make(chan struct{}), release: make(chan struct{}), finalized: make(chan [2]uint64, 5)}
	b.run = &run{executor: executor}
	requests := b.eventMux.Subscribe(requestEvent{})
	defer requests.Unsubscribe()
	nextRequest := func() bft.Proposal {
		select {
		case ev := <-requests.Chan():
			return ev.Data.(requestEvent).Proposal
		case <-time.After(2 * time.Second):
			t.Fatal("no block was proposed")
			return nil
		}
	}
	submit := func() <-chan *consensus.ExecutionResult {
		header := &types.Header{Number: big.NewInt(10), ParentHash: parent.Hash(), Time: big.NewInt(0)}
		return b.SubmitTransactions(nil, nil, header, nil)
	}

	first := submit()
	<-executor.executing
	require.Equal(t, first, submit(), "while the build executes")
	close(executor.release)
	proposal := nextRequest()
	require.Equal(t, first, submit(), "while the Seal waits")
	require.Equal(t, proposal.Hash(), nextRequest().Hash())

	// A block known to be bad is not proposed again.
	chain.badBlocks = true
	second := submit()
	<-executor.executing
	require.NotEqual(t, first, second)
	require.Nil(t, <-first)
	decided := nextRequest()

	// The worker can ask again before it has read a decided block. It must still get it.
	require.NoError(t, b.commit(decided, [][]byte{make([]byte, istanbul.IstanbulExtraSeal)}))
	require.Eventually(t, func() bool { return len(second) == 1 }, 2*time.Second, time.Millisecond)
	require.Equal(t, second, submit())
	require.Equal(t, decided.Hash(), (<-second).Block.Hash())

	// Once the worker has it, for example if it could not store the block, a new build starts.
	third := submit()
	<-executor.executing
	require.NotEqual(t, second, third)
	run := b.run
	b.setRun(nil)
	require.Nil(t, <-third)

	// A new build also starts after one that failed, even if the worker has not read
	// that result yet.
	b.setRun(run)
	chain.headers = nil // the block cannot be sealed without its parent
	failed := submit()
	<-executor.executing
	require.Eventually(t, func() bool { return len(failed) == 1 }, 2*time.Second, time.Millisecond)
	again := submit()
	<-executor.executing
	require.NotEqual(t, failed, again)
	require.Nil(t, <-again)
}
