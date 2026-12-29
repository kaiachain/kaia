// Copyright 2024 The Kaia Authors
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

package blockchain

import (
	"context"
	"errors"
	"math/big"
	"testing"
	"testing/synctest"
	"time"

	"github.com/golang/mock/gomock"
	"github.com/kaiachain/kaia/blockchain/state"
	"github.com/kaiachain/kaia/blockchain/types"
	"github.com/kaiachain/kaia/blockchain/vm"
	"github.com/kaiachain/kaia/common"
	"github.com/kaiachain/kaia/consensus/faker"
	"github.com/kaiachain/kaia/crypto"
	valsetmock "github.com/kaiachain/kaia/kaiax/valset/mock"
	"github.com/kaiachain/kaia/params"
	"github.com/kaiachain/kaia/storage/database"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSpeculativeCache_ReserveThenGet(t *testing.T) {
	cache := NewSpeculativeResultCache()
	hash := common.HexToHash("0xaaa")
	result := &SpeculativeResult{UsedGas: 42}

	entry := cache.Reserve(hash)
	entry.Complete(result, nil)

	got := cache.TryGet(hash, time.Second)
	require.NotNil(t, got)
	assert.Equal(t, uint64(42), got.UsedGas)
	// Retrieval alone is not a hit: the caller counts it after validation.
	assert.Equal(t, uint64(0), cache.Hits())
	cache.markHit()
	assert.Equal(t, uint64(1), cache.Hits())
}

func TestSpeculativeCache_HashMismatch(t *testing.T) {
	cache := NewSpeculativeResultCache()
	entry := cache.Reserve(common.HexToHash("0xaaa"))
	entry.Complete(&SpeculativeResult{}, nil)

	got := cache.TryGet(common.HexToHash("0xbbb"), time.Second)
	assert.Nil(t, got, "hash mismatch should return nil")
	assert.Equal(t, uint64(0), cache.Hits())
}

func TestSpeculativeCache_NoEntry(t *testing.T) {
	cache := NewSpeculativeResultCache()
	got := cache.TryGet(common.HexToHash("0xaaa"), time.Second)
	assert.Nil(t, got)
}

func TestSpeculativeCache_OverwriteOnReserve(t *testing.T) {
	cache := NewSpeculativeResultCache()
	hashA := common.HexToHash("0xaaa")
	hashB := common.HexToHash("0xbbb")

	entryA := cache.Reserve(hashA)
	entryA.Complete(&SpeculativeResult{UsedGas: 1}, nil)

	// Reserve for new hash overwrites old entry.
	entryB := cache.Reserve(hashB)
	entryB.Complete(&SpeculativeResult{UsedGas: 2}, nil)

	// Old hash misses, new hash hits.
	assert.Nil(t, cache.TryGet(hashA, time.Second))
	got := cache.TryGet(hashB, time.Second)
	require.NotNil(t, got)
	assert.Equal(t, uint64(2), got.UsedGas)
}

func TestSpeculativeCache_TimeoutOnInFlight(t *testing.T) {
	cache := NewSpeculativeResultCache()
	hash := common.HexToHash("0xaaa")

	// Reserve but never complete.
	cache.Reserve(hash)

	got := cache.TryGet(hash, 50*time.Millisecond)
	assert.Nil(t, got, "should timeout on in-flight entry")
	assert.Equal(t, uint64(0), cache.Hits())
}

func TestSpeculativeCache_WaitForInFlight(t *testing.T) {
	cache := NewSpeculativeResultCache()
	hash := common.HexToHash("0xaaa")
	result := &SpeculativeResult{UsedGas: 99}

	entry := cache.Reserve(hash)

	// Complete after a short delay.
	go func() {
		time.Sleep(20 * time.Millisecond)
		entry.Complete(result, nil)
	}()

	got := cache.TryGet(hash, time.Second)
	require.NotNil(t, got)
	assert.Equal(t, uint64(99), got.UsedGas)
}

func TestSpeculativeCache_ErrorEntry(t *testing.T) {
	cache := NewSpeculativeResultCache()
	hash := common.HexToHash("0xaaa")

	entry := cache.Reserve(hash)
	entry.Complete(nil, errors.New("exec failed"))

	got := cache.TryGet(hash, time.Second)
	assert.Nil(t, got, "error entry should return nil")
}

func TestSpeculativeCache_Clear(t *testing.T) {
	cache := NewSpeculativeResultCache()
	hash := common.HexToHash("0xaaa")

	entry := cache.Reserve(hash)
	entry.Complete(&SpeculativeResult{}, nil)

	cache.Clear()
	assert.Nil(t, cache.TryGet(hash, time.Second))
}

func TestSpeculativeCache_ClearNoEntry(t *testing.T) {
	cache := NewSpeculativeResultCache()
	cache.Clear() // should not panic
}

func TestSpeculativeCache_NonBlockingMiss(t *testing.T) {
	cache := NewSpeculativeResultCache()
	hash := common.HexToHash("0xaaa")

	// Reserve but don't complete — non-blocking TryGet must return nil immediately.
	cache.Reserve(hash)

	got := cache.TryGet(hash, 0)
	assert.Nil(t, got, "non-blocking TryGet on in-flight entry should return nil")
}

func TestSpeculativeCache_NonBlockingHit(t *testing.T) {
	cache := NewSpeculativeResultCache()
	hash := common.HexToHash("0xaaa")

	entry := cache.Reserve(hash)
	entry.Complete(&SpeculativeResult{UsedGas: 77}, nil)

	// Non-blocking TryGet should succeed because entry is already done.
	got := cache.TryGet(hash, 0)
	require.NotNil(t, got)
	assert.Equal(t, uint64(77), got.UsedGas)
}

func TestSpeculativeCache_DoubleComplete(t *testing.T) {
	cache := NewSpeculativeResultCache()
	hash := common.HexToHash("0xaaa")

	entry := cache.Reserve(hash)
	entry.Complete(&SpeculativeResult{UsedGas: 1}, nil)
	// Second Complete must not panic (sync.Once guards the close).
	entry.Complete(&SpeculativeResult{UsedGas: 2}, nil)

	got := cache.TryGet(hash, time.Second)
	require.NotNil(t, got)
	assert.Equal(t, uint64(1), got.UsedGas, "first Complete's value should win")
}

func TestSpeculativeCache_HitClearsEntry(t *testing.T) {
	cache := NewSpeculativeResultCache()
	hash := common.HexToHash("0xaaa")

	entry := cache.Reserve(hash)
	entry.Complete(&SpeculativeResult{UsedGas: 1}, nil)

	// First get succeeds and auto-clears.
	got := cache.TryGet(hash, time.Second)
	require.NotNil(t, got)

	// Second get misses because TryGet cleared the consumed entry.
	got2 := cache.TryGet(hash, time.Second)
	assert.Nil(t, got2)
}

// A rewind must leave no speculative result behind, whether the result was
// completed before the rewind, completed after it, or reserved while the
// rewind was restarting the modules.
func TestSetHeadInvalidatesSpeculativeReservations(t *testing.T) {
	for _, phase := range []string{"complete before rewind", "complete after rewind", "reserve during rewind"} {
		t.Run(phase, func(t *testing.T) {
			_, chain, err := newCanonical(faker.NewFaker(), 2, true)
			require.NoError(t, err)
			defer chain.Stop()

			hash := chain.CurrentBlock().Hash()
			entry := chain.specCache.Reserve(hash)
			switch phase {
			case "complete before rewind":
				entry.Complete(&SpeculativeResult{}, nil)
			case "reserve during rewind":
				module := valsetmock.NewMockValsetModule(gomock.NewController(t))
				module.EXPECT().Stop()
				module.EXPECT().RewindTo(gomock.Any()).AnyTimes()
				module.EXPECT().RewindDelete(gomock.Any(), gomock.Any()).AnyTimes()
				module.EXPECT().Start().DoAndReturn(func() error {
					entry = chain.specCache.Reserve(hash)
					return nil
				})
				chain.rewindableModules = append(chain.rewindableModules, module)
			}
			require.NoError(t, chain.SetHead(1))
			entry.Complete(&SpeculativeResult{}, nil)
			require.Nil(t, chain.specCache.TryGet(hash, 0))

			// A fresh reservation at the same hash remains usable.
			fresh := &SpeculativeResult{UsedGas: 1}
			chain.specCache.Reserve(hash).Complete(fresh, nil)
			require.Same(t, fresh, chain.specCache.TryGet(hash, 0))
		})
	}
}

// importValidationCounter counts the state validations of an import. The
// import calls ValidateStateWithCache once for a cached result it retrieved,
// and ValidateState only after it executed the block itself with Process.
type importValidationCounter struct {
	Validator
	cached, processed int
}

func (v *importValidationCounter) ValidateStateWithCache(block *types.Block, cached *SpeculativeResult) error {
	v.cached++
	return v.Validator.ValidateStateWithCache(block, cached)
}

func (v *importValidationCounter) ValidateState(block, parent *types.Block, stateDB *state.StateDB, receipts types.Receipts, usedGas uint64) error {
	v.processed++
	return v.Validator.ValidateState(block, parent, stateDB, receipts, usedGas)
}

var (
	specTestKey, _    = crypto.HexToECDSA("b71c71a67e1177ad4e901695e1b4b9ee17ae16c6668d313eac2f96dbcda3f291")
	specTestSender    = crypto.PubkeyToAddress(specTestKey.PublicKey)
	specTestRecipient = common.HexToAddress("0x5bec")
	specTestAmount    = big.NewInt(1000)
)

// newSpeculativeImportChain returns a chain at genesis that counts its state
// validations, and a valid block 1 that holds one value transfer, so that the
// block changes the state root, the receipt root and the gas used.
func newSpeculativeImportChain(t *testing.T) (*BlockChain, *importValidationCounter, *types.Block) {
	gspec := &Genesis{
		Config: params.TestChainConfig,
		Alloc:  GenesisAlloc{specTestSender: {Balance: big.NewInt(params.KAIA)}},
	}
	signer := types.LatestSignerForChainID(gspec.Config.ChainID)
	gendb := database.NewMemoryDBManager()
	blocks, _ := GenerateChain(gspec.Config, gspec.MustCommit(gendb), faker.NewFaker(), gendb, 1, func(_ int, b *BlockGen) {
		tx, err := types.SignTx(types.NewTransaction(b.TxNonce(specTestSender), specTestRecipient, specTestAmount, params.TxGas, nil, nil), signer, specTestKey)
		require.NoError(t, err)
		b.AddTx(tx)
	})
	require.NotZero(t, blocks[0].GasUsed(), "test setup: the block must execute a transaction")

	db := database.NewMemoryDBManager()
	gspec.MustCommit(db)
	chain, err := NewBlockChain(db, nil, gspec.Config, faker.NewFaker(), vm.Config{})
	require.NoError(t, err)
	t.Cleanup(chain.Stop)

	counter := &importValidationCounter{Validator: chain.Validator()}
	chain.SetValidatorForTest(counter)
	return chain, counter, blocks[0]
}

// speculativeResultOf executes block on its parent state the way a producer
// of the speculative cache must: with Process, the function the import calls.
func speculativeResultOf(t *testing.T, chain *BlockChain, block *types.Block) *SpeculativeResult {
	parent := chain.GetBlock(block.ParentHash(), block.NumberU64()-1)
	require.NotNil(t, parent)
	stateDB, err := chain.PrunableStateAt(parent.Root(), parent.NumberU64())
	require.NoError(t, err)
	receipts, logs, usedGas, traces, stats, err := chain.processor.Process(context.Background(), block, stateDB, chain.vmConfig)
	require.NoError(t, err)
	return &SpeculativeResult{
		State:            stateDB,
		Receipts:         receipts,
		Logs:             logs,
		UsedGas:          usedGas,
		InternalTxTraces: traces,
		ProcessStats:     stats,
		Bloom:            types.CreateBloom(receipts),
		ReceiptHash:      types.DeriveReceiptsRoot(receipts, block.Number()),
	}
}

// A block whose header does not match its execution must be rejected the same
// way with and without a completed cache entry: the same error, the same bad
// block record and the same head. The cached result must not be imported in
// place of the result the header commits to.
func TestSpeculativeCacheInvalidBlockSameDecision(t *testing.T) {
	corruptions := map[string]func(h *types.Header){
		"state root":   func(h *types.Header) { h.Root = common.Hash{0xbb} },
		"receipt root": func(h *types.Header) { h.ReceiptHash = common.Hash{0xbb} },
		"bloom":        func(h *types.Header) { h.Bloom = types.Bloom{0xbb} },
		"gas used":     func(h *types.Header) { h.GasUsed++ },
	}
	for name, corrupt := range corruptions {
		t.Run(name, func(t *testing.T) {
			run := func(useCache bool) (bool, common.Hash, error) {
				chain, counter, block := newSpeculativeImportChain(t)
				header := block.Header()
				corrupt(header)
				bad := types.NewBlockWithHeader(header).WithBody(block.Transactions())
				genesis := chain.CurrentBlock().Hash()

				if useCache {
					chain.SpeculativeCache().Reserve(bad.Hash()).Complete(speculativeResultOf(t, chain, bad), nil)
				}
				_, err := chain.InsertChain(types.Blocks{bad})

				// Both runs execute the block with Process. Only the cached
				// run checks a cached result first, and it must not use it.
				require.Equal(t, 1, counter.processed)
				if useCache {
					require.Equal(t, 1, counter.cached, "test setup: the import must find the cached result")
				} else {
					require.Zero(t, counter.cached)
				}
				require.Zero(t, chain.SpeculativeCache().Hits())
				require.Nil(t, chain.SpeculativeCache().TryGet(bad.Hash(), 0), "the rejected result must be dropped")
				require.Equal(t, genesis, chain.CurrentBlock().Hash())
				return chain.HasBadBlock(bad.Hash()), chain.CurrentBlock().Hash(), err
			}
			badMiss, headMiss, errMiss := run(false)
			badHit, headHit, errHit := run(true)

			require.Error(t, errMiss)
			require.Error(t, errHit)
			require.Equal(t, errMiss.Error(), errHit.Error())
			require.True(t, badMiss)
			require.Equal(t, badMiss, badHit)
			require.Equal(t, headMiss, headHit)
		})
	}
}

// A cached result is used only if it matches the header. A valid block whose
// cached result is wrong in any validated field must be imported through
// Process, and the import must leave the state and receipts of the block, not
// those of the cached result. The matching result is the control case: it is
// the only one that skips Process and the only one counted as a hit.
func TestSpeculativeCacheWrongResultFallsBackToProcess(t *testing.T) {
	tests := []struct {
		name    string
		corrupt func(t *testing.T, chain *BlockChain, result *SpeculativeResult)
		wantHit bool
	}{
		{name: "matching result", wantHit: true},
		{name: "wrong gas used", corrupt: func(_ *testing.T, _ *BlockChain, r *SpeculativeResult) { r.UsedGas++ }},
		{name: "wrong bloom", corrupt: func(_ *testing.T, _ *BlockChain, r *SpeculativeResult) { r.Bloom = types.Bloom{0xbb} }},
		{name: "wrong receipt root", corrupt: func(_ *testing.T, _ *BlockChain, r *SpeculativeResult) { r.ReceiptHash = common.Hash{0xbb} }},
		{name: "wrong state", corrupt: func(t *testing.T, chain *BlockChain, r *SpeculativeResult) {
			// The parent state: the block was not executed on it.
			parent := chain.CurrentBlock()
			stale, err := chain.PrunableStateAt(parent.Root(), parent.NumberU64())
			require.NoError(t, err)
			r.State = stale
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			chain, counter, block := newSpeculativeImportChain(t)
			result := speculativeResultOf(t, chain, block)
			if tc.corrupt != nil {
				tc.corrupt(t, chain, result)
			}
			chain.SpeculativeCache().Reserve(block.Hash()).Complete(result, nil)

			_, err := chain.InsertChain(types.Blocks{block})
			require.NoError(t, err)
			require.Equal(t, block.Hash(), chain.CurrentBlock().Hash())
			require.False(t, chain.HasBadBlock(block.Hash()))
			require.Equal(t, 1, counter.cached, "test setup: the import must find the cached result")
			require.Nil(t, chain.SpeculativeCache().TryGet(block.Hash(), 0), "a retrieved result must not stay in the cache")

			if tc.wantHit {
				require.Zero(t, counter.processed, "a matching result must skip Process")
				require.EqualValues(t, 1, chain.SpeculativeCache().Hits())
			} else {
				require.Equal(t, 1, counter.processed, "a wrong result must fall back to Process")
				require.Zero(t, chain.SpeculativeCache().Hits(), "a rejected result is not a hit")
			}

			// The imported block is the one the header describes.
			stateDB, err := chain.StateAt(block.Root())
			require.NoError(t, err)
			require.Equal(t, specTestAmount, stateDB.GetBalance(specTestRecipient))
			receipts := chain.GetReceiptsByBlockHash(block.Hash())
			require.Len(t, receipts, 1)
			require.Equal(t, block.ReceiptHash(), types.DeriveReceiptsRoot(receipts, block.Number()))
		})
	}
}

// A cached result without a usable state is not taken: the import executes the
// block itself.
func TestSpeculativeCacheUnusableStateFallsBackToProcess(t *testing.T) {
	for _, tc := range []struct {
		name   string
		reason string
		spoil  func(t *testing.T, chain *BlockChain, result *SpeculativeResult)
	}{
		{"no state", "no state", func(_ *testing.T, _ *BlockChain, r *SpeculativeResult) { r.State = nil }},
		{"state access error", "state access error", func(t *testing.T, chain *BlockChain, r *SpeculativeResult) {
			// Reading code that is not in the database leaves an error in the
			// state, but does not change its root.
			broken := common.HexToAddress("0xc0de0002")
			parent, err := chain.StateAt(chain.CurrentBlock().Root())
			require.NoError(t, err)
			parent.CreateSmartContractAccount(broken, params.CodeFormatEVM, params.Rules{})
			require.NoError(t, parent.SetCode(broken, []byte{0x00}))
			root, err := parent.Commit(true)
			require.NoError(t, err)
			chain.db.DeleteCode(crypto.Keccak256Hash([]byte{0x00}))
			state, err := chain.StateAt(root)
			require.NoError(t, err)
			state.GetCode(broken)
			require.Error(t, state.Error(), "test setup: the read must fail")
			r.State = state
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			chain, counter, block := newSpeculativeImportChain(t)
			result := speculativeResultOf(t, chain, block)
			tc.spoil(t, chain, result)
			require.ErrorContains(t, chain.Validator().ValidateStateWithCache(block, result), tc.reason)

			chain.SpeculativeCache().Reserve(block.Hash()).Complete(result, nil)
			_, err := chain.InsertChain(types.Blocks{block})
			require.NoError(t, err)
			require.Equal(t, 1, counter.processed)
			require.Zero(t, chain.SpeculativeCache().Hits())
		})
	}
}

// A block whose import fails because this node cannot read its state is not
// recorded as bad, whether or not a speculative result with the same fault is
// cached.
func TestImportReadFaultIsNotRecorded(t *testing.T) {
	var (
		contract = common.HexToAddress("0xc0de0001")
		code     = []byte{0x43, 0x60, 0x00, 0x55} // NUMBER; PUSH1 0; SSTORE
		gspec    = &Genesis{
			Config: params.TestChainConfig,
			Alloc: GenesisAlloc{
				specTestSender: {Balance: big.NewInt(params.KAIA)},
				contract:       {Balance: common.Big0, Code: code},
			},
		}
		signer = types.LatestSignerForChainID(gspec.Config.ChainID)
		gendb  = database.NewMemoryDBManager()
	)
	blocks, _ := GenerateChain(gspec.Config, gspec.MustCommit(gendb), faker.NewFaker(), gendb, 1, func(_ int, b *BlockGen) {
		tx, err := types.SignTx(types.NewTransaction(0, contract, common.Big0, 100000, common.Big1, nil), signer, specTestKey)
		require.NoError(t, err)
		b.AddTx(tx)
	})
	block := blocks[0]

	for _, useCache := range []bool{false, true} {
		db := database.NewMemoryDBManager()
		gspec.MustCommit(db)
		chain, err := NewBlockChain(db, nil, gspec.Config, faker.NewFaker(), vm.Config{})
		require.NoError(t, err)
		db.DeleteCode(crypto.Keccak256Hash(code))
		if useCache {
			result := speculativeResultOf(t, chain, block)
			require.Error(t, result.State.Error(), "test setup: the read must fail")
			chain.SpeculativeCache().Reserve(block.Hash()).Complete(result, nil)
		}
		_, err = chain.InsertChain(types.Blocks{block})
		require.Error(t, err)
		require.False(t, chain.HasBadBlock(block.Hash()), "a read fault must not record a bad block")
		require.Zero(t, chain.SpeculativeCache().Hits())
		chain.Stop()
	}
}

// A new reservation while an import waits for the previous one changes neither:
// the import gets the result it waits for, and the new entry stays.
func TestSpeculativeCacheReserveWhileWaiting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cache := NewSpeculativeResultCache()
		first, second := &SpeculativeResult{UsedGas: 1}, &SpeculativeResult{UsedGas: 2}
		firstHash, secondHash := common.Hash{1}, common.Hash{2}

		firstEntry := cache.Reserve(firstHash)
		got := make(chan *SpeculativeResult, 1)
		go func() { got <- cache.TryGet(firstHash, time.Hour) }()
		synctest.Wait() // TryGet waits for the first entry

		cache.Reserve(secondHash).Complete(second, nil)
		firstEntry.Complete(first, nil)
		require.Same(t, first, <-got)
		require.Same(t, second, cache.TryGet(secondHash, 0))
	})
}
