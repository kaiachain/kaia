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
package work

import (
	"errors"
	"math/big"
	"testing"
	"testing/synctest"
	"time"

	"github.com/golang/mock/gomock"
	"github.com/kaiachain/kaia/accounts"
	"github.com/kaiachain/kaia/blockchain"
	"github.com/kaiachain/kaia/blockchain/state"
	"github.com/kaiachain/kaia/blockchain/types"
	"github.com/kaiachain/kaia/blockchain/vm"
	"github.com/kaiachain/kaia/common"
	"github.com/kaiachain/kaia/consensus"
	consensusmocks "github.com/kaiachain/kaia/consensus/mocks"
	"github.com/kaiachain/kaia/event"
	"github.com/kaiachain/kaia/kaiax/valset"
	valset_mock "github.com/kaiachain/kaia/kaiax/valset/mock"
	"github.com/kaiachain/kaia/params"
	"github.com/kaiachain/kaia/storage/database"
	"github.com/kaiachain/kaia/work/mocks"
	"github.com/stretchr/testify/require"
)

type testBackend struct {
	chain  BlockChain
	txPool TxPool
}

func (b *testBackend) AccountManager() accounts.AccountManager { return nil }
func (b *testBackend) BlockChain() BlockChain                  { return b.chain }
func (b *testBackend) TxPool() TxPool                          { return b.txPool }
func (b *testBackend) ChainDB() database.DBManager             { return nil }
func (b *testBackend) ReBroadcastTxs(types.Transactions)       {}

// newTestWorker runs a worker's update loop on finalizeCh and mux. Each new sequence it takes is sent on taken.
// The parent block has parentTime. If gate is not nil, commitNewWork stays in Pending until gate is closed.
func newTestWorker(t *testing.T, ctrl *gomock.Controller, engine consensus.Engine, finalizeCh <-chan *consensus.ExecutionResult, mux *event.TypeMux, parentTime int64, gate <-chan struct{}) (w *worker, taken <-chan struct{}) {
	chain := mocks.NewMockBlockChain(ctrl)
	chain.EXPECT().VMConfig().Return(vm.Config{}).AnyTimes()
	chain.EXPECT().CurrentBlock().Return(types.NewBlockWithHeader(&types.Header{Number: big.NewInt(0), Time: big.NewInt(parentTime)})).AnyTimes()
	chain.EXPECT().Validator().Return(&fakeValidator{}).AnyTimes()
	// commitNewWork stops at Pending.
	takenCh := make(chan struct{}, 1)
	txPool := mocks.NewMockTxPool(ctrl)
	txPool.EXPECT().Head().Return(&types.Header{Number: common.Big1}).AnyTimes()
	txPool.EXPECT().Pending().DoAndReturn(func() (map[common.Address]types.Transactions, error) {
		takenCh <- struct{}{}
		if gate != nil {
			<-gate
		}
		return nil, errors.New("no pending txs")
	}).AnyTimes()

	var txsFeed, headFeed, sideFeed event.Feed
	w = &worker{
		config:         params.TestChainConfig,
		engine:         engine,
		backend:        &testBackend{chain: chain, txPool: txPool},
		chain:          chain,
		txsCh:          make(chan blockchain.NewTxsEvent, txChanSize),
		chainHeadCh:    make(chan blockchain.ChainHeadEvent, chainHeadChanSize),
		chainSideCh:    make(chan blockchain.ChainSideEvent, chainSideChanSize),
		exitCh:         make(chan struct{}),
		finalizeCh:     finalizeCh,
		newSequenceSub: mux.Subscribe(consensus.NewSequenceEvent{IsProposer: true}),
	}
	w.txsSub = txsFeed.Subscribe(w.txsCh)
	w.chainHeadSub = headFeed.Subscribe(w.chainHeadCh)
	w.chainSideSub = sideFeed.Subscribe(w.chainSideCh)
	w.wg.Go(w.update)
	t.Cleanup(w.chainHeadSub.Unsubscribe)
	return w, takenCh
}

// Tests that starting or stopping the engine doesn't deadlock when the update loop gets a result meanwhile.
func TestWorkerStartStopWithPendingResult(t *testing.T) {
	for _, tc := range []struct {
		name   string
		expect func(engine *consensusmocks.MockEngine, engineCall func() error)
		run    func(w *worker)
	}{
		{
			name: "start",
			expect: func(engine *consensusmocks.MockEngine, engineCall func() error) {
				engine.EXPECT().Start(gomock.Any(), gomock.Any()).DoAndReturn(func(consensus.ChainReader, consensus.Executor) error { return engineCall() })
			},
			run: func(w *worker) { w.start() },
		},
		{
			name: "stop",
			expect: func(engine *consensusmocks.MockEngine, engineCall func() error) {
				engine.EXPECT().Stop().DoAndReturn(engineCall)
			},
			run: func(w *worker) { w.stop() },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			engine := consensusmocks.NewMockEngine(ctrl)
			finalizeCh := make(chan *consensus.ExecutionResult)
			mux := new(event.TypeMux)
			w, taken := newTestWorker(t, ctrl, engine, finalizeCh, mux, 0, nil)

			// Like the engine: a Seal left from before the stop returns nil, then a new sequence waits for the update loop.
			tc.expect(engine, func() error {
				finalizeCh <- nil
				return mux.Post(consensus.NewSequenceEvent{IsProposer: true})
			})
			done := make(chan struct{})
			go func() {
				tc.run(w)
				close(done)
			}()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatalf("worker %s deadlocked", tc.name)
			}
			select {
			case <-taken:
			case <-time.After(time.Second):
				t.Fatal("update loop didn't take the new sequence")
			}
			// The loop outlives a stop, so that the worker can start again.
			mux.Post(consensus.NewSequenceEvent{IsProposer: true})
			select {
			case <-taken:
			case <-time.After(time.Second):
				t.Fatalf("update loop ended with the %s", tc.name)
			}
		})
	}
}

// Tests that the worker builds a block only when this node is the proposer.
func TestWorkerSkipsSequenceOfOtherProposer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctrl := gomock.NewController(t)
		engine := consensusmocks.NewMockEngine(ctrl)
		engine.EXPECT().Stop().Return(nil)
		mux := new(event.TypeMux)
		w, taken := newTestWorker(t, ctrl, engine, nil, mux, 0, nil)
		defer w.close()
		for _, isProposer := range []bool{false, true, false} {
			mux.Post(consensus.NewSequenceEvent{IsProposer: isProposer})
			synctest.Wait()
			select {
			case <-taken:
				if !isProposer {
					t.Fatal("a node that is not the proposer builds a block")
				}
			default:
				if isProposer {
					t.Fatal("the proposer builds no block")
				}
			}
		}
	})
}

// Tests that close returns only after a running commitNewWork has returned, and that the worker builds no block afterwards.
func TestWorkerClose(t *testing.T) {
	for _, tc := range []struct {
		name        string
		newSequence bool  // a new sequence is taken before the close
		parentTime  int64 // a parent in the future keeps commitNewWork waiting for the block time
		gated       bool  // commitNewWork is past the wait, held in Pending
	}{
		{name: "idle"},
		{name: "waiting for the block time", newSequence: true, parentTime: time.Now().Add(time.Hour).Unix()},
		{name: "reading the chain", newSequence: true, gated: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctrl := gomock.NewController(t)
				defer ctrl.Finish()
				engine := consensusmocks.NewMockEngine(ctrl)
				engine.EXPECT().Stop().Return(nil)
				mux := new(event.TypeMux)
				var gate chan struct{}
				if tc.gated {
					gate = make(chan struct{})
				}
				w, taken := newTestWorker(t, ctrl, engine, nil, mux, tc.parentTime, gate)

				if tc.newSequence {
					mux.Post(consensus.NewSequenceEvent{IsProposer: true})
					synctest.Wait() // commitNewWork is at the wait, or in Pending
				}
				closed := make(chan struct{})
				go func() {
					w.close()
					close(closed)
				}()
				synctest.Wait()
				if tc.gated {
					select {
					case <-closed:
						t.Fatal("close returned while commitNewWork was running")
					default:
					}
					<-taken
					close(gate)
					synctest.Wait()
				}
				select {
				case <-closed:
				default:
					t.Fatal("close didn't return")
				}
				if !w.newSequenceSub.Closed() {
					t.Fatal("update loop didn't end")
				}

				// A closed worker takes no new sequence and doesn't start the engine again.
				mux.Post(consensus.NewSequenceEvent{IsProposer: true})
				w.start()
				synctest.Wait()
				select {
				case <-taken:
					t.Fatal("commitNewWork went on after close")
				default:
				}
			})
		})
	}
}

type headRecordingEngine struct {
	consensus.Engine
	consensus.Handler
	heads chan struct{}
}

func (e *headRecordingEngine) NewChainHead() error {
	e.heads <- struct{}{}
	return nil
}

// Tests that the update loop doesn't deadlock posting its own ChainHeadEvent when chainHeadCh is full.
// The loop is the only reader of chainHeadCh, so it must not block sending to it.
func TestWorkerPostOwnChainHeadWithFullChannel(t *testing.T) {
	for _, tc := range []struct {
		name   string
		queued int // ChainHeadEvents imported while the loop writes the mined block
	}{
		{name: "not full", queued: chainHeadChanSize - 2},
		{name: "full", queued: chainHeadChanSize},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			// The worker forwards the queued heads, its own mined head and the next import.
			wantHeads := tc.queued + 2
			engine := &headRecordingEngine{
				Engine: consensusmocks.NewMockEngine(ctrl),
				heads:  make(chan struct{}, wantHeads),
			}
			chain := mocks.NewMockBlockChain(ctrl)
			var txsFeed, headFeed, sideFeed event.Feed

			// Like an importer holding bc.mu, WriteBlockWithState waits for release.
			writing, release := make(chan struct{}), make(chan struct{})
			chain.EXPECT().WriteBlockWithState(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
				func(*types.Block, []*types.Receipt, *state.StateDB) (blockchain.WriteResult, error) {
					close(writing)
					<-release
					return blockchain.WriteResult{Status: blockchain.CanonStatTy}, nil
				})
			// Like BlockChain.PostChainEvents, send the ChainHeadEvent on the head feed.
			posted := make(chan struct{})
			chain.EXPECT().PostChainEvents(gomock.Any(), gomock.Any()).DoAndReturn(func(events []interface{}, _ []*types.Log) {
				for _, ev := range events {
					if head, ok := ev.(blockchain.ChainHeadEvent); ok {
						headFeed.Send(head)
					}
				}
				close(posted)
			})

			finalizeCh := make(chan *consensus.ExecutionResult)
			mux := new(event.TypeMux)
			statedb, _ := state.New(common.Hash{}, state.NewDatabase(database.NewMemoryDBManager()), nil, nil)
			header := &types.Header{Number: big.NewInt(1), Time: big.NewInt(1)}
			w := &worker{
				config:         params.TestChainConfig,
				engine:         engine,
				chain:          chain,
				mux:            mux,
				txsCh:          make(chan blockchain.NewTxsEvent, txChanSize),
				chainHeadCh:    make(chan blockchain.ChainHeadEvent, chainHeadChanSize),
				chainSideCh:    make(chan blockchain.ChainSideEvent, chainSideChanSize),
				finalizeCh:     finalizeCh,
				newSequenceSub: mux.Subscribe(consensus.NewSequenceEvent{IsProposer: true}),
				pendingWork:    &Task{state: statedb, header: header},
			}
			w.txsSub = txsFeed.Subscribe(w.txsCh)
			w.chainHeadSub = headFeed.Subscribe(w.chainHeadCh)
			w.chainSideSub = sideFeed.Subscribe(w.chainSideCh)
			go w.update()
			t.Cleanup(w.chainHeadSub.Unsubscribe)

			block := types.NewBlockWithHeader(header)
			finalizeCh <- &consensus.ExecutionResult{State: statedb, Block: block}
			<-writing
			for i := 0; i < tc.queued; i++ {
				headFeed.Send(blockchain.ChainHeadEvent{Block: block})
			}
			close(release)

			// The next import must be able to post its ChainHeadEvent.
			done := make(chan struct{})
			go func() {
				headFeed.Send(blockchain.ChainHeadEvent{Block: block})
				close(done)
			}()
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				t.Fatalf("update loop deadlocked posting its ChainHeadEvent, chainHeadCh len=%d", len(w.chainHeadCh))
			}
			select {
			case <-posted:
			case <-time.After(time.Second):
				t.Fatal("mined block's chain events weren't posted")
			}
			deadline := time.After(3 * time.Second)
			for i := 0; i < wantHeads; i++ {
				select {
				case <-engine.heads:
				case <-deadline:
					t.Fatalf("consensus received %d of %d head notifications", i, wantHeads)
				}
			}
		})
	}
}

type fakeValidator struct {
	blockchain.Validator
	valset valset.ValsetModule
}

func (v *fakeValidator) ValsetModule() valset.ValsetModule { return v.valset }

// Tests that commitNewWork stops before PrepareHeader unless the node is a qualified validator of the next block.
func TestCommitNewWorkQualifiedOnly(t *testing.T) {
	var (
		nodeAddr = common.HexToAddress("0xa01")
		other    = common.HexToAddress("0xa02")
	)
	for _, tc := range []struct {
		name          string
		qualified     []common.Address
		qualifiedErr  error
		prepareHeader bool
	}{
		{"qualified", []common.Address{other, nodeAddr}, nil, true},
		{"not qualified", []common.Address{other}, nil, false},
		{"qualified validators unavailable", nil, errors.New("no state"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			mValset := valset_mock.NewMockValsetModule(ctrl)
			mValset.EXPECT().GetQualifiedValidators(uint64(1)).Return(tc.qualified, tc.qualifiedErr)

			chain := mocks.NewMockBlockChain(ctrl)
			chain.EXPECT().CurrentBlock().Return(types.NewBlockWithHeader(&types.Header{Number: big.NewInt(0), Time: big.NewInt(0)})).AnyTimes()
			chain.EXPECT().Validator().Return(&fakeValidator{valset: mValset}).AnyTimes()
			txPool := mocks.NewMockTxPool(ctrl)
			if tc.prepareHeader {
				// The pool is past the parent, so the wait ends at once.
				wait := txPool.EXPECT().Head().Return(&types.Header{Number: common.Big1})
				txPool.EXPECT().Pending().Return(nil, nil).After(wait)
				chain.EXPECT().PrepareHeader(gomock.Any()).Return(errors.New("stop"))
			}

			w := &worker{
				config:   &params.ChainConfig{},
				backend:  &testBackend{chain: chain, txPool: txPool},
				chain:    chain,
				nodeAddr: nodeAddr,
			}
			w.commitNewWork()
		})
	}
}

type fakeProcessor struct{ blockchain.Processor }

func (fakeProcessor) InitializeState(*types.Header, *state.StateDB) error { return nil }

// Tests that the pending work belongs to the build whose result the worker waits for, when
// the engine goes on with a build instead of starting a new one.
func TestCommitNewWorkDuringBuild(t *testing.T) {
	ctrl := gomock.NewController(t)
	parent := types.NewBlockWithHeader(&types.Header{Number: big.NewInt(0), Time: big.NewInt(0)})
	statedb, err := state.New(common.Hash{}, state.NewDatabase(database.NewMemoryDBManager()), nil, nil)
	require.NoError(t, err)

	chain := mocks.NewMockBlockChain(ctrl)
	chain.EXPECT().CurrentBlock().Return(parent).AnyTimes()
	chain.EXPECT().Validator().Return(&fakeValidator{}).AnyTimes()
	chain.EXPECT().PrepareHeader(gomock.Any()).DoAndReturn(func(header *types.Header) error {
		header.BlockScore = common.Big1
		return nil
	}).AnyTimes()
	chain.EXPECT().StateAt(gomock.Any()).Return(statedb, nil).AnyTimes()
	chain.EXPECT().Processor().Return(fakeProcessor{}).AnyTimes()
	txPool := mocks.NewMockTxPool(ctrl)
	txPool.EXPECT().Head().Return(parent.Header()).AnyTimes()
	txPool.EXPECT().Pending().Return(nil, nil).AnyTimes()

	first, second := make(chan *consensus.ExecutionResult), make(chan *consensus.ExecutionResult)
	engine := consensusmocks.NewMockEngine(ctrl)
	gomock.InOrder(
		engine.EXPECT().SubmitTransactions(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(first).Times(2),
		engine.EXPECT().SubmitTransactions(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(second),
	)
	w := &worker{config: &params.ChainConfig{}, engine: engine, backend: &testBackend{chain: chain, txPool: txPool}, chain: chain}

	w.commitNewWork()
	work, start := w.pendingWork, w.pendingWorkStart
	require.NotNil(t, work)
	w.commitNewWork()
	require.Same(t, work, w.pendingWork)
	require.Equal(t, start, w.pendingWorkStart)
	w.commitNewWork()
	require.NotSame(t, work, w.pendingWork)
	require.NotEqual(t, start, w.pendingWorkStart)
}

// The worker waits for the parent block, not for any block of its height.
func TestWaitPoolReset(t *testing.T) {
	header := func(number, extra byte) *types.Header {
		return &types.Header{Number: big.NewInt(int64(number)), Extra: []byte{extra}}
	}
	parent := types.NewBlockWithHeader(header(5, 0))
	for _, tc := range []struct {
		name  string
		heads []*types.Header // the last one stays
		calls int
	}{
		{"on the parent", []*types.Header{header(5, 0)}, 1},
		{"past the parent", []*types.Header{header(6, 1)}, 1},
		{"behind, then on the parent", []*types.Header{header(4, 0), header(4, 0), header(5, 0)}, 3},
		{"on a sibling, then on the parent", []*types.Header{header(5, 1), header(5, 0)}, 2},
		{"no head yet, then on the parent", []*types.Header{nil, header(5, 0)}, 2},
		{"never", []*types.Header{header(4, 0)}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctrl := gomock.NewController(t)
				calls := 0
				txPool := mocks.NewMockTxPool(ctrl)
				txPool.EXPECT().Head().DoAndReturn(func() *types.Header {
					calls++
					return tc.heads[min(calls, len(tc.heads))-1]
				}).AnyTimes()

				start := time.Now()
				(&worker{backend: &testBackend{txPool: txPool}}).waitPoolReset(parent)
				if tc.calls > 0 {
					require.Equal(t, tc.calls, calls)
				} else {
					require.InDelta(t, maxPoolResetWait, time.Since(start), float64(5*time.Millisecond))
				}
			})
		})
	}
}
