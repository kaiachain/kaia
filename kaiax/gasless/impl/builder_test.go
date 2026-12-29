// Copyright 2025 The Kaia Authors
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

package impl

import (
	"crypto/ecdsa"
	"math/big"
	"testing"

	"github.com/kaiachain/kaia/accounts/abi"
	"github.com/kaiachain/kaia/accounts/abi/bind/backends"
	"github.com/kaiachain/kaia/blockchain/types"
	"github.com/kaiachain/kaia/common"
	"github.com/kaiachain/kaia/crypto"
	"github.com/kaiachain/kaia/log"
	"github.com/kaiachain/kaia/storage/database"
	"github.com/kaiachain/kaia/work/builder"
	"github.com/stretchr/testify/require"
)

func TestExtractTxBundles(t *testing.T) {
	log.EnableLogForTest(log.LvlError, log.LvlTrace)

	g := NewGaslessModule()
	dbm := database.NewMemoryDBManager()
	alloc := testAllocStorage()
	backend := backends.NewSimulatedBackendWithDatabase(dbm, alloc, testChainConfig)
	nodeKey, _ := crypto.GenerateKey()
	err := g.Init(&InitOpts{
		ChainConfig:   testChainConfig,
		GaslessConfig: testGaslessConfig,
		NodeKey:       nodeKey,
		Chain:         backend.BlockChain(),
		NodeType:      common.ENDPOINTNODE,
	})
	require.NoError(t, err)

	key1, _ := crypto.GenerateKey()
	key2, _ := crypto.GenerateKey()

	A1 := makeApproveTx(t, key1, 0, ApproveArgs{Spender: common.HexToAddress("0x1234"), Amount: abi.MaxUint256})
	S1 := makeSwapTx(t, key1, 1, SwapArgs{Token: common.HexToAddress("0xabcd"), AmountIn: big.NewInt(10), MinAmountOut: big.NewInt(100), AmountRepay: big.NewInt(2021000), Deadline: big.NewInt(300)})

	A2 := makeApproveTx(t, key2, 0, ApproveArgs{Spender: common.HexToAddress("0x1234"), Amount: abi.MaxUint256})
	S2 := makeSwapTx(t, key2, 1, SwapArgs{Token: common.HexToAddress("0xabcd"), AmountIn: big.NewInt(10), MinAmountOut: big.NewInt(100), AmountRepay: big.NewInt(2021000), Deadline: big.NewInt(300)})

	S3 := makeSwapTx(t, nil, 0, SwapArgs{Token: common.HexToAddress("0xabcd"), AmountIn: big.NewInt(10), MinAmountOut: big.NewInt(100), AmountRepay: big.NewInt(1021000), Deadline: big.NewInt(300)})

	T4 := makeTx(t, nil, 0, common.HexToAddress("0xAAAA"), big.NewInt(0), 1000000, big.NewInt(1), nil)
	T5 := makeTx(t, nil, 0, common.HexToAddress("0xAAAA"), big.NewInt(0), 1000000, big.NewInt(1), nil)

	testcases := []struct {
		pending  []*types.Transaction
		pre      []*builder.Bundle
		expected []*builder.Bundle
	}{
		{
			[]*types.Transaction{A1, S1, T4, T5},
			nil,
			[]*builder.Bundle{
				{
					BundleTxs:    builder.NewTxOrGenList(g.GetLendTxGenerator(A1, S1), A1, S1),
					TargetTxHash: common.Hash{},
				},
			},
		},
		{
			[]*types.Transaction{A1, T4, S1, T5},
			nil,
			[]*builder.Bundle{
				{
					BundleTxs:    builder.NewTxOrGenList(g.GetLendTxGenerator(A1, S1), A1, S1),
					TargetTxHash: T4.Hash(),
				},
			},
		},
		{
			[]*types.Transaction{T4, A1, S1, T5},
			nil,
			[]*builder.Bundle{
				{
					BundleTxs:    builder.NewTxOrGenList(g.GetLendTxGenerator(A1, S1), A1, S1),
					TargetTxHash: T4.Hash(),
				},
			},
		},
		{
			[]*types.Transaction{A1, S1, A2, T4, S2},
			nil,
			[]*builder.Bundle{
				{
					BundleTxs:    builder.NewTxOrGenList(g.GetLendTxGenerator(A1, S1), A1, S1),
					TargetTxHash: common.Hash{},
				},
				{
					BundleTxs:    builder.NewTxOrGenList(g.GetLendTxGenerator(A2, S2), A2, S2),
					TargetTxHash: T4.Hash(),
				},
			},
		},
		{
			[]*types.Transaction{A1, A2, S1, S2},
			nil,
			[]*builder.Bundle{
				{
					BundleTxs:    builder.NewTxOrGenList(g.GetLendTxGenerator(A1, S1), A1, S1),
					TargetTxHash: common.Hash{},
				},
				{
					BundleTxs:    builder.NewTxOrGenList(g.GetLendTxGenerator(A2, S2), A2, S2),
					TargetTxHash: S1.Hash(),
				},
			},
		},
		{
			[]*types.Transaction{A1, S1, A2, S2},
			nil,
			[]*builder.Bundle{
				{
					BundleTxs:    builder.NewTxOrGenList(g.GetLendTxGenerator(A1, S1), A1, S1),
					TargetTxHash: common.Hash{},
				},
				{
					BundleTxs:    builder.NewTxOrGenList(g.GetLendTxGenerator(A2, S2), A2, S2),
					TargetTxHash: S1.Hash(),
				},
			},
		},
		{
			[]*types.Transaction{A1, A2, S2, S1},
			nil,
			[]*builder.Bundle{
				{
					BundleTxs:    builder.NewTxOrGenList(g.GetLendTxGenerator(A2, S2), A2, S2),
					TargetTxHash: common.Hash{},
				},
				{
					BundleTxs:    builder.NewTxOrGenList(g.GetLendTxGenerator(A1, S1), A1, S1),
					TargetTxHash: S2.Hash(),
				},
			},
		},
		{
			[]*types.Transaction{A1, S1, S3},
			nil,
			[]*builder.Bundle{
				{
					BundleTxs:    builder.NewTxOrGenList(g.GetLendTxGenerator(A1, S1), A1, S1),
					TargetTxHash: common.Hash{},
				},
				{
					BundleTxs:    builder.NewTxOrGenList(g.GetLendTxGenerator(nil, S3), S3),
					TargetTxHash: S1.Hash(),
				},
			},
		},
		{
			[]*types.Transaction{A1, S1, T4, T5},
			[]*builder.Bundle{
				{
					BundleTxs:    builder.NewTxOrGenList(),
					TargetTxHash: common.Hash{},
				},
			},
			[]*builder.Bundle{
				{
					BundleTxs:    builder.NewTxOrGenList(g.GetLendTxGenerator(A1, S1), A1, S1),
					TargetTxHash: common.Hash{},
				},
			},
		},
		{
			[]*types.Transaction{A1, S1, T4, T5},
			[]*builder.Bundle{
				{
					BundleTxs:      builder.NewTxOrGenList(T4),
					TargetTxHash:   common.Hash{},
					TargetRequired: true,
				},
			},
			// Currently it has empty hash as a target. And it will be reordered in #CoordinateTargetTxHash.
			[]*builder.Bundle{
				{
					BundleTxs:    builder.NewTxOrGenList(g.GetLendTxGenerator(A1, S1), A1, S1),
					TargetTxHash: common.Hash{},
				},
			},
		},
		{
			[]*types.Transaction{A1, T4, S1, T5},
			[]*builder.Bundle{
				{
					BundleTxs:      builder.NewTxOrGenList(T4),
					TargetTxHash:   common.Hash{},
					TargetRequired: true,
				},
			},
			// It exists since gasless bundle is target-independent.
			[]*builder.Bundle{
				{
					BundleTxs:    builder.NewTxOrGenList(g.GetLendTxGenerator(A1, S1), A1, S1),
					TargetTxHash: T4.Hash(),
				},
			},
		},
	}

	for _, tc := range testcases {
		bundles := g.ExtractTxBundles(tc.pending, tc.pre)
		require.Equal(t, len(tc.expected), len(bundles))

		for i, e := range tc.expected {
			// check TargetTxHash
			require.Equal(t, e.TargetTxHash.String(), bundles[i].TargetTxHash.String())

			// check BundleTxs
			require.Equal(t, len(e.BundleTxs), len(bundles[i].BundleTxs))
			ehashes, err := flattenBundleTxs(e.BundleTxs)
			require.NoError(t, err)
			hashes, err := flattenBundleTxs(bundles[i].BundleTxs)
			require.NoError(t, err)
			for j, ehash := range ehashes {
				require.Equal(t, ehash, hashes[j])
			}
		}
	}
}

// A limit on the selected transactions must not leave an approve transaction
// without its swap transaction.
func TestSelectTxsKeepsGaslessPairs(t *testing.T) {
	backend := backends.NewSimulatedBackendWithDatabase(database.NewMemoryDBManager(), testAllocStorage(), testChainConfig)
	defer backend.Close()
	g := NewGaslessModule()
	nodeKey, _ := crypto.GenerateKey()
	require.NoError(t, g.Init(&InitOpts{
		ChainConfig:   testChainConfig,
		GaslessConfig: testGaslessConfig,
		NodeKey:       nodeKey,
		Chain:         backend.BlockChain(),
		NodeType:      common.ENDPOINTNODE,
	}))

	const pairs, others = 3, 4
	other := func(key *ecdsa.PrivateKey, nonce uint64) *types.Transaction {
		return makeTx(t, key, nonce, common.HexToAddress("0xAAAA"), big.NewInt(0), 1000000, big.NewInt(1), nil)
	}
	approve := func(key *ecdsa.PrivateKey) *types.Transaction {
		return makeApproveTx(t, key, 0, ApproveArgs{Spender: common.HexToAddress("0x1234"), Amount: abi.MaxUint256})
	}
	swap := func(key *ecdsa.PrivateKey) *types.Transaction {
		return makeSwapTx(t, key, 1, SwapArgs{Token: common.HexToAddress("0xabcd"), AmountIn: big.NewInt(10), MinAmountOut: big.NewInt(100), AmountRepay: big.NewInt(2021000), Deadline: big.NewInt(300)})
	}
	// pending has the given second transaction after each approve transaction.
	pending := func(second func(*ecdsa.PrivateKey) *types.Transaction) map[common.Address]types.Transactions {
		txs := make(map[common.Address]types.Transactions)
		add := func(list ...*types.Transaction) {
			from, err := types.Sender(g.signer, list[0])
			require.NoError(t, err)
			txs[from] = list
		}
		for range pairs {
			key, _ := crypto.GenerateKey()
			add(approve(key), second(key))
		}
		for range others {
			key, _ := crypto.GenerateKey()
			add(other(key, 0))
		}
		return txs
	}

	modules := []builder.TxBundlingModule{g}
	total := 2*pairs + others
	for limit := range total + 2 {
		heap := types.NewTransactionsByPriceAndNonce(g.signer, pending(swap), nil)
		txs := builder.SelectTxs(heap, limit, modules, g.signer)
		if limit == 0 {
			require.Len(t, txs, total)
		}
		require.GreaterOrEqual(t, len(txs), min(limit, total))

		approves := 0
		for _, tx := range txs {
			if g.IsApproveTx(tx) {
				approves++
			}
		}
		require.Len(t, g.ExtractTxBundles(txs, nil), approves, "limit %d", limit)
		if limit > 0 && limit < len(txs) {
			for _, tx := range txs[limit:] {
				require.True(t, g.IsSwapTx(tx), "limit %d", limit)
			}
		}
	}

	// A swap transaction whose approve transaction is not the last selected one of
	// its sender does not lift the limit either.
	key, _ := crypto.GenerateKey()
	from := crypto.PubkeyToAddress(key.PublicKey)
	heap := types.NewTransactionsByPriceAndNonce(g.signer, map[common.Address]types.Transactions{from: {approve(key), other(key, 1), swap(key)}}, nil)
	require.Len(t, builder.SelectTxs(heap, 2, modules, g.signer), 2)

	// Nor does an approve transaction without its swap transaction.
	for limit := 1; limit <= total; limit++ {
		txs := pending(func(key *ecdsa.PrivateKey) *types.Transaction { return other(key, 1) })
		heap := types.NewTransactionsByPriceAndNonce(g.signer, txs, nil)
		require.Len(t, builder.SelectTxs(heap, limit, modules, g.signer), limit)
	}
}
