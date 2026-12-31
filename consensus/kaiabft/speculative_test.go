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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kaiachain/kaia/blockchain"
	"github.com/kaiachain/kaia/blockchain/state"
	"github.com/kaiachain/kaia/blockchain/types"
	"github.com/kaiachain/kaia/blockchain/vm"
	"github.com/kaiachain/kaia/common"
	"github.com/kaiachain/kaia/consensus/bft"
	"github.com/kaiachain/kaia/consensus/faker"
	"github.com/kaiachain/kaia/crypto"
	"github.com/kaiachain/kaia/params"
	"github.com/kaiachain/kaia/storage/database"
	"github.com/kaiachain/kaia/storage/statedb"
	"github.com/kaiachain/kaia/work"
	"github.com/stretchr/testify/require"
)

// finalizeCounter counts how often a block is finalized.
type finalizeCounter struct{ calls int }

func (*finalizeCounter) InitializeState(*types.Header, *state.StateDB) error { return nil }

func (c *finalizeCounter) FinalizeState(*types.Header, *state.StateDB, []*types.Transaction, []*types.Receipt) error {
	c.calls++
	return nil
}

// Import blocks with the results of the real executor. The stored receipts, the
// published event, the state and the number of pruning marks must be the same as
// without the cache. The import checks the bloom and the receipt root of a cached
// result, but not that they belong to its receipts, so the test checks this too.
func TestSpeculativeExecutionImportsLikeProcess(t *testing.T) {
	const blockCount = 3
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	sender := crypto.PubkeyToAddress(key.PublicKey)
	contract := common.HexToAddress("0xc0de0001")
	// NUMBER; PUSH1 0; SSTORE; PUSH1 0; PUSH1 0; LOG0
	code := []byte{0x43, 0x60, 0x00, 0x55, 0x60, 0x00, 0x60, 0x00, 0xa0}

	for _, fork := range []string{"magma", "prague", "osaka"} {
		t.Run(fork, func(t *testing.T) {
			config := params.TestKaiaConfig(fork)
			gspec := &blockchain.Genesis{Config: config, Alloc: blockchain.GenesisAlloc{
				sender:   {Balance: new(big.Int).Mul(big.NewInt(1000), big.NewInt(params.KAIA))},
				contract: {Balance: common.Big0, Code: code},
			}}
			signer := types.LatestSignerForChainID(config.ChainID)
			gendb := database.NewMemoryDBManager()
			defer gendb.Close()
			blocks, _ := blockchain.GenerateChain(config, gspec.MustCommit(gendb), faker.NewFaker(), gendb, blockCount, func(i int, gen *blockchain.BlockGen) {
				for _, to := range []common.Address{contract, common.BigToAddress(big.NewInt(int64(0xabcd00 + i)))} {
					tx, err := types.SignTx(types.NewTransaction(gen.TxNonce(sender), to, common.Big0, 100000, big.NewInt(750*params.Gkei), nil), signer, key)
					require.NoError(t, err)
					gen.AddTx(tx)
				}
			})

			run := func(speculative bool) (published, stored, state, marks string) {
				db := database.NewMemoryDBManager()
				gspec.MustCommit(db)
				db.WritePruningEnabled()
				chain, err := blockchain.NewBlockChain(db, &blockchain.CacheConfig{
					CacheSize: 512, BlockInterval: 1, TriesInMemory: blockchain.DefaultTriesInMemory, LivePruningRetention: 1000,
					TrieNodeCacheConfig: statedb.GetEmptyTrieNodeCacheConfig(),
				}, config, faker.NewFaker(), vm.Config{Debug: true, EnableInternalTxTracing: true})
				require.NoError(t, err)
				defer chain.Stop()
				counter := &finalizeCounter{}
				chain.Processor().RegisterBlockStateModule(counter)
				events := make(chan blockchain.ChainEvent, 1)
				defer chain.SubscribeChainEvent(events).Unsubscribe()

				b, _ := newTestBackend(t, chain)
				b.specCache = chain.SpeculativeCache()
				b.run = &run{executor: work.NewDefaultExecutor(config, chain, common.Address{}, chain.VMConfig())}
				for _, block := range blocks {
					if speculative {
						b.startSpeculativeExecution(block)
						b.specWg.Wait()
					}
					_, err := chain.InsertChain(types.Blocks{block})
					require.NoError(t, err)

					event := <-events
					require.NotEmpty(t, event.Logs, "test setup: the block must emit a log")
					require.Len(t, event.InternalTxTraces, len(block.Transactions()))
					for _, trace := range event.InternalTxTraces {
						require.NotNil(t, trace, "test setup: tracing must be on")
						trace.Time = 0 // wall clock
					}
					data, err := json.Marshal([]any{event.Hash, event.Logs, event.Receipts, event.InternalTxTraces})
					require.NoError(t, err)
					published += string(data)

					receipts := db.ReadReceipts(block.Hash(), block.NumberU64()) // the chain has them in its cache
					require.Equal(t, block.ReceiptHash(), types.DeriveReceiptsRoot(receipts, block.Number()))
					require.Equal(t, block.Bloom(), types.CreateBloom(receipts))
					data, err = json.Marshal(receipts)
					require.NoError(t, err)
					stored += string(data)
				}
				require.Equal(t, blockCount, counter.calls, "each block must be finalized once")
				if speculative {
					require.EqualValues(t, blockCount, chain.SpeculativeCache().Hits())
				}
				head, err := chain.State()
				require.NoError(t, err)
				perBlock := make(map[uint64]int)
				for _, mark := range db.ReadPruningMarks(0, blockCount+1) {
					perBlock[mark.Number]++
				}
				require.NotEmpty(t, perBlock, "test setup: live pruning must leave marks")
				return published, stored, string(head.Dump()), fmt.Sprint(perBlock)
			}

			published, stored, state, marks := run(false)
			gotPublished, gotStored, gotState, gotMarks := run(true)
			require.Equal(t, published, gotPublished)
			require.Equal(t, stored, gotStored)
			require.Equal(t, state, gotState)
			require.Equal(t, marks, gotMarks, "live pruning must mark the same number of nodes")
		})
	}
}

// Every node except the one that built a block executes it once, also when a later
// round proposes it again, and has the result when it stores the block. An execution
// that fails or is cancelled does not delay the block.
func TestProposalExecution(t *testing.T) {
	const timeout = roundTimeout * time.Millisecond
	builder := func(s *engineNet, height uint64) int {
		return slices.Index(s.addrs, s.nodes[0].chain.blocks[height].Header().Rewardbase)
	}
	loseCommits := func(m netMessage) bool { return m.code == bft.MsgCommit && m.seq == 2 && m.round == 0 }

	for _, tc := range []struct {
		name       string
		drop       func(netMessage) bool
		execute    func(ctx context.Context, attempt int) error // executes block 2
		executions int                                          // of block 2 on every node but the builder
		result     bool                                         // of block 2 when it is stored
		round      uint64
	}{
		{"accepted proposal", nil, func(context.Context, int) error { return nil }, 1, true, 0},
		{"proposed again", loseCommits, func(context.Context, int) error { return nil }, 1, true, 1},
		{"cancelled by the round change", loseCommits, func(ctx context.Context, attempt int) error {
			if attempt == 1 {
				<-ctx.Done()
			}
			return ctx.Err()
		}, 2, true, 1},
		{"failure", nil, func(context.Context, int) error { return errors.New("execution failed") }, 1, false, 0},
		{"panic", nil, func(context.Context, int) error { panic("execution panicked") }, 1, false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := newEngineNet(t, permissionlessConfig(), "kkkk")
				s.drop = tc.drop
				var mu sync.Mutex
				executions, results, timeouts := make(map[string]int), make(map[string]bool), 0
				for _, n := range s.nodes {
					cache := blockchain.NewSpeculativeResultCache()
					n.engine.(*backend).specCache = cache
					n.execute = func(ctx context.Context, header *types.Header) error {
						key := fmt.Sprint(n.id, header.Number)
						mu.Lock()
						executions[key]++
						attempt := executions[key]
						mu.Unlock()
						if header.Number.Uint64() != 2 {
							return nil
						}
						return tc.execute(ctx, attempt)
					}
					n.arrive = func(block *types.Block) {
						if n.chain.CurrentBlock().NumberU64() >= block.NumberU64() {
							return // another peer was faster
						}
						// The virtual clock moves only when every node waits, so the
						// node has seen the proposal before the block of a faster peer.
						time.Sleep(time.Millisecond)
						start := time.Now()
						result := cache.TryGet(block.Hash(), time.Second)
						mu.Lock()
						defer mu.Unlock()
						if result != nil {
							results[fmt.Sprint(n.id, block.Number())] = true
						} else if time.Since(start) >= time.Second {
							timeouts++
						}
					}
				}
				s.start()
				defer s.stop()
				s.waitHeight(4, 4*timeout)
				require.Equal(t, tc.round, s.round(2))

				mu.Lock()
				defer mu.Unlock()
				require.Zero(t, timeouts, "a finished execution must end the wait for its result")
				for height := uint64(1); height <= 4; height++ {
					for _, n := range s.nodes {
						key := fmt.Sprint(n.id, height)
						want, result := 1, true
						if height == 2 {
							want, result = tc.executions, tc.result
						}
						if n.id == builder(s, height) {
							want, result = 0, false
						}
						require.Equal(t, want, executions[key], "executions, node %d, height %d", n.id, height)
						require.Equal(t, result, results[key], "result, node %d, height %d", n.id, height)
					}
				}
			})
		})
	}
}

// Stop ends a running execution, so nothing reads the state after it.
func TestStopEndsExecution(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newEngineNet(t, permissionlessConfig(), "kkkk")
		s.drop = func(m netMessage) bool { return m.code == bft.MsgCommit }
		var running atomic.Int64
		for _, n := range s.nodes {
			n.engine.(*backend).specCache = blockchain.NewSpeculativeResultCache()
			n.execute = func(ctx context.Context, _ *types.Header) error {
				running.Add(1)
				defer running.Add(-1)
				<-ctx.Done()
				time.Sleep(time.Millisecond) // the current transaction
				return ctx.Err()
			}
		}
		s.start()
		time.Sleep(1100 * time.Millisecond) // the block interval and the proposal
		require.EqualValues(t, len(s.nodes)-1, running.Load())
		for _, n := range s.nodes {
			close(n.quit)
			require.NoError(t, n.engine.Stop())
		}
		require.Zero(t, running.Load())
		time.Sleep(time.Minute) // for the workers
	})
}
