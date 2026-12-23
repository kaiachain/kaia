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
	"encoding/json"
	"fmt"
	"math/big"
	"testing"
	"time"

	"github.com/kaiachain/kaia/blockchain"
	"github.com/kaiachain/kaia/blockchain/state"
	"github.com/kaiachain/kaia/blockchain/types"
	"github.com/kaiachain/kaia/blockchain/vm"
	"github.com/kaiachain/kaia/common"
	"github.com/kaiachain/kaia/consensus"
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
				b.executor = work.NewDefaultExecutor(config, chain, common.Address{}, chain.VMConfig())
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

					receipts := chain.GetReceiptsByBlockHash(block.Hash())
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

// stateGate holds the producer while it opens the parent state.
type stateGate struct {
	fakeChain
	opening, release chan struct{}
}

func (c *stateGate) PrunableStateAt(common.Hash, uint64) (*state.StateDB, error) {
	c.opening <- struct{}{}
	<-c.release
	return nil, nil
}

// noProcessExecutor fails the test if a block is executed.
type noProcessExecutor struct {
	consensus.Executor
	t *testing.T
}

func (e *noProcessExecutor) Clone() consensus.Executor { return e }

func (e *noProcessExecutor) ResetWithState(*state.StateDB, *types.Header) error { return nil }

func (e *noProcessExecutor) ProcessBlock([]*types.Transaction) (*consensus.ExecutionResult, error) {
	e.t.Error("a cancelled speculative execution must not execute the block")
	return &consensus.ExecutionResult{}, nil
}

// A cancelled execution does not execute the block, and it completes its cache
// entry, so that an import does not wait for the full timeout.
func TestCancelledSpeculativeExecutionReleasesImport(t *testing.T) {
	parent := newEmptyBlock(9, common.Hash{1})
	block := newEmptyBlock(10, parent.Hash())
	chain := &stateGate{
		fakeChain: fakeChain{cfg: legacyConfig(), headers: map[common.Hash]*types.Header{parent.Hash(): parent.Header()}},
		opening:   make(chan struct{}), release: make(chan struct{}),
	}
	b, _ := newTestBackend(t, chain)
	b.specCache = blockchain.NewSpeculativeResultCache()
	b.executor = &noProcessExecutor{t: t}

	b.startSpeculativeExecution(block)
	<-chain.opening
	b.cancelSpeculativeExecution()
	close(chain.release)

	start := time.Now()
	require.Nil(t, b.specCache.TryGet(block.Hash(), 10*time.Second))
	require.Less(t, time.Since(start), 5*time.Second)
	b.specWg.Wait()
}
